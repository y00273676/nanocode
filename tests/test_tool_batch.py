import json
import os
import tempfile
import unittest
from unittest import mock

from agent_loop import run_tool_batch
from registry import make_registry
from snapshots import SnapshotStore


class TestToolBatch(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.path = os.path.join(self.tmp, "sample.txt")
        with open(self.path, "w", encoding="utf-8") as f:
            f.write("line\n")
        self.store = SnapshotStore()
        self.registry = make_registry(store=self.store)
        self.old_cwd = os.getcwd()
        os.chdir(self.tmp)

    def tearDown(self):
        os.chdir(self.old_cwd)

    def test_parallel_batch_preserves_order(self):
        blocks = [
            {
                "type": "tool_use",
                "id": "a",
                "name": "read",
                "input": {"path": "sample.txt"},
            },
            {"type": "tool_use", "id": "b", "name": "glob", "input": {"pat": "*.txt"}},
        ]

        with mock.patch("agent_loop.print_tool_result"):
            results = run_tool_batch(
                self.registry,
                blocks,
                hooks=None,
                store=self.store,
            )

        self.assertEqual(len(results), 2)
        self.assertEqual(results[0]["tool_use_id"], "a")
        self.assertEqual(results[1]["tool_use_id"], "b")
        self.assertIn("line", results[0]["content"])
        self.assertIn("sample.txt", results[1]["content"])

    def test_batch_discards_on_exception(self):
        blocks = [
            {
                "type": "tool_use",
                "id": "a",
                "name": "read",
                "input": {"path": "sample.txt"},
            },
        ]
        self.store.begin_batch()
        self.store.record_file(self.path)

        with mock.patch.object(self.registry, "run", side_effect=RuntimeError("boom")):
            with self.assertRaises(RuntimeError):
                run_tool_batch(self.registry, blocks, hooks=None, store=self.store)

        self.assertIsNone(self.store._pending_files)


if __name__ == "__main__":
    unittest.main()
