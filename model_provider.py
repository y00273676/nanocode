"""Messages API provider：运行时配置、重试、流式文本和 usage 统计。"""

from __future__ import annotations

import json
import os
import time
import urllib.error
import urllib.request
from collections.abc import Callable, Mapping
from dataclasses import dataclass
from typing import Protocol

from errors import RetryableError
from retry import RetryObserver, retry_with_backoff

TextCallback = Callable[[str], None]


@dataclass
class UsageStats:
    """累计模型请求和 token 用量。"""

    requests: int = 0
    input_tokens: int = 0
    output_tokens: int = 0

    def add(self, usage: dict | None) -> None:
        self.requests += 1
        if not usage:
            return
        self.input_tokens += int(
            usage.get("input_tokens", usage.get("prompt_tokens", 0)) or 0
        )
        self.output_tokens += int(
            usage.get("output_tokens", usage.get("completion_tokens", 0)) or 0
        )


class ModelProvider(Protocol):
    """模型 provider 的最小可注入协议。"""

    model: str
    usage: UsageStats

    def complete(
        self,
        messages: list[dict],
        system_prompt: str,
        tools_schema: list[dict],
        *,
        on_text: TextCallback | None = None,
    ) -> dict: ...


@dataclass
class CircuitBreaker:
    """连续故障时短暂阻断 provider，避免故障放大。"""

    failure_threshold: int = 5
    cooldown_seconds: float = 30.0
    failures: int = 0
    opened_at: float | None = None

    def before_request(self) -> None:
        if self.opened_at is None:
            return
        remaining = self.cooldown_seconds - (time.monotonic() - self.opened_at)
        if remaining > 0:
            raise RetryableError(
                "provider circuit is open",
                retry_after=remaining,
                error_type="circuit_open",
            )
        self.failures = 0
        self.opened_at = None

    def record_success(self) -> None:
        self.failures = 0
        self.opened_at = None

    def record_failure(self) -> None:
        self.failures += 1
        if self.failures >= self.failure_threshold:
            self.opened_at = time.monotonic()


