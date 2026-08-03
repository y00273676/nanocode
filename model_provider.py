"""Messages API provider：运行时配置、重试、流式文本和 usage 统计。"""

from __future__ import annotations

import json
import os
import urllib.error
import urllib.request
from collections.abc import Callable
from dataclasses import dataclass
from typing import Protocol

from errors import RetryableError
from retry import retry_with_backoff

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
    ) -> None:
        self.endpoint = endpoint
        self.api_key = api_key
        self.model = model
        self.timeout = timeout
        self.openrouter = openrouter
        self.usage = UsageStats()

    def complete(
        self,
        messages: list[dict],
        system_prompt: str,
        tools_schema: list[dict],
        *,
        on_text: TextCallback | None = None,
    ) -> dict:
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
            )
            try:
                result = self._consume_stream(response, on_text)
            finally:
                response.close()
            self.usage.add(result.get("usage"))
            return result

        payload["stream"] = False
        response = retry_with_backoff(lambda: self._open(payload))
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
                    raise RetryableError(f"HTTP {err.code}: {err.reason}") from err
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

            event_type = payload.get("type")
            if event_name == "error" or event_type == "error":
                self._raise_stream_error(payload.get("error", payload))
            elif "error" in payload:
                self._raise_stream_error(payload["error"])

            if payload.get("usage"):
                usage.update(payload["usage"])
            if event_type == "message_start":
                usage.update((payload.get("message") or {}).get("usage") or {})
            elif event_type == "message_delta":
                stop_reason = (payload.get("delta") or {}).get("stop_reason")
                usage.update(payload.get("usage") or {})
            elif event_type == "content_block_start":
                index = int(payload.get("index", len(blocks)))
                block = dict(payload.get("content_block") or {})
                blocks[index] = block
                if block.get("type") == "tool_use":
                    input_buffers[index] = ""
            elif event_type == "content_block_delta":
                index = int(payload.get("index", 0))
                delta = payload.get("delta") or {}
                if delta.get("type") == "text_delta":
                    text = delta.get("text", "")
                    blocks.setdefault(index, {"type": "text", "text": ""})["text"] = (
                        blocks.setdefault(index, {"type": "text", "text": ""}).get(
                            "text", ""
                        )
                        + text
                    )
                    if text:
                        on_text(text)
                elif delta.get("type") == "input_json_delta":
                    input_buffers[index] = input_buffers.get(index, "") + delta.get(
                        "partial_json", ""
                    )
            elif event_type == "content_block_stop":
                index = int(payload.get("index", 0))
                if index in input_buffers:
                    raw = input_buffers[index]
                    try:
                        blocks[index]["input"] = json.loads(raw) if raw else {}
                    except json.JSONDecodeError:
                        blocks[index]["input"] = {}
            elif payload.get("choices"):
                self._consume_openrouter_delta(
                    payload,
                    blocks,
                    on_text,
                    input_buffers,
                    openrouter_tool_blocks,
                )
                choice = payload["choices"][0]
                stop_reason = choice.get("finish_reason") or stop_reason

        return {
            "content": [blocks[index] for index in sorted(blocks)],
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
        payload: dict,
        blocks: dict[int, dict],
        on_text: TextCallback,
        input_buffers: dict[int, str],
        openrouter_tool_blocks: dict[int, int],
    ) -> None:
        delta = (payload.get("choices") or [{}])[0].get("delta") or {}
        text = delta.get("content") or ""
        if text:
            index = next(
                (idx for idx, block in blocks.items() if block.get("type") == "text"),
                None,
            )
            if index is None:
                index = _next_block_index(blocks)
                blocks[index] = {"type": "text", "text": ""}
            blocks[index]["text"] += text
            on_text(text)
        for tool_call in delta.get("tool_calls") or []:
            raw_index = tool_call.get("index")
            tool_index = (
                int(raw_index) if raw_index is not None else len(openrouter_tool_blocks)
            )
            block_index = openrouter_tool_blocks.get(tool_index)
            if block_index is None:
                block_index = _next_block_index(blocks)
                openrouter_tool_blocks[tool_index] = block_index
                blocks[block_index] = {"type": "tool_use", "input": {}}
            block = blocks[block_index]
            function = tool_call.get("function") or {}
            if function.get("name"):
                block["name"] = function["name"]
            if tool_call.get("id"):
                block["id"] = tool_call["id"]
            arguments = function.get("arguments")
            if arguments:
                input_buffers[tool_index] = (
                    input_buffers.get(tool_index, "") + arguments
                )
                try:
                    block["input"] = json.loads(input_buffers[tool_index])
                except json.JSONDecodeError:
                    pass


def _next_block_index(blocks: dict[int, dict]) -> int:
    """返回不与已有 content block 冲突的新索引。"""
    return max(blocks, default=-1) + 1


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


def make_default_provider() -> MessagesAPIProvider:
    """在调用时读取环境变量，创建默认 provider。"""
    openrouter_key = os.environ.get("OPENROUTER_API_KEY", "")
    anthropic_key = os.environ.get("ANTHROPIC_API_KEY", "")
    if openrouter_key:
        return MessagesAPIProvider(
            endpoint=os.environ.get(
                "OPENROUTER_API_URL", "https://openrouter.ai/api/v1/messages"
            ),
            api_key=openrouter_key,
            model=os.environ.get("MODEL", "anthropic/claude-opus-4.5"),
            timeout=float(os.environ.get("API_TIMEOUT", "120")),
            openrouter=True,
        )
    return MessagesAPIProvider(
        endpoint=os.environ.get(
            "ANTHROPIC_API_URL", "https://api.anthropic.com/v1/messages"
        ),
        api_key=anthropic_key,
        model=os.environ.get("MODEL", "claude-opus-4-5"),
        timeout=float(os.environ.get("API_TIMEOUT", "120")),
    )
