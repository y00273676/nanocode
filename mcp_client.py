"""MCP 客户端：同时支持 stdio 和流式 HTTP 传输。

传输层（怎么发消息、收响应）和业务层（初始化、拉工具列表、调用工具）
已经分离开了，这样后面加新的传输方式（比如 WebSocket）时不用动业务代码。
"""

from __future__ import annotations

import json
import os
import queue
import selectors
import subprocess
import threading
import time
import urllib.error
import urllib.request
from collections.abc import Callable, Mapping
from typing import Protocol

from config.normalize import NormalizedMCPServer
from errors import FatalError
from nanocode_version import __version__ as NANOCODE_VERSION
from result_types import ToolResult
from sandbox import SandboxPolicy

MCP_PROTOCOL_VERSION = os.environ.get("MCP_PROTOCOL_VERSION", "2025-06-18")
_MCP_FALLBACK_JSON_MAX_CHARS = 4096
_MCP_TEXT_MAX_CHARS = 4096
_ANTHROPIC_IMAGE_MIME_TYPES = frozenset(
    {"image/jpeg", "image/png", "image/gif", "image/webp"}
)


def _bounded_mcp_block_json(block: object) -> str:
    """把不支持的 MCP 块编码成有界的 JSON 文本。"""
    kind = block.get("type", "unknown") if isinstance(block, dict) else "unknown"
    try:
        encoded = json.dumps(
            block,
            ensure_ascii=False,
            sort_keys=True,
            separators=(",", ":"),
        )
    except (TypeError, ValueError):
        encoded = json.dumps(
            {"type": kind, "repr": repr(block)},
            ensure_ascii=False,
            sort_keys=True,
            separators=(",", ":"),
        )
    if len(encoded) <= _MCP_FALLBACK_JSON_MAX_CHARS:
        return encoded

    prefix_length = _MCP_FALLBACK_JSON_MAX_CHARS // 2
    while True:
        bounded = json.dumps(
            {
                "type": kind,
                "truncated": True,
                "original_chars": len(encoded),
                "json_prefix": encoded[:prefix_length],
            },
            ensure_ascii=False,
            sort_keys=True,
            separators=(",", ":"),
        )
        if len(bounded) <= _MCP_FALLBACK_JSON_MAX_CHARS or prefix_length == 0:
            return bounded
        prefix_length //= 2


def _bounded_mcp_text(text: str) -> str:
    """限制服务端文本，避免单个 MCP 响应挤占整个对话上下文。"""
    if len(text) <= _MCP_TEXT_MAX_CHARS:
        return text
    suffix = f"\n(truncated after {_MCP_TEXT_MAX_CHARS} of {len(text)} characters)"
    return text[: _MCP_TEXT_MAX_CHARS - len(suffix)] + suffix


def _mcp_content_to_message_blocks(content: object) -> list[dict] | None:
    """把 MCP 内容块转换为 Anthropic Messages API 可接受的块。"""
    if not isinstance(content, list):
        return None

    converted: list[dict] = []
    for block in content:
        if isinstance(block, dict) and block.get("type") == "text":
            text = block.get("text")
            if isinstance(text, str):
                converted.append({"type": "text", "text": _bounded_mcp_text(text)})
                continue

        if isinstance(block, dict) and block.get("type") == "image":
            data = block.get("data")
            mime_type = block.get("mimeType")
            normalized_mime_type = (
                mime_type.lower() if isinstance(mime_type, str) else ""
            )
            if (
                isinstance(data, str)
                and normalized_mime_type in _ANTHROPIC_IMAGE_MIME_TYPES
            ):
                converted.append(
                    {
                        "type": "image",
                        "source": {
                            "type": "base64",
                            "media_type": normalized_mime_type,
                            "data": data,
                        },
                    }
                )
                continue

        if isinstance(block, dict) and block.get("type") == "resource":
            resource = block.get("resource")
            if isinstance(resource, dict) and isinstance(resource.get("text"), str):
                resource_text = {
                    "type": "resource",
                    "uri": resource.get("uri", ""),
                    "text": _bounded_mcp_text(resource["text"]),
                }
                if resource.get("mimeType") is not None:
                    resource_text["mimeType"] = resource["mimeType"]
                converted.append(
                    {
                        "type": "text",
                        "text": _bounded_mcp_block_json(resource_text),
                    }
                )
                continue

        converted.append(
            {
                "type": "text",
                "text": _bounded_mcp_block_json(block),
            }
        )
    return converted


