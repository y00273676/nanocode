from __future__ import annotations

"""MCP 客户端：同时支持 stdio 和流式 HTTP 传输。

传输层（怎么发消息、收响应）和业务层（初始化、拉工具列表、调用工具）
已经分离开了，这样后面加新的传输方式（比如 WebSocket）时不用动业务代码。
"""

import json
import os
import urllib.error
import urllib.request
import subprocess
import threading
from typing import Protocol

from config.normalize import NormalizedMCPServer

MCP_PROTOCOL_VERSION = os.environ.get("MCP_PROTOCOL_VERSION", "2025-06-18")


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

    def __init__(self, command: str, args: list[str], env: dict[str, str]):
        self._command = command
        self._args = args
        self._env = env
        self._proc: subprocess.Popen | None = None
        self._lock = threading.Lock()
        self._next_id = 0

    def start(self) -> None:
        full_env = {**os.environ, **self._env}
        self._proc = subprocess.Popen(
            [self._command, *self._args],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            env=full_env,
        )

    def request(self, method: str, params: dict) -> dict:
        if not self._proc or not self._proc.stdin or not self._proc.stdout:
            raise RuntimeError("MCP process not running")
        self._next_id += 1
        req_id = self._next_id
        msg = {"jsonrpc": "2.0", "id": req_id, "method": method, "params": params}
        with self._lock:
            self._proc.stdin.write(json.dumps(msg) + "\n")
            self._proc.stdin.flush()
            while True:
                line = self._proc.stdout.readline()
                if not line:
                    raise RuntimeError("MCP server closed stdout")
                data = json.loads(line)
                if data.get("id") == req_id:
                    if "error" in data:
                        raise RuntimeError(data["error"])
                    return data.get("result", {})

    def notify(self, method: str, params: dict) -> None:
        if not self._proc or not self._proc.stdin:
            return
        msg = {"jsonrpc": "2.0", "method": method, "params": params}
        with self._lock:
            self._proc.stdin.write(json.dumps(msg) + "\n")
            self._proc.stdin.flush()

    def shutdown(self) -> None:
        if self._proc and self._proc.poll() is None:
            try:
                self._proc.terminate()
                self._proc.wait(timeout=3)
            except subprocess.TimeoutExpired:
                self._proc.kill()
        self._proc = None


class HTTPTransport:
    """通过 HTTP POST + SSE 流做 JSON-RPC 通信。

    HTTP 类型的服务可能会建立 session，所以我们要记住 session id，
    这样后续请求才能继续接在同一个服务端状态上。
    """

    def __init__(self, url: str, protocol_version: str = MCP_PROTOCOL_VERSION):
        self._url = url
        self._protocol_version = protocol_version
        self._session_id: str | None = None
        self._next_id = 0
        self._last_response_headers: dict[str, str] = {}

    def request(self, method: str, params: dict) -> dict:
        self._next_id += 1
        req_id = self._next_id
        body = {"jsonrpc": "2.0", "id": req_id, "method": method, "params": params}
        response = self._post(body)
        content_type = response.headers.get_content_type()
        if content_type == "text/event-stream":
            return self._read_sse(response, req_id)
        return self._read_json(response)

    def notify(self, method: str, params: dict) -> None:
        body = {"jsonrpc": "2.0", "method": method, "params": params}
        try:
            self._post(body)
        except RuntimeError:
            # 这是尽力而为的通知；有些无状态服务器会直接拒绝它。
            pass

    def delete_session(self) -> None:
        """尽力清理基于 session 的 HTTP 服务状态。"""
        if not self._session_id:
            return
        request = urllib.request.Request(
            self._url,
            headers={
                "Mcp-Session-Id": self._session_id,
                "MCP-Protocol-Version": self._protocol_version,
            },
            method="DELETE",
        )
        try:
            urllib.request.urlopen(request)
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
            response = urllib.request.urlopen(request)
        except urllib.error.HTTPError as err:
            raise RuntimeError(f"MCP HTTP: {err.code} {err.reason}") from err
        self._last_response_headers = dict(response.headers.items())
        session_id = self._last_response_headers.get("Mcp-Session-Id")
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
                continue
            if line.startswith("data:"):
                event_data.append(line[5:].lstrip())
        raise RuntimeError("MCP HTTP stream ended before response")


class MCPClient:
    """MCP 业务层：初始化握手、拉工具列表、调用工具。

    传输细节委托给 MCPTransport 实现，自己只关心协议层面的逻辑。
    """

    def __init__(self, server: NormalizedMCPServer):
        self.server = server
        self._transport: MCPTransport | None = None
        self._tools: list[dict] = []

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
        transport = StdioTransport(self.server.command, self.server.args, self.server.env)
        transport.start()
        transport.request(
            "initialize",
            {
                "protocolVersion": MCP_PROTOCOL_VERSION,
                "capabilities": {},
                "clientInfo": {"name": "nanocode", "version": "0.1.0"},
            },
        )
        transport.notify("notifications/initialized", {})
        listed = transport.request("tools/list", {})
        self._transport = transport
        self._tools = listed.get("tools", [])

    def _start_http(self) -> None:
        transport = HTTPTransport(self.server.url)
        init_result = transport.request(
            "initialize",
            {
                "protocolVersion": MCP_PROTOCOL_VERSION,
                "capabilities": {},
                "clientInfo": {"name": "nanocode", "version": "0.1.0"},
            },
        )
        transport.protocol_version = init_result.get("protocolVersion", MCP_PROTOCOL_VERSION)
        transport.notify("notifications/initialized", {})
        listed = transport.request("tools/list", {})
        self._transport = transport
        self._tools = listed.get("tools", [])

    def shutdown(self) -> None:
        if self._transport:
            self._transport.shutdown()
        self._transport = None

    @property
    def tools(self) -> list[dict]:
        return self._tools

    def qualified_name(self, tool_name: str) -> str:
        return f"mcp__{self.server.name}__{tool_name}"

    def call_tool(self, qualified_name: str, arguments: dict) -> str:
        """调用一个 MCP 工具，并把结果整理成 agent 循环可用的文本。

        MCP 工具有时会返回更丰富的内容块，但我们的 agent 循环大多只
        需要一个普通字符串，方便继续喂回模型。
        """
        if not self._transport:
            raise RuntimeError("MCP client not started")
        prefix = f"mcp__{self.server.name}__"
        if not qualified_name.startswith(prefix):
            raise ValueError(f"unknown MCP tool: {qualified_name}")
        tool_name = qualified_name[len(prefix):]
        result = self._transport.request("tools/call", {"name": tool_name, "arguments": arguments})
        content = result.get("content", [])
        texts = [block.get("text", "") for block in content if block.get("type") == "text"]
        if texts:
            return "\n".join(texts)
        if result.get("isError"):
            return f"error: {result}"
        return json.dumps(result)
