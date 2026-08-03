import os
import tempfile
import unittest
from unittest import mock

import snapshots
from snapshots import SnapshotStore


class TestSnapshotUndoRecovery(unittest.TestCase):
    def test_failed_restore_keeps_undo_entry_for_retry(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "demo.txt")
            with open(path, "w", encoding="utf-8") as file:
                file.write("before\n")

            store = SnapshotStore()
            store.begin_batch()
            store.record_file(path)
            with open(path, "w", encoding="utf-8") as file:
                file.write("after\n")
            store.commit_batch()

            with mock.patch.object(
                snapshots,
                "safe_write",
                side_effect=OSError("temporary write failure"),
            ):
                failed = store.undo()

            self.assertFalse(failed.ok)
            self.assertEqual(failed.error_type, "undo_failed")
            self.assertIn("temporary write failure", failed.content)
            self.assertTrue(failed.retryable)
            self.assertEqual(len(store._stack), 1)
            self.assertEqual(store.baseline(path), "before\n")
            with open(path, encoding="utf-8") as file:
                self.assertEqual(file.read(), "after\n")

            retried = store.undo()

            self.assertTrue(retried.ok)
            self.assertEqual(len(store._stack), 0)
            self.assertEqual(store.baseline(path), "before\n")
            with open(path, encoding="utf-8") as file:
                self.assertEqual(file.read(), "before\n")


if __name__ == "__main__":
    unittest.main()
