import json
import os
import tempfile
import unittest

from patch_utils import apply_unified_patch, unified_diff
from registry import make_registry
from snapshots import SnapshotStore


class TestPatchUtils(unittest.TestCase):
    def test_apply_unified_patch(self):
        original = "hello\nworld\n"
        patch = """@@ -1,2 +1,2 @@
 hello
-world
+earth
"""
        self.assertEqual(apply_unified_patch(original, patch), "hello\nearth\n")

    def test_unified_diff_shows_changes(self):
        diff = unified_diff("a\n", "b\n", "f.txt")
        self.assertIn("-a", diff)
        self.assertIn("+b", diff)


class TestSnapshots(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.path = os.path.join(self.tmp, "demo.txt")
        with open(self.path, "w", encoding="utf-8") as f:
            f.write("before\n")
        self.store = SnapshotStore()
        self.registry = make_registry(store=self.store)
        self.old_cwd = os.getcwd()
        os.chdir(self.tmp)

    def tearDown(self):
        os.chdir(self.old_cwd)

    def test_undo_restores_file(self):
        self.store.begin_batch()
        self.store.record_file(self.path)
        with open(self.path, "w", encoding="utf-8") as f:
            f.write("after\n")
        self.store.commit_batch()

        with open(self.path, encoding="utf-8") as file:
            self.assertEqual(file.read(), "after\n")
        result = self.registry.run("undo", {})
        self.assertTrue(result.startswith("ok"))
        with open(self.path, encoding="utf-8") as file:
            self.assertEqual(file.read(), "before\n")

    def test_diff_since_baseline(self):
        self.store.begin_batch()
        self.store.record_file(self.path)
        with open(self.path, "w", encoding="utf-8") as f:
            f.write("after\n")
        self.store.commit_batch()

        diff = self.registry.run("diff", {"path": self.path})
        self.assertIn("-before", diff)
        self.assertIn("+after", diff)

    def test_patch_tool(self):
        patch = """@@ -1,1 +1,1 @@
-before
+patched
"""
        self.registry.run("patch", {"path": self.path, "hunks": patch})
        with open(self.path, encoding="utf-8") as file:
            self.assertEqual(file.read(), "patched\n")


if __name__ == "__main__":
    unittest.main()
