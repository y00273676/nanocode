"""Manage multiple MCP server processes."""

from __future__ import annotations

from collections.abc import Callable

from approval import ApprovalDecision, ApprovalRequest
from config.normalize import NormalizedMCPServer
from mcp_client import MCPClient
from result_types import ToolResult
from sandbox import SandboxPolicy
from tool_spec import SideEffectMetadata
from tool_types import FatalError, RetryableError

MCPServerAuthorizer = Callable[[ApprovalRequest], ApprovalDecision]


class MCPManager:
    def __init__(
        self,
        servers: list[NormalizedMCPServer],
        sandbox: SandboxPolicy | None = None,
        authorizer: MCPServerAuthorizer | None = None,
    ):
        self._servers = servers
        self._sandbox = sandbox
        self._authorizer = authorizer
        self._clients: dict[str, MCPClient] = {}
        self._tool_index: dict[str, MCPClient] = {}

    @classmethod
    def from_config(
        cls,
        servers: list[NormalizedMCPServer],
        sandbox: SandboxPolicy | None = None,
        authorizer: MCPServerAuthorizer | None = None,
    ) -> MCPManager:
        mgr = cls(servers, sandbox=sandbox, authorizer=authorizer)
        mgr.start_all()
        return mgr

    def start_all(self) -> list[str]:
        errors: list[str] = []
        for server in self._servers:
            if server.name in self._clients:
                continue
            try:
                self._authorize_start(server)
                client = MCPClient(server, sandbox=self._sandbox)
                client.start()
                self._clients[server.name] = client
                for tool in client.tools:
                    qname = client.qualified_name(tool["name"])
                    self._tool_index[qname] = client
            except Exception as err:
                errors.append(f"{server.name}: {err}")
        return errors

    def _authorize_start(self, server: NormalizedMCPServer) -> None:
        """在创建进程或网络传输前授权 MCP server。"""
        if self._authorizer is None:
            return
        request = self._start_request(server)
        if request is None:
            return
        decision = self._authorizer(request)
        if not isinstance(decision, ApprovalDecision):
            raise TypeError("MCP authorizer must return ApprovalDecision")
        if not decision.allowed:
            reason = decision.reason or "denied by approval policy"
            raise PermissionError(f"approval denied: {reason}")

    @staticmethod
    def _start_request(server: NormalizedMCPServer) -> ApprovalRequest | None:
        """按传输类型描述启动 MCP server 的副作用。"""
        if server.command:
            return ApprovalRequest(
                tool_name=f"mcp_server__{server.name}",
                args={
                    "server": server.name,
                    "command": server.command,
                    "args": list(server.args),
                },
                side_effects=SideEffectMetadata(
                    mutating=True,
                    external=True,
                    description="Starts a local MCP server process",
                ),
                targets=(" ".join([server.command, *server.args]),),
            )
        if server.url:
            return ApprovalRequest(
                tool_name=f"mcp_server__{server.name}",
                args={"server": server.name, "url": server.url},
                side_effects=SideEffectMetadata(
                    external=True,
                    network=True,
                    description="Connects to a remote MCP server",
                ),
                targets=(server.url,),
            )
        return None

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
