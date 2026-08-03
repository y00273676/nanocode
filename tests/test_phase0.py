from __future__ import annotations

import json
import os
import threading
import time
import unittest
from unittest import mock

from agent_loop import run_tool_batch
from config.normalize import NormalizedHook, NormalizedMCPServer
from errors import FatalError
from hooks import HookRunner
from mcp_client import MCPClient
from registry import make_registry
from snapshots import SnapshotStore


class FakeMCP:
    def tool_schemas(self) -> list[dict]:
        return [
            {
                "name": "mcp__demo__lookup",
                "description": "Look up an item",
                "input_schema": {
                    "type": "object",
                    "properties": {"item_id": {"type": "string"}},
                    "required": ["item_id"],
                },
            }
        ]

    def call(self, qualified_name: str, arguments: dict) -> str:
        if arguments.get("fail"):
            raise FatalError("remote failure", error_type="mcp_tool_error")
        return "ok"


class FakeTransport:
    def request(self, method: str, params: dict) -> dict:
        return {
            "isError": True,
            "content": [{"type": "text", "text": "remote failure"}],
        }

    def notify(self, method: str, params: dict) -> None:
        pass

    def shutdown(self) -> None:
        pass


class TestHookTrust(unittest.TestCase):
    def test_untrusted_hook_is_not_executed(self):
        hook = NormalizedHook(event="pre_tool_use", command="echo unsafe")
        runner = HookRunner([hook], project_cwd="/tmp")

        with mock.patch.dict(os.environ, {}, clear=True):
            with mock.patch("hooks.subprocess.run") as run_mock:
                runner.run("pre_tool_use", {"tool": "read"}, match_value="read")

        run_mock.assert_not_called()

    def test_trusted_hook_is_executed(self):
        hook = NormalizedHook(event="pre_tool_use", command="echo ok")
        runner = HookRunner([hook], project_cwd="/tmp")
        completed = mock.Mock(returncode=0, stdout="", stderr="")

        with mock.patch.dict(os.environ, {"NANOCODE_TRUST_HOOKS": "1"}, clear=True):
            with mock.patch("hooks.subprocess.run", return_value=completed) as run_mock:
                runner.run("pre_tool_use", {"tool": "read"}, match_value="read")

        run_mock.assert_called_once()


class TestMCPPhaseZero(unittest.TestCase):
    def test_registry_preserves_mcp_input_schema(self):
        registry = make_registry(mcp=FakeMCP())
        schema = next(
            item for item in registry.schema() if item["name"] == "mcp__demo__lookup"
        )

        self.assertEqual(schema["input_schema"]["required"], ["item_id"])
        self.assertEqual(
            schema["input_schema"]["properties"]["item_id"]["type"],
            "string",
        )

    def test_mcp_is_error_raises_structured_failure(self):
        client = MCPClient(NormalizedMCPServer(name="demo"))
        client._transport = FakeTransport()

        with self.assertRaises(FatalError) as raised:
            client.call_tool("mcp__demo__lookup", {"item_id": "1"})

        self.assertEqual(raised.exception.error_type, "mcp_tool_error")
        self.assertIn("remote failure", str(raised.exception))

    def test_registry_serializes_mcp_failure(self):
        registry = make_registry(mcp=FakeMCP())

        result = json.loads(
            registry.run("mcp__demo__lookup", {"item_id": "1", "fail": True})
        )

        self.assertTrue(result["error"])
        self.assertEqual(result["type"], "mcp_tool_error")


class TestExecutionSafety(unittest.TestCase):
    def test_mutating_tools_execute_serially_in_model_order(self):
        registry = make_registry()
        store = SnapshotStore()
        calls: list[str] = []
        active = 0
        max_active = 0
        lock = threading.Lock()

        def run(name: str, args: dict, *, hooks=None) -> str:
            nonlocal active, max_active
            with lock:
                active += 1
                max_active = max(max_active, active)
            calls.append(name)
            time.sleep(0.01)
            with lock:
                active -= 1
            return "ok"

        blocks = [
            {"id": "a", "name": "write", "input": {"path": "a", "content": "a"}},
            {"id": "b", "name": "bash", "input": {"cmd": "true"}},
            {"id": "c", "name": "edit", "input": {"path": "a", "old": "a", "new": "b"}},
        ]
        with mock.patch.object(registry, "run", side_effect=run):
            with mock.patch("agent_loop.print_tool_result"):
                results = run_tool_batch(registry, blocks, hooks=None, store=store)

        self.assertEqual(calls, ["write", "bash", "edit"])
        self.assertEqual(max_active, 1)
        self.assertEqual([result["tool_use_id"] for result in results], ["a", "b", "c"])

    def test_bash_timeout_uses_wall_clock(self):
        registry = make_registry(store=SnapshotStore())
        started = time.monotonic()

        with mock.patch("tools_builtin.BASH_TIMEOUT_SECONDS", 0.05):
            result = registry.run(
                "bash",
                {"cmd": "python3 -c 'import time; time.sleep(2)'"},
            )

        self.assertLess(time.monotonic() - started, 1)
        self.assertIn("timed out after 0.05s", result)

    def test_bash_output_is_truncated(self):
        registry = make_registry(store=SnapshotStore())

        with mock.patch("tools_builtin.MAX_BASH_OUTPUT_CHARS", 10):
            result = registry.run("bash", {"cmd": "python3 -c \"print('x' * 20)\""})

        self.assertIn("xxxxxxxxxx", result)
        self.assertIn("output truncated after 10 characters", result)

    def test_bash_does_not_create_undo_snapshot(self):
        store = SnapshotStore()
        store.begin_batch()
        store.record_bash("touch example")
        store.commit_batch()

        self.assertEqual(store._stack, [])
        result = json.loads(store.undo().to_model_text())
        self.assertEqual(result["type"], "nothing_to_undo")


if __name__ == "__main__":
    unittest.main()
