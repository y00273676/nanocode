from __future__ import annotations

import json
import os
import tempfile
import unittest

from registry import make_registry
from sandbox import SandboxPolicy
from snapshots import SnapshotStore


class TestSandboxPolicy(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = os.path.realpath(self.tmp.name)
        self.registry = make_registry(
            store=SnapshotStore(),
            sandbox=SandboxPolicy(mode="workspace", workspace_root=self.root),
        )

    def tearDown(self):
        self.tmp.cleanup()

    def test_file_tool_rejects_path_outside_workspace(self):
        outside = tempfile.NamedTemporaryFile(delete=False)
        try:
            outside.write(b"secret")
            outside.close()
            result = json.loads(self.registry.run("read", {"path": outside.name}))
        finally:
            os.unlink(outside.name)

        self.assertTrue(result["error"])
        self.assertEqual(result["type"], "sandbox_denied")

    def test_file_tool_can_use_workspace_path(self):
        path = os.path.join(self.root, "demo.txt")
        result = self.registry.run("write", {"path": path, "content": "ok\n"})

        self.assertEqual(result, "ok")
        with open(path, encoding="utf-8") as file:
            self.assertEqual(file.read(), "ok\n")

    def test_glob_rejects_parent_escape(self):
        result = json.loads(self.registry.run("glob", {"path": ".", "pat": "../*"}))

        self.assertTrue(result["error"])
        self.assertEqual(result["type"], "sandbox_denied")

    def test_bash_runs_from_workspace(self):
        result = self.registry.run("bash", {"cmd": "pwd"})

        self.assertIn(self.root, result)

    def test_strict_mode_rejects_privilege_escalation(self):
        registry = make_registry(
            store=SnapshotStore(),
            sandbox=SandboxPolicy(
                mode="strict",
                workspace_root=self.root,
                network_mode="deny",
            ),
        )

        result = json.loads(registry.run("bash", {"cmd": "sudo echo unsafe"}))

        self.assertTrue(result["error"])
        self.assertEqual(result["type"], "sandbox_denied")

    def test_strict_mode_rejects_remote_mcp(self):
        from config.normalize import NormalizedMCPServer
        from mcp_manager import MCPManager

        manager = MCPManager(
            [NormalizedMCPServer(name="remote", url="https://example.test/mcp")],
            sandbox=SandboxPolicy(
                mode="strict",
                workspace_root=self.root,
                network_mode="deny",
            ),
        )

        errors = manager.start_all()

        self.assertEqual(len(errors), 1)
        self.assertIn("sandbox denied network endpoint", errors[0])


if __name__ == "__main__":
    unittest.main()
