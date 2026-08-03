from __future__ import annotations

import unittest
from types import SimpleNamespace

from mcp_manager import MCPManager


class FakeClient:
    def __init__(
        self, server_name: str, tools: list[dict], refreshed_tools: list[dict]
    ):
        self.server = SimpleNamespace(name=server_name)
        self.tools = tools
        self._refreshed_tools = refreshed_tools
        self.refresh_calls = 0

    def refresh_tools(self) -> bool:
        self.refresh_calls += 1
        self.tools = self._refreshed_tools
        return True

    def qualified_name(self, tool_name: str) -> str:
        return f"mcp__{self.server.name}__{tool_name}"


class StableFakeClient(FakeClient):
    def refresh_tools(self) -> bool:
        self.refresh_calls += 1
        return False


class TestMCPManagerRefresh(unittest.TestCase):
    def test_refreshes_all_dirty_clients_and_rebuilds_complete_index(self):
        first = FakeClient(
            "first",
            [{"name": "old_first"}],
            [{"name": "new_first"}],
        )
        second = FakeClient(
            "second",
            [{"name": "old_second"}],
            [{"name": "new_second"}],
        )
        manager = MCPManager([])
        manager._clients = {"first": first, "second": second}
        manager._tool_index = {
            "mcp__first__old_first": first,
            "mcp__second__old_second": second,
        }

        manager._refresh_tools()

        self.assertEqual(first.refresh_calls, 1)
        self.assertEqual(second.refresh_calls, 1)
        self.assertEqual(
            set(manager._tool_index),
            {"mcp__first__new_first", "mcp__second__new_second"},
        )
        self.assertIs(manager._tool_index["mcp__first__new_first"], first)
        self.assertIs(manager._tool_index["mcp__second__new_second"], second)

    def test_does_not_rebuild_index_when_no_client_changed(self):
        first = StableFakeClient("first", [{"name": "first"}], [])
        second = StableFakeClient("second", [{"name": "second"}], [])
        manager = MCPManager([])
        manager._clients = {"first": first, "second": second}
        index = {
            "mcp__first__first": first,
            "mcp__second__second": second,
        }
        manager._tool_index = index

        manager._refresh_tools()

        self.assertEqual(first.refresh_calls, 1)
        self.assertEqual(second.refresh_calls, 1)
        self.assertIs(manager._tool_index, index)
        self.assertEqual(set(manager._tool_index), set(index))


if __name__ == "__main__":
    unittest.main()
