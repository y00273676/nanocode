from __future__ import annotations

"""Manage multiple MCP server processes."""

from config.normalize import NormalizedMCPServer
from mcp_client import MCPClient
from tool_types import FatalError, RetryableError


class MCPManager:
    def __init__(self, servers: list[NormalizedMCPServer]):
        self._servers = servers
        self._clients: dict[str, MCPClient] = {}
        self._tool_index: dict[str, MCPClient] = {}

    @classmethod
    def from_config(cls, servers: list[NormalizedMCPServer]) -> "MCPManager":
        mgr = cls(servers)
        mgr.start_all()
        return mgr

    def start_all(self) -> list[str]:
        errors: list[str] = []
        for server in self._servers:
            if server.name in self._clients:
                continue
            try:
                client = MCPClient(server)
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
                        "description": tool.get("description") or f"MCP tool from {client.server.name}",
                        "input_schema": input_schema,
                    }
                )
        return schemas

    def call(self, qualified_name: str, arguments: dict) -> str:
        client = self._tool_index.get(qualified_name)
        if not client:
            raise FatalError(
                f"unknown MCP tool {qualified_name}",
                error_type="tool_not_found",
                suggestion="Use tools from the MCP tools/list response",
            )
        try:
            return client.call_tool(qualified_name, arguments)
        except RetryableError:
            raise
        except FatalError:
            raise
        except (ConnectionError, TimeoutError, OSError) as err:
            raise RetryableError(str(err)) from err
        except Exception as err:
            raise FatalError(str(err), error_type="mcp_error") from err

    @property
    def server_names(self) -> list[str]:
        return list(self._clients.keys())
