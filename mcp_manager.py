"""Manage multiple MCP server processes."""

from __future__ import annotations

from config.normalize import NormalizedMCPServer
from mcp_client import MCPClient
from result_types import ToolResult
from sandbox import SandboxPolicy
from tool_types import FatalError, RetryableError


class MCPManager:
    def __init__(
        self,
        servers: list[NormalizedMCPServer],
        sandbox: SandboxPolicy | None = None,
    ):
        self._servers = servers
        self._sandbox = sandbox
        self._clients: dict[str, MCPClient] = {}
        self._tool_index: dict[str, MCPClient] = {}

    @classmethod
    def from_config(
        cls,
        servers: list[NormalizedMCPServer],
        sandbox: SandboxPolicy | None = None,
    ) -> "MCPManager":
        mgr = cls(servers, sandbox=sandbox)
        mgr.start_all()
        return mgr

    def start_all(self) -> list[str]:
        errors: list[str] = []
        for server in self._servers:
            if server.name in self._clients:
                continue
            try:
                client = MCPClient(server, sandbox=self._sandbox)
                client.start()
                self._clients[server.name] = client
                for tool in client.tools:
                    qname = client.qualified_name(tool["name"])
                    self._tool_index[qname] = client
            except Exception as err:
                errors.append(f"{server.name}: {err}")
        return errors

    def shutdown(self) -> None:
        for client in self._clients.values():
            client.shutdown()
        self._clients.clear()
        self._tool_index.clear()

    def tool_schemas(self) -> list[dict]:
        self._refresh_tools()
        schemas = []
        for client in self._clients.values():
            for tool in client.tools:
                qname = client.qualified_name(tool["name"])
                input_schema = tool.get("inputSchema") or {
                    "type": "object",
                    "properties": {},
                }
                schemas.append(
                    {
                        "name": qname,
                        "description": tool.get("description")
                        or f"MCP tool from {client.server.name}",
                        "input_schema": input_schema,
                    }
                )
        return schemas

    def call_result(self, qualified_name: str, arguments: dict) -> ToolResult:
        self._refresh_tools()
        client = self._tool_index.get(qualified_name)
        if not client:
            raise FatalError(
                f"unknown MCP tool {qualified_name}",
                error_type="tool_not_found",
                suggestion="Use tools from the MCP tools/list response",
            )
        try:
            return client.call_tool_result(qualified_name, arguments)
        except RetryableError:
            raise
        except FatalError:
            raise
        except (ConnectionError, TimeoutError, OSError) as err:
            raise RetryableError(str(err)) from err
        except Exception as err:
            raise FatalError(str(err), error_type="mcp_error") from err

    def call(self, qualified_name: str, arguments: dict) -> str:
        """兼容旧调用方，返回 MCP 工具的模型文本。"""
        result = self.call_result(qualified_name, arguments)
        if result.is_failure():
            raise FatalError(result.content, error_type=result.error_type)
        return result.to_model_text()

    def _refresh_tools(self) -> None:
        changed = False
        for client in self._clients.values():
            if client.refresh_tools():
                changed = True
        if not changed:
            return
        self._tool_index.clear()
        for client in self._clients.values():
            for tool in client.tools:
                self._tool_index[client.qualified_name(tool["name"])] = client

    @property
    def server_names(self) -> list[str]:
        return list(self._clients.keys())
