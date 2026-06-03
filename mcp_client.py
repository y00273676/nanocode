from __future__ import annotations

"""MCP 客户端：同时支持 stdio 和流式 HTTP 传输。"""

import json
import os
import urllib.error
import urllib.request
import subprocess
import threading

from config.normalize import NormalizedMCPServer

MCP_PROTOCOL_VERSION = os.environ.get("MCP_PROTOCOL_VERSION", "2025-06-18")


class MCPClient:
    def __init__(self, server: NormalizedMCPServer):
        self.server = server
        self._proc: subprocess.Popen | None = None
        self._lock = threading.Lock()
        self._next_id = 0
        self._tools: list[dict] = []
        self._session_id: str | None = None
        self._protocol_version = MCP_PROTOCOL_VERSION
        self._mode = "stdio"

    def start(self) -> None:
        """打开传输通道，并拉取服务器提供的工具列表。

        这里会先做最小握手，确认服务器愿意说话，然后把它提供的
        工具缓存起来，供后续整个会话使用。
        """
        if self.server.command:
            self._mode = "stdio"
            self._start_stdio()
            return
        if self.server.url:
            self._mode = "http"
            self._start_http()
            return
        raise ValueError(f"MCP server {self.server.name} has no command or url")

    def _start_stdio(self) -> None:
        # stdio 类型的 MCP 服务会被我们当作子进程启动。
        # 它们用换行分隔的 JSON 通信，所以只靠普通管道就能支持。
        env = {**os.environ, **self.server.env}
        self._proc = subprocess.Popen(
            [self.server.command, *self.server.args],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            env=env,
        )
        self._request(
            "initialize",
            {
                "protocolVersion": MCP_PROTOCOL_VERSION,
                "capabilities": {},
                "clientInfo": {"name": "nanocode", "version": "0.1.0"},
            },
        )
        self._notify("notifications/initialized", {})
        listed = self._request("tools/list", {})
        self._tools = listed.get("tools", [])

    def _start_http(self) -> None:
        # HTTP 类型的服务可能会建立 session，所以我们要记住 session id，
        # 这样后续请求才能继续接在同一个服务端状态上。
        init_result = self._http_request(
            "initialize",
            {
                "protocolVersion": MCP_PROTOCOL_VERSION,
                "capabilities": {},
                "clientInfo": {"name": "nanocode", "version": "0.1.0"},
            },
            expect_response=True,
            include_session=False,
        )
        self._protocol_version = init_result.get("protocolVersion", MCP_PROTOCOL_VERSION)
        self._session_id = self._http_session_id_from_headers()
        self._http_notify("notifications/initialized", {})
        listed = self._http_request("tools/list", {}, expect_response=True)
        self._tools = listed.get("tools", [])

    def shutdown(self) -> None:
        """关闭传输并尽量清理 HTTP session。"""
        if self._mode == "http" and self._session_id:
            try:
                self._http_delete_session()
            except Exception:
                pass
        if self._proc and self._proc.poll() is None:
            try:
                self._proc.terminate()
                self._proc.wait(timeout=3)
            except subprocess.TimeoutExpired:
                self._proc.kill()
        self._proc = None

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
        prefix = f"mcp__{self.server.name}__"
        if not qualified_name.startswith(prefix):
            raise ValueError(f"unknown MCP tool: {qualified_name}")
        tool_name = qualified_name[len(prefix) :]
        if self._mode == "http":
            result = self._http_request(
                "tools/call", {"name": tool_name, "arguments": arguments}, expect_response=True
            )
        else:
            result = self._request("tools/call", {"name": tool_name, "arguments": arguments})
        content = result.get("content", [])
        texts = [block.get("text", "") for block in content if block.get("type") == "text"]
        if texts:
            return "\n".join(texts)
        if result.get("isError"):
            return f"error: {result}"
        return json.dumps(result)

    def _notify(self, method: str, params: dict) -> None:
        if not self._proc or not self._proc.stdin:
            return
        msg = {"jsonrpc": "2.0", "method": method, "params": params}
        with self._lock:
            self._proc.stdin.write(json.dumps(msg) + "\n")
            self._proc.stdin.flush()

    def _request(self, method: str, params: dict) -> dict:
        """通过 stdio 发出一次 JSON-RPC 请求，并等待对应响应。"""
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
                    raise RuntimeError(f"MCP {self.server.name} closed stdout")
                data = json.loads(line)
                if data.get("id") == req_id:
                    if "error" in data:
                        raise RuntimeError(data["error"])
                    return data.get("result", {})

    def _http_headers(self, *, include_session: bool = True) -> dict[str, str]:
        """构造 HTTP MCP 传输所需的请求头。"""
        headers = {
            "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream",
            "MCP-Protocol-Version": self._protocol_version,
        }
        if include_session and self._session_id:
            headers["Mcp-Session-Id"] = self._session_id
        return headers

    def _http_session_id_from_headers(self) -> str | None:
        """从响应头里读取服务器可能返回的 session id。"""
        return self._last_response_headers.get("Mcp-Session-Id") if hasattr(self, "_last_response_headers") else None

    def _http_open(self, body: dict, *, include_session: bool = True):
        """向 HTTP MCP 端点发起一个 POST 请求。"""
        if not self.server.url:
            raise RuntimeError("MCP HTTP url missing")
        request = urllib.request.Request(
            self.server.url,
            data=json.dumps(body).encode(),
            headers=self._http_headers(include_session=include_session),
            method="POST",
        )
        return urllib.request.urlopen(request)

    def _http_post(self, body: dict, *, include_session: bool = True):
        """发送 POST 请求，并保留最新的响应头。"""
        try:
            response = self._http_open(body, include_session=include_session)
        except urllib.error.HTTPError as err:
            raise RuntimeError(f"MCP HTTP {self.server.name}: {err.code} {err.reason}") from err
        self._last_response_headers = dict(response.headers.items())
        session_id = self._http_session_id_from_headers()
        if session_id:
            self._session_id = session_id
        return response

    def _http_read_json(self, response) -> dict:
        """把普通 JSON 响应体解码成 Python 字典。"""
        payload = response.read().decode("utf-8")
        if not payload.strip():
            return {}
        data = json.loads(payload)
        if "error" in data:
            raise RuntimeError(data["error"])
        return data.get("result", {})

    def _http_read_sse(self, response, req_id: int) -> dict:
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

    def _http_request(
        self,
        method: str,
        params: dict,
        *,
        expect_response: bool,
        include_session: bool = True,
    ) -> dict:
        # request id 的作用是把响应和触发它的请求对应起来。
        # 在流式传输里，这一点尤其重要，因为可能同时有多个响应在路上。
        self._next_id += 1
        req_id = self._next_id
        body = {"jsonrpc": "2.0", "id": req_id, "method": method, "params": params}
        response = self._http_post(body, include_session=include_session)

        if not expect_response:
            return {}

        content_type = response.headers.get_content_type()
        if content_type == "application/json":
            return self._http_read_json(response)
        if content_type == "text/event-stream":
            return self._http_read_sse(response, req_id)
        return self._http_read_json(response)

    def _http_notify(self, method: str, params: dict) -> None:
        """发一个“只通知、不等回复”的消息给服务器。"""
        if not self.server.url:
            return
        body = {"jsonrpc": "2.0", "method": method, "params": params}
        try:
            self._http_post(body)
        except RuntimeError:
            # 这是尽力而为的通知；有些无状态服务器会直接拒绝它。
            pass

    def _http_delete_session(self) -> None:
        """尽力清理基于 session 的 HTTP 服务状态。"""
        if not self.server.url or not self._session_id:
            return
        request = urllib.request.Request(
            self.server.url,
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