class MessagesAPIProvider:
    """Anthropic/OpenRouter Messages API 的标准库实现。"""

    def __init__(
        self,
        *,
        endpoint: str,
        api_key: str,
        model: str,
        timeout: float = 120.0,
        openrouter: bool = False,
        circuit_breaker: CircuitBreaker | None = None,
    ) -> None:
        self.endpoint = endpoint
        self.api_key = api_key
        self.model = model
        self.timeout = timeout
        self.openrouter = openrouter
        self.usage = UsageStats()
        self.retry_observer: RetryObserver | None = None
        self.circuit_breaker = circuit_breaker or CircuitBreaker()

    def set_retry_observer(self, observer: RetryObserver | None) -> None:
        """设置当前模型请求的退避审计回调。"""
        self.retry_observer = observer

    def complete(
        self,
        messages: list[dict],
        system_prompt: str,
        tools_schema: list[dict],
        *,
        on_text: TextCallback | None = None,
    ) -> dict:
        self.circuit_breaker.before_request()
        try:
            result = self._complete(
                messages, system_prompt, tools_schema, on_text=on_text
            )
        except RetryableError:
            self.circuit_breaker.record_failure()
            raise
        self.circuit_breaker.record_success()
        return result

    def _complete(
        self,
        messages: list[dict],
        system_prompt: str,
        tools_schema: list[dict],
        *,
        on_text: TextCallback | None = None,
    ) -> dict:
        """执行一次包含内部重试的 Messages API 请求。"""
        payload = {
            "model": self.model,
            "max_tokens": 8192,
            "system": system_prompt,
            "messages": messages,
            "tools": tools_schema,
        }
        if not self.openrouter:
            payload["tool_choice"] = {
                "type": "auto",
                "disable_parallel_tool_use": False,
            }
        if on_text:
            payload["stream"] = True
            response = retry_with_backoff(
                lambda: self._open(payload),
                on_retry=self.retry_observer,
            )
            try:
                result = self._consume_stream(response, on_text)
            finally:
                response.close()
            self.usage.add(result.get("usage"))
            return result

        payload["stream"] = False
        response = retry_with_backoff(
            lambda: self._open(payload), on_retry=self.retry_observer
        )
        try:
            data = json.loads(response.read())
        finally:
            response.close()
        self.usage.add(data.get("usage"))
        return data

    def _open(self, payload: dict):
        headers = {
            "Content-Type": "application/json",
            "anthropic-version": "2023-06-01",
        }
        if self.openrouter:
            headers["Authorization"] = f"Bearer {self.api_key}"
        else:
            headers["x-api-key"] = self.api_key
        request = urllib.request.Request(
            self.endpoint,
            data=json.dumps(payload).encode(),
            headers=headers,
            method="POST",
        )
        try:
            return urllib.request.urlopen(request, timeout=self.timeout)
        except urllib.error.HTTPError as err:
            try:
                if err.code in (408, 409, 425, 429, 500, 502, 503, 504):
                    raise RetryableError(
                        f"HTTP {err.code}: {err.reason}",
                        retry_after=_retry_after_seconds(
                            err.headers.get("Retry-After")
                        ),
                        error_type="rate_limit"
                        if err.code == 429
                        else "provider_unavailable",
                    ) from err
                body = err.read().decode(errors="replace")
                raise RuntimeError(f"HTTP {err.code}: {body}") from err
            finally:
                err.close()
        except (urllib.error.URLError, TimeoutError, OSError) as err:
            raise RetryableError(str(err)) from err

    def _consume_stream(self, response, on_text: TextCallback) -> dict:
        blocks: dict[int, dict] = {}
        input_buffers: dict[int, str] = {}
        openrouter_tool_blocks: dict[int, int] = {}
        usage: dict = {}
        stop_reason = None

        for event_name, data in _iter_sse(response):
            if data == "[DONE]":
                continue
            try:
                payload = json.loads(data)
            except json.JSONDecodeError:
                continue
            if not isinstance(payload, Mapping):
                continue

            event_type = payload.get("type")
            if event_name == "error" or event_type == "error":
                self._raise_stream_error(payload.get("error", payload))
            elif "error" in payload:
                self._raise_stream_error(payload["error"])

            if isinstance(payload.get("usage"), Mapping):
                usage.update(payload["usage"])
            if event_type == "message_start":
                message = payload.get("message")
                if isinstance(message, Mapping) and isinstance(
                    message.get("usage"), Mapping
                ):
                    usage.update(message["usage"])
            elif event_type == "message_delta":
                delta = payload.get("delta")
                if isinstance(delta, Mapping):
                    stop_reason = delta.get("stop_reason")
                if isinstance(payload.get("usage"), Mapping):
                    usage.update(payload["usage"])
            elif event_type == "content_block_start":
                try:
                    index = int(payload.get("index", len(blocks)))
                except (TypeError, ValueError):
                    continue
                content_block = payload.get("content_block")
                if not isinstance(content_block, Mapping):
                    continue
                block = dict(content_block)
                blocks[index] = block
                if block.get("type") == "tool_use":
                    input_buffers[index] = ""
            elif event_type == "content_block_delta":
                try:
                    index = int(payload.get("index", 0))
                except (TypeError, ValueError):
                    continue
                delta = payload.get("delta")
                if not isinstance(delta, Mapping):
                    continue
                if delta.get("type") == "text_delta":
                    text = delta.get("text", "")
                    if not isinstance(text, str):
                        continue
                    block = blocks.setdefault(index, {"type": "text", "text": ""})
                    current_text = block.get("text", "")
                    if not isinstance(current_text, str):
                        current_text = ""
                    block["text"] = current_text + text
                    if text:
                        on_text(text)
                elif delta.get("type") == "input_json_delta":
                    partial_json = delta.get("partial_json", "")
                    if isinstance(partial_json, str):
                        input_buffers[index] = (
                            input_buffers.get(index, "") + partial_json
                        )
            elif event_type == "content_block_stop":
                try:
                    index = int(payload.get("index", 0))
                except (TypeError, ValueError):
                    continue
                if index in input_buffers:
                    raw = input_buffers[index]
                    try:
                        parsed_input = json.loads(raw) if raw else {}
                        blocks[index]["input"] = (
                            parsed_input if isinstance(parsed_input, dict) else {}
                        )
                    except json.JSONDecodeError:
                        blocks[index]["input"] = {}
            elif isinstance(payload.get("choices"), list) and payload["choices"]:
                self._consume_openrouter_delta(
                    payload,
                    blocks,
                    on_text,
                    input_buffers,
                    openrouter_tool_blocks,
                )
                choice = payload["choices"][0]
                if isinstance(choice, Mapping):
                    stop_reason = choice.get("finish_reason") or stop_reason

        return {
            "content": _valid_stream_blocks(blocks),
            "usage": usage,
            "stop_reason": stop_reason,
            "model": self.model,
        }

    @staticmethod
    def _raise_stream_error(error_payload: object) -> None:
        """将流式 API 错误转换为可识别的异常。"""
        if isinstance(error_payload, dict):
            error_type = str(
                error_payload.get("type")
                or error_payload.get("code")
                or "unknown_error"
            )
            message_value = error_payload.get("message")
            if message_value is None:
                message_value = error_payload.get("error")
            message = str(message_value or error_payload)
            code = error_payload.get("code")
        else:
            error_type = "unknown_error"
            message = str(error_payload)
            code = None

        normalized = f"{error_type} {message}".lower()
        retryable_codes = {408, 409, 425, 429, 500, 502, 503, 504}
        try:
            numeric_code = int(code) if code is not None else None
        except (TypeError, ValueError):
            numeric_code = None
        is_retryable = numeric_code in retryable_codes or any(
            marker in normalized
            for marker in (
                "overload",
                "rate_limit",
                "rate limit",
                "ratelimit",
                "timeout",
                "timed out",
                "temporar",
                "unavailable",
                "api_error",
                "api error",
            )
        )
        error_message = f"Streaming API error ({error_type}): {message}"
        if is_retryable:
            raise RetryableError(error_message)
        raise RuntimeError(error_message)

    def _consume_openrouter_delta(
        self,
        payload: Mapping,
        blocks: dict[int, dict],
        on_text: TextCallback,
        input_buffers: dict[int, str],
        openrouter_tool_blocks: dict[int, int],
    ) -> None:
        choices = payload.get("choices")
        if (
            not isinstance(choices, list)
            or not choices
            or not isinstance(choices[0], Mapping)
        ):
            return
        delta = choices[0].get("delta")
        if not isinstance(delta, Mapping):
            return
        text = delta.get("content") or ""
        if isinstance(text, str) and text:
            index = next(
                (idx for idx, block in blocks.items() if block.get("type") == "text"),
                None,
            )
            if index is None:
                index = _next_block_index(blocks)
                blocks[index] = {"type": "text", "text": ""}
            blocks[index]["text"] += text
            on_text(text)
        tool_calls = delta.get("tool_calls")
        if not isinstance(tool_calls, list):
            return
        for tool_call in tool_calls:
            if not isinstance(tool_call, Mapping):
                continue
            raw_index = tool_call.get("index")
            try:
                tool_index = (
                    int(raw_index)
                    if raw_index is not None
                    else len(openrouter_tool_blocks)
                )
            except (TypeError, ValueError):
                continue
            block_index = openrouter_tool_blocks.get(tool_index)
            if block_index is None:
                block_index = _next_block_index(blocks)
                openrouter_tool_blocks[tool_index] = block_index
                blocks[block_index] = {"type": "tool_use", "input": {}}
            block = blocks[block_index]
            function = tool_call.get("function")
            if not isinstance(function, Mapping):
                continue
            if function.get("name"):
                block["name"] = function["name"]
            if tool_call.get("id"):
                block["id"] = tool_call["id"]
            arguments = function.get("arguments")
            if isinstance(arguments, str) and arguments:
                input_buffers[tool_index] = (
                    input_buffers.get(tool_index, "") + arguments
                )
                try:
                    block["input"] = json.loads(input_buffers[tool_index])
                except json.JSONDecodeError:
                    pass