def _initialize_params() -> dict:
    """构造 MCP initialize 请求参数。"""
    return {
        "protocolVersion": MCP_PROTOCOL_VERSION,
        "capabilities": {},
        "clientInfo": {"name": "nanocode", "version": NANOCODE_VERSION},
    }


class MCPTransport(Protocol):
    """传输层接口：所有传输实现都要满足这个契约。

    request() 发一次请求并等响应；notify() 发完不等响应；
    shutdown() 清理连接。这样业务层就不用关心底层是 stdio 还是 HTTP。
    """

    def request(self, method: str, params: dict) -> dict: ...
    def notify(self, method: str, params: dict) -> None: ...
    def shutdown(self) -> None: ...


class StdioTransport:
    """通过子进程的 stdin/stdout 做 JSON-RPC 通信。

    stdio 类型的 MCP 服务会被我们当作子进程启动。
    它们用换行分隔的 JSON 通信，所以只靠普通管道就能支持。
    """

    def __init__(
        self,
        command: str,
        args: list[str],
        env: dict[str, str],
        sandbox: SandboxPolicy | None = None,
        timeout: float = 30.0,
        notification_handler: Callable[[str, dict], None] | None = None,
    ):
        self._command = command
        self._args = args
        self._env = env
        self._sandbox = sandbox
        self._timeout = timeout
        self._notification_handler = notification_handler
        self._proc: subprocess.Popen | None = None
        self._lock = threading.Lock()
        self._next_id = 0
        self._stderr_lines: list[str] = []
        self._stderr_thread: threading.Thread | None = None

    def start(self) -> None:
        full_env = {**os.environ, **self._env}
        popen_kwargs = {
            "stdin": subprocess.PIPE,
            "stdout": subprocess.PIPE,
            "stderr": subprocess.PIPE,
            "text": True,
            "env": full_env,
        }
        if self._sandbox is not None:
            popen_kwargs.update(
                self._sandbox.child_process_kwargs(
                    env=full_env,
                    extra_env_keys=tuple(self._env),
                )
            )
            command = None
            if self._sandbox.os_isolation.strip().lower() != "none":
                command = self._sandbox.wrap_os_command(
                    [self._command, *self._args],
                    cwd=popen_kwargs.get("cwd", self._sandbox.workspace_root),
                    env=popen_kwargs.get("env", full_env),
                )
                if command:
                    popen_kwargs.setdefault("cwd", self._sandbox.workspace_root)
        else:
            command = None
        self._proc = subprocess.Popen(
            command or [self._command, *self._args], **popen_kwargs
        )
        self._stderr_thread = threading.Thread(
            target=self._drain_stderr,
            name="nanocode-mcp-stderr",
            daemon=True,
        )
        self._stderr_thread.start()

    def request(self, method: str, params: dict) -> dict:
        if not self._proc or not self._proc.stdin or not self._proc.stdout:
            raise RuntimeError("MCP process not running")
        self._next_id += 1
        req_id = self._next_id
        msg = {"jsonrpc": "2.0", "id": req_id, "method": method, "params": params}
        with self._lock:
            self._proc.stdin.write(json.dumps(msg) + "\n")
            self._proc.stdin.flush()
            deadline = time.monotonic() + self._timeout
            while True:
                line = self._readline_with_timeout(
                    max(0.0, deadline - time.monotonic())
                )
                if not line:
                    raise RuntimeError(self._stderr_message("MCP server closed stdout"))
                try:
                    data = json.loads(line)
                except json.JSONDecodeError as err:
                    raise RuntimeError(
                        f"MCP returned invalid JSON: {line[:200]}"
                    ) from err
                if data.get("id") == req_id:
                    if "error" in data:
                        raise RuntimeError(data["error"])
                    return data.get("result", {})
                self._handle_notification(data)

    def notify(self, method: str, params: dict) -> None:
        if not self._proc or not self._proc.stdin:
            return
        msg = {"jsonrpc": "2.0", "method": method, "params": params}
        with self._lock:
            self._proc.stdin.write(json.dumps(msg) + "\n")
            self._proc.stdin.flush()

    def shutdown(self) -> None:
        proc = self._proc
        if proc and proc.poll() is None:
            try:
                proc.terminate()
                proc.wait(timeout=3)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
        if self._stderr_thread:
            self._stderr_thread.join(timeout=1)
            self._stderr_thread = None
        if proc:
            for stream in (proc.stdin, proc.stdout, proc.stderr):
                if stream:
                    stream.close()
        self._proc = None

    @property
    def stderr(self) -> str:
        """返回 MCP stderr 的有界诊断内容。"""
        return "".join(self._stderr_lines)

    def _drain_stderr(self) -> None:
        if not self._proc or not self._proc.stderr:
            return
        for line in self._proc.stderr:
            if len(self._stderr_lines) < 200:
                self._stderr_lines.append(line)

    def _readline_with_timeout(self, timeout: float) -> str:
        if not self._proc or not self._proc.stdout:
            raise RuntimeError("MCP process not running")
        stdout = self._proc.stdout
        if timeout <= 0:
            raise TimeoutError(f"MCP request timed out after {self._timeout}s")

        if os.name == "posix":
            try:
                with selectors.DefaultSelector() as selector:
                    selector.register(stdout, selectors.EVENT_READ)
                    if not selector.select(timeout):
                        raise TimeoutError(
                            f"MCP request timed out after {self._timeout}s"
                        )
                    return stdout.readline()
            except TimeoutError:
                raise
            except (OSError, ValueError):
                pass

        # Windows pipes 不支持 selector，使用一次性读取线程作为兼容后备。
        lines: queue.Queue[str] = queue.Queue(maxsize=1)

        def read_line() -> None:
            try:
                lines.put(stdout.readline())
            except Exception as err:
                lines.put(f"__NANOCODE_READ_ERROR__:{err}")

        threading.Thread(target=read_line, daemon=True).start()
        try:
            line = lines.get(timeout=timeout)
        except queue.Empty as err:
            raise TimeoutError(f"MCP request timed out after {self._timeout}s") from err
        if line.startswith("__NANOCODE_READ_ERROR__:"):
            raise RuntimeError(line)
        return line

    def _handle_notification(self, data: dict) -> None:
        method = data.get("method")
        if method and self._notification_handler:
            self._notification_handler(method, data.get("params") or {})

    def _stderr_message(self, default: str) -> str:
        details = self.stderr.strip()
        return f"{default}: {details[:500]}" if details else default


