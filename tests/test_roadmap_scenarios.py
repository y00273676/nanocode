from __future__ import annotations

import os
import tempfile
import unittest
from unittest import mock

from agent_loop import run_agent_turn, run_tool_batch
from registry import make_registry
from result_types import ToolResult
from snapshots import SnapshotStore


class DynamicMCP:
    def __init__(self):
        self.schemas = [self._schema("old")]

    @staticmethod
    def _schema(name):
        return {
            "name": f"mcp__dynamic__{name}",
            "description": f"{name} tool",
            "input_schema": {"type": "object", "properties": {}},
        }

    def tool_schemas(self):
        return list(self.schemas)

    def call_result(self, qualified_name, arguments):
        return ToolResult.success("ok")


class TestRoadmapScenarios(unittest.TestCase):
    def test_test_failure_then_repair(self):
        with tempfile.TemporaryDirectory() as root:
            test_path = os.path.join(root, "test_demo.py")
            with open(test_path, "w", encoding="utf-8") as file:
                file.write(
                    "import unittest\n\n"
                    "class DemoTest(unittest.TestCase):\n"
                    "    def test_value(self):\n"
                    "        self.assertEqual(VALUE, 2)\n\n"
                    "VALUE = 1\n"
                )
            old_cwd = os.getcwd()
            os.chdir(root)
            try:
                registry = make_registry(store=SnapshotStore())
                failed = registry.run_result(
                    "bash", {"cmd": "python3 -B -m unittest discover ."}
                )
                repaired = registry.run_result(
                    "edit",
                    {"path": "test_demo.py", "old": "VALUE = 1", "new": "VALUE = 2"},
                )
                passed = registry.run_result(
                    "bash", {"cmd": "python3 -B -m unittest discover ."}
                )
            finally:
                os.chdir(old_cwd)

            self.assertEqual(failed.error_type, "command_failed")
            self.assertTrue(repaired.ok)
            self.assertTrue(passed.ok)

    def test_cross_file_batch_failure_restores_all_files(self):
        with tempfile.TemporaryDirectory() as root:
            paths = [os.path.join(root, name) for name in ("a.txt", "b.txt")]
            for path in paths:
                with open(path, "w", encoding="utf-8") as file:
                    file.write("before")
            old_cwd = os.getcwd()
            os.chdir(root)
            try:
                store = SnapshotStore()
                registry = make_registry(store=store)
                run_tool_batch(
                    registry,
                    [
                        {
                            "id": "a",
                            "name": "write",
                            "input": {"path": "a.txt", "content": "after"},
                        },
                        {
                            "id": "b",
                            "name": "write",
                            "input": {"path": "b.txt", "content": "after"},
                        },
                        {
                            "id": "c",
                            "name": "edit",
                            "input": {"path": "a.txt", "old": "missing", "new": "x"},
                        },
                    ],
                    hooks=None,
                    store=store,
                )
            finally:
                os.chdir(old_cwd)

            contents = []
            for path in paths:
                with open(path, encoding="utf-8") as file:
                    contents.append(file.read())
            self.assertEqual(contents, ["before", "before"])

    def test_conflicting_writes_are_serialized(self):
        with tempfile.TemporaryDirectory() as root:
            old_cwd = os.getcwd()
            os.chdir(root)
            try:
                store = SnapshotStore()
                registry = make_registry(store=store)
                run_tool_batch(
                    registry,
                    [
                        {
                            "id": "a",
                            "name": "write",
                            "input": {"path": "same.txt", "content": "first"},
                        },
                        {
                            "id": "b",
                            "name": "write",
                            "input": {"path": "same.txt", "content": "second"},
                        },
                    ],
                    hooks=None,
                    store=store,
                )
            finally:
                os.chdir(old_cwd)

            with open(os.path.join(root, "same.txt"), encoding="utf-8") as file:
                self.assertEqual(file.read(), "second")

    def test_mcp_schema_refreshes_before_next_model_request(self):
        mcp = DynamicMCP()
        registry = make_registry(mcp=mcp, store=SnapshotStore())
        tools_schema = registry.schema()
        observed = []

        class Provider:
            def complete(self, messages, system_prompt, schema, *, on_text=None):
                observed.append({tool["name"] for tool in schema})
                if len(observed) == 1:
                    mcp.schemas = [mcp._schema("new")]
                    return {
                        "content": [
                            {
                                "type": "tool_use",
                                "id": "call-1",
                                "name": "mcp__dynamic__old",
                                "input": {},
                            }
                        ],
                    }
                return {"content": [{"type": "text", "text": "done"}]}

        with mock.patch("agent_loop.print_tool_result"):
            completed = run_agent_turn(
                registry=registry,
                messages=[{"role": "user", "content": "refresh MCP"}],
                system_prompt="system",
                tools_schema=tools_schema,
                hook_runner=None,
                store=SnapshotStore(),
                model_provider=Provider(),
                render_markdown=lambda text: text,
            )

        self.assertTrue(completed)
        self.assertIn("mcp__dynamic__old", observed[0])
        self.assertIn("mcp__dynamic__new", observed[1])
        self.assertNotIn("mcp__dynamic__old", observed[1])
        self.assertIn("read", observed[1])


if __name__ == "__main__":
    unittest.main()