class FallbackProvider:
    """主 provider 不可用时按顺序切换到备用 provider。"""

    def __init__(self, providers: list[ModelProvider]) -> None:
        if not providers:
            raise ValueError("at least one provider is required")
        self.providers = providers
        self.model = " -> ".join(provider.model for provider in providers)
        self.usage = UsageStats()

    def complete(
        self,
        messages: list[dict],
        system_prompt: str,
        tools_schema: list[dict],
        *,
        on_text: TextCallback | None = None,
    ) -> dict:
        last_error: RetryableError | None = None
        for provider in self.providers:
            emitted = False

            def forward_text(text: str) -> None:
                nonlocal emitted
                emitted = True
                if on_text:
                    on_text(text)

            try:
                result = provider.complete(
                    messages,
                    system_prompt,
                    tools_schema,
                    on_text=forward_text if on_text else None,
                )
            except RetryableError as err:
                if emitted:
                    raise
                last_error = err
                continue
            self.usage.add(result.get("usage"))
            return result
        assert last_error is not None
        raise last_error


def _next_block_index(blocks: dict[int, dict]) -> int:
    """返回不与已有 content block 冲突的新索引。"""
    return max(blocks, default=-1) + 1


def _valid_stream_blocks(blocks: dict[int, dict]) -> list[dict]:
    """丢弃断流或畸形事件留下的不可执行 content block。"""
    valid: list[dict] = []
    for index in sorted(blocks):
        block = blocks[index]
        if block.get("type") == "text" and isinstance(block.get("text"), str):
            valid.append(block)
        elif (
            block.get("type") == "tool_use"
            and isinstance(block.get("id"), str)
            and isinstance(block.get("name"), str)
            and isinstance(block.get("input"), dict)
        ):
            valid.append(block)
    return valid