class HTTPTransport:
    """通过 HTTP POST + SSE 流做 JSON-RPC 通信。

    HTTP 类型的服务可能会建立 session，所以我们要记住 session id，
    这样后续请求才能继续接在同一个服务端状态上。
    """

    def __init__(
        self,
        url: str,
        protocol_version: str = MCP_PROTOCOL_VERSION,
        headers: dict[str, str] | None = None,
        timeout: float = 30.0,
        notification_handler: Callable[[str, dict], None] | None = None,
    ):
        self._url = url
        self._protocol_version = protocol_version
        self._headers = dict(headers or {})
        self._timeout = timeout
        self._notification_handler = notification_handler
        self._session_id: str | None = None
        self._next_id = 0
        self._last_response_headers: dict[str, str] = {}

    def request(self, method: str, params: dict) -> dict:
        self._next_id += 1
        req_id = self._next_id
        body = {"jsonrpc": "2.0", "id": req_id, "method": method, "params": params}
        response = self._post(body)
        try:
            content_type = response.headers.get_content_type()
            if content_type == "text/event-stream":
                return self._read_sse(response, req_id)
            return self._read_json(response)
        finally:
            response.close()

    def notify(self, method: str, params: dict) -> None:
        body = {"jsonrpc": "2.0", "method": method, "params": params}
        response = None
        try:
            response = self._post(body)
        except RuntimeError:
            # 这是尽力而为的通知；有些无状态服务器会直接拒绝它。
            pass
        finally:
            if response is not None:
                response.close()

    def delete_session(self) -> None:
        """尽力清理基于 session 的 HTTP 服务状态。"""
        if not self._session_id:
            return
        request = urllib.request.Request(
            self._url,
            headers={
                **self._headers,
                "Mcp-Session-Id": self._session_id,
                "MCP-Protocol-Version": self._protocol_version,
            },
            method="DELETE",
        )
        try:
            with urllib.request.urlopen(request, timeout=self._timeout):
                pass
        except Exception:
            pass

    def shutdown(self) -> None:
        self.delete_session()

    @property
    def session_id(self) -> str | None:
        return self._session_id

    @property
    def protocol_version(self) -> str:
        return self._protocol_version

    @protocol_version.setter
    def protocol_version(self, value: str) -> None:
        self._protocol_version = value

    def _post(self, body: dict, *, include_session: bool = True):
        """发送 POST 请求，并保留最新的响应头。"""
        headers = {
            **self._headers,
            "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream",
            "MCP-Protocol-Version": self._protocol_version,
        }
        if include_session and self._session_id:
            headers["Mcp-Session-Id"] = self._session_id
        request = urllib.request.Request(
            self._url,
            data=json.dumps(body).encode(),
            headers=headers,
            method="POST",
        )
        try:
            response = urllib.request.urlopen(request, timeout=self._timeout)
        except urllib.error.HTTPError as err:
            message = f"MCP HTTP: {err.code} {err.reason}"
            try:
                err.close()
            except Exception:
                # 关闭失败不能覆盖原始 HTTP 错误信息。
                pass
            raise RuntimeError(message) from err
        try:
            self._last_response_headers = dict(response.headers.items())
            session_id = next(
                (
                    value
                    for name, value in self._last_response_headers.items()
                    if name.lower() == "mcp-session-id"
                ),
                None,
            )
        except Exception:
            response.close()
            raise
        if session_id:
            self._session_id = session_id
        return response

    def _read_json(self, response) -> dict:
        """把普通 JSON 响应体解码成 Python 字典。"""
        payload = response.read().decode("utf-8")
        if not payload.strip():
            return {}
        data = json.loads(payload)
        if "error" in data:
            raise RuntimeError(data["error"])
        return data.get("result", {})

    def _read_sse(self, response, req_id: int) -> dict:
        """读取流式事件响应，直到拿到对应 request id 的结果。"""
        event_data: list[str] = []
        for raw_line in response:
            line = raw_line.decode("utf-8", errors="replace").rstrip("\r\n")
            if not line:
                if not event_data:
                    continue
                payload = "\n".join(event_data).strip()
                event_data = []
                if not payload:
                    continue
                try:
                    data = json.loads(payload)
                except json.JSONDecodeError:
                    continue
                if data.get("id") == req_id:
                    if "error" in data:
                        raise RuntimeError(data["error"])
                    return data.get("result", {})
                method = data.get("method")
                if method and self._notification_handler:
                    self._notification_handler(method, data.get("params") or {})
                continue
            if line.startswith("data:"):
                event_data.append(line[5:].lstrip())
        raise RuntimeError("MCP HTTP stream ended before response")


