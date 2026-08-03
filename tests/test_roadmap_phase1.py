from __future__ import annotations

import json
import os
import tempfile
import unittest

from agent_loop import run_tool_batch
from registry import make_registry
from result_types import ToolResult
from snapshots import SnapshotStore


class TestPhaseOneKernel(unittest.TestCase):
    def test_required_and_type_validation(self):
        registry = make_registry()

        missing = json.loads(registry.run("write", {"path": "demo.txt"}))
        wrong_type = json.loads(
            registry.run("read", {"path": "demo.txt", "offset": "zero"})
        )

        self.assertEqual(missing["type"], "parameter_error")
        self.assertEqual(wrong_type["type"], "parameter_error")

    def test_structured_result_is_available_before_serialization(self):
        registry = make_registry()

        result = registry.run_result("read", {"path": "missing.txt"})

        self.assertIsInstance(result, ToolResult)
        self.assertEqual(result.error_type, "not_found")

    def test_failed_file_batch_is_rolled_back(self):
        with tempfile.TemporaryDirectory() as root:
            path = os.path.join(root, "demo.txt")
            with open(path, "w", encoding="utf-8") as file:
                file.write("before\n")
            old_cwd = os.getcwd()
            os.chdir(root)
            try:
                store = SnapshotStore()
                registry = make_registry(store=store)
                results = run_tool_batch(
                    registry,
                    [
                        {
                            "id": "write",
                            "name": "write",
                            "input": {"path": "demo.txt", "content": "after\n"},
                        },
                        {
                            "id": "edit",
                            "name": "edit",
                            "input": {"path": "demo.txt", "old": "missing", "new": "x"},
                        },
                    ],
                    hooks=None,
                    store=store,
                )
            finally:
                os.chdir(old_cwd)

            with open(path, encoding="utf-8") as file:
                self.assertEqual(file.read(), "before\n")
            self.assertTrue(results[0]["is_error"])
            rolled_back = json.loads(results[0]["content"])
            self.assertEqual(rolled_back["type"], "rolled_back")
            self.assertTrue(rolled_back["metadata"]["rolled_back"])
            self.assertTrue(results[1]["is_error"])
            original_failure = json.loads(results[1]["content"])
            self.assertNotEqual(original_failure["type"], "rolled_back")

    def test_bash_failure_has_exit_metadata(self):
        registry = make_registry()

        result = registry.run_result("bash", {"cmd": "exit 7"})

        self.assertFalse(result.ok)
        self.assertEqual(result.error_type, "command_failed")
        self.assertEqual(result.metadata["exit_code"], 7)
        self.assertFalse(result.metadata["timed_out"])


if __name__ == "__main__":
    unittest.main()