def _retry_after_seconds(value: str | None) -> float | None:
    """解析 Retry-After 秒数；HTTP 日期交给指数退避处理。"""
    if not value:
        return None
    try:
        seconds = float(value)
    except ValueError:
        return None
    return max(0.0, seconds)


def _iter_sse(response):
    event_name = "message"
    data_lines: list[str] = []
    for raw_line in response:
        line = raw_line.decode("utf-8", errors="replace").rstrip("\r\n")
        if not line:
            if data_lines:
                yield event_name, "\n".join(data_lines)
            event_name = "message"
            data_lines = []
            continue
        if line.startswith("event:"):
            event_name = line[6:].strip()
        elif line.startswith("data:"):
            data_lines.append(line[5:].lstrip())
    if data_lines:
        yield event_name, "\n".join(data_lines)


def make_default_provider() -> ModelProvider:
    """在调用时读取环境变量，创建默认 provider。"""
    openrouter_key = os.environ.get("OPENROUTER_API_KEY", "")
    anthropic_key = os.environ.get("ANTHROPIC_API_KEY", "")
    providers: list[ModelProvider] = []
    if openrouter_key:
        providers.append(
            MessagesAPIProvider(
                endpoint=os.environ.get(
                    "OPENROUTER_API_URL", "https://openrouter.ai/api/v1/messages"
                ),
                api_key=openrouter_key,
                model=os.environ.get(
                    "OPENROUTER_MODEL",
                    os.environ.get("MODEL", "anthropic/claude-opus-4.5"),
                ),
                timeout=float(os.environ.get("API_TIMEOUT", "120")),
                openrouter=True,
            )
        )
    if anthropic_key or not providers:
        providers.append(
            MessagesAPIProvider(
                endpoint=os.environ.get(
                    "ANTHROPIC_API_URL", "https://api.anthropic.com/v1/messages"
                ),
                api_key=anthropic_key,
                model=os.environ.get(
                    "ANTHROPIC_MODEL", os.environ.get("MODEL", "claude-opus-4-5")
                ),
                timeout=float(os.environ.get("API_TIMEOUT", "120")),
            )
        )
    return providers[0] if len(providers) == 1 else FallbackProvider(providers)