class MCPClient:
    """MCP 业务层：初始化握手、拉工具列表、调用工具。

    传输细节委托给 MCPTransport 实现，自己只关心协议层面的逻辑。
    """

    def __init__(
        self, server: NormalizedMCPServer, sandbox: SandboxPolicy | None = None
    ):
        self.server = server
        self._sandbox = sandbox
        self._transport: MCPTransport | None = None
        self._tools: list[dict] = []
        self._tools_dirty = False

    def start(self) -> None:
        """打开传输通道，并拉取服务器提供的工具列表。

        这里会先做最小握手，确认服务器愿意说话，然后把它提供的
        工具缓存起来，供后续整个会话使用。
        """
        if self.server.command:
            self._start_stdio()
        elif self.server.url:
            self._start_http()
        else:
            raise ValueError(f"MCP server {self.server.name} has no command or url")

    def _start_stdio(self) -> None:
        command = self.server.command
        if command is None:
            raise ValueError(f"MCP server {self.server.name} has no command")
        if self._sandbox:
            self._sandbox.check_command(" ".join([command, *self.server.args]))
        transport = StdioTransport(
            command,
            self.server.args,
            self.server.env,
            sandbox=self._sandbox,
            timeout=self.server.timeout,
            notification_handler=self._handle_notification,
        )
        try:
            transport.start()
            transport.request("initialize", _initialize_params())
            transport.notify("notifications/initialized", {})
            self._transport = transport
            self._tools = self._list_tools(transport)
        except Exception:
            transport.shutdown()
            raise

    def _start_http(self) -> None:
        url = self.server.url
        if url is None:
            raise ValueError(f"MCP server {self.server.name} has no url")
        if self._sandbox:
            self._sandbox.check_network(url)
        transport = HTTPTransport(
            url,
            headers=self.server.headers,
            timeout=self.server.timeout,
            notification_handler=self._handle_notification,
        )
        try:
            init_result = transport.request("initialize", _initialize_params())
            transport.protocol_version = init_result.get(
                "protocolVersion", MCP_PROTOCOL_VERSION
            )
            transport.notify("notifications/initialized", {})
            self._transport = transport
            self._tools = self._list_tools(transport)
        except Exception:
            transport.shutdown()
            raise

    def shutdown(self) -> None:
        if self._transport:
            self._transport.shutdown()
        self._transport = None

    def refresh_tools(self) -> bool:
        """在收到 tools/list_changed 后刷新工具列表。"""
        if not self._tools_dirty or not self._transport:
            return False
        self._tools = self._list_tools(self._transport)
        self._tools_dirty = False
        return True

    def _list_tools(self, transport: MCPTransport) -> list[dict]:
        tools: list[dict] = []
        cursor: str | None = None
        while True:
            params = {"cursor": cursor} if cursor else {}
            page = transport.request("tools/list", params)
            tools.extend(page.get("tools", []))
            next_cursor = page.get("nextCursor")
            if not next_cursor or next_cursor == cursor:
                return tools
            cursor = next_cursor

    def _handle_notification(self, method: str, _params: dict) -> None:
        if method in {"notifications/tools/list_changed", "tools/list_changed"}:
            self._tools_dirty = True

    @property
    def tools(self) -> list[dict]:
        return self._tools

    def qualified_name(self, tool_name: str) -> str:
        return f"mcp__{self.server.name}__{tool_name}"

    def call_tool_result(self, qualified_name: str, arguments: dict) -> ToolResult:
        """调用一个 MCP 工具，并把结果整理成 agent 循环可用的文本。

        MCP 工具有时会返回更丰富的内容块，但我们的 agent 循环大多只
        需要一个普通字符串，方便继续喂回模型。
        """
        if not self._transport:
            raise RuntimeError("MCP client not started")
        self.refresh_tools()
        prefix = f"mcp__{self.server.name}__"
        if not qualified_name.startswith(prefix):
            raise ValueError(f"unknown MCP tool: {qualified_name}")
        tool_name = qualified_name[len(prefix) :]
        result = self._transport.request(
            "tools/call", {"name": tool_name, "arguments": arguments}
        )
        if not isinstance(result, Mapping):
            return ToolResult.fatal(
                "mcp_protocol_error",
                "MCP tools/call returned a non-object result",
            )
        content = result.get("content", [])
        if not isinstance(content, list):
            return ToolResult.fatal(
                "mcp_protocol_error",
                "MCP tools/call returned non-list content",
            )
        texts = [
            _bounded_mcp_text(block["text"])
            for block in content
            if isinstance(block, Mapping)
            and block.get("type") == "text"
            and isinstance(block.get("text"), str)
        ]
        message_blocks = _mcp_content_to_message_blocks(content)
        if result.get("isError"):
            message = (
                _bounded_mcp_text("\n".join(texts))
                if texts
                else _bounded_mcp_block_json(result)
            )
            return ToolResult.fatal(
                "mcp_tool_error",
                message,
                content_blocks=message_blocks,
            )
        return ToolResult.success(
            _bounded_mcp_text("\n".join(texts))
            if texts
            else _bounded_mcp_block_json(result),
            content_blocks=message_blocks,
        )

    def call_tool(self, qualified_name: str, arguments: dict) -> str:
        """兼容旧调用方，失败时抛出结构化 MCP 异常。"""
        result = self.call_tool_result(qualified_name, arguments)
        if result.is_failure():
            raise FatalError(result.content, error_type=result.error_type)
        return result.to_model_text()
