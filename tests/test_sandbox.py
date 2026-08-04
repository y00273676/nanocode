from __future__ import annotations

import json
import os
import tempfile
import unittest
from unittest import mock

from os_isolation import BubblewrapBackend, IsolationSelection, select_os_isolation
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

    def test_default_environment_uses_workspace_sandbox(self):
        with mock.patch.dict(os.environ, {}, clear=True):
            policy = SandboxPolicy.from_env(self.root)

        self.assertEqual(policy.mode, "workspace")
        self.assertEqual(policy.os_isolation, "auto")

    def test_environment_configures_os_isolation(self):
        with mock.patch.dict(
            os.environ,
            {
                "NANOCODE_OS_SANDBOX": "docker",
                "NANOCODE_OS_SANDBOX_DOCKER_IMAGE": "nanocode-test:latest",
            },
            clear=True,
        ):
            policy = SandboxPolicy.from_env(self.root)

        self.assertEqual(policy.os_isolation, "docker")
        self.assertEqual(policy.os_sandbox_docker_image, "nanocode-test:latest")

    def test_auto_selects_mocked_bubblewrap_binary(self):
        with (
            mock.patch("os_isolation.sys.platform", "linux"),
            mock.patch(
                "os_isolation.shutil.which",
                side_effect=lambda name: "/mock/bwrap" if name == "bwrap" else None,
            ),
        ):
            selection = select_os_isolation("auto")

        self.assertIsInstance(selection.backend, BubblewrapBackend)
        self.assertEqual(selection.detail, "active: bubblewrap")

    def test_child_environment_does_not_inherit_secrets(self):
        policy = SandboxPolicy(mode="workspace", workspace_root=self.root)
        kwargs = policy.child_process_kwargs(
            env={"PATH": "/bin", "ANTHROPIC_API_KEY": "secret", "EXPLICIT": "ok"},
            extra_env_keys=("EXPLICIT",),
        )

        self.assertEqual(kwargs["env"]["PATH"], "/bin")
        self.assertEqual(kwargs["env"]["EXPLICIT"], "ok")
        self.assertNotIn("ANTHROPIC_API_KEY", kwargs["env"])

    def test_explicit_os_backend_fails_closed_when_unavailable(self):
        registry = make_registry(
            store=SnapshotStore(),
            sandbox=SandboxPolicy(
                mode="workspace",
                workspace_root=self.root,
                os_isolation="bubblewrap",
            ),
        )
        with mock.patch("sandbox.select_os_isolation") as select:
            select.return_value = IsolationSelection(
                "bubblewrap", None, "unavailable: bwrap not found"
            )
            result = json.loads(registry.run("bash", {"cmd": "true"}))

        self.assertTrue(result["error"])
        self.assertEqual(result["type"], "os_sandbox_unavailable")

    def test_auto_os_backend_reports_unavailable_without_downgrading_error(self):
        policy = SandboxPolicy(
            mode="workspace", workspace_root=self.root, os_isolation="auto"
        )
        with mock.patch("sandbox.select_os_isolation") as select:
            select.return_value = IsolationSelection(
                "auto", None, "unavailable: bwrap not found"
            )
            self.assertIsNone(policy.wrap_os_command(["/bin/sh", "-lc", "true"]))
            self.assertIn("unavailable: bwrap not found", policy.os_isolation_status)

    def test_bubblewrap_wrapper_keeps_workspace_and_denies_network(self):
        backend = BubblewrapBackend("/mock/bwrap")
        command = backend.wrap(
            ["/bin/sh", "-lc", "pwd"],
            workspace_root=self.root,
            allowed_paths=(self.root,),
            cwd=self.root,
            env={},
            network_mode="deny",
            max_processes=None,
        )

        self.assertEqual(command[0], "/mock/bwrap")
        self.assertIn("--unshare-net", command)
        self.assertIn("--bind", command)
        self.assertIn(self.root, command)
        self.assertEqual(command[-4:], ["--", "/bin/sh", "-lc", "pwd"])

    def test_bash_uses_selected_os_wrapper(self):
        class CompletedProcess:
            pid = 1
            returncode = 0

            def poll(self):
                return self.returncode

            def wait(self, timeout=None):
                return self.returncode

        backend = BubblewrapBackend("/mock/bwrap")
        registry = make_registry(
            store=SnapshotStore(),
            sandbox=SandboxPolicy(
                mode="workspace",
                workspace_root=self.root,
                os_isolation="auto",
            ),
        )
        with (
            mock.patch(
                "sandbox.select_os_isolation",
                return_value=IsolationSelection("auto", backend, "active: bubblewrap"),
            ),
            mock.patch(
                "tools_builtin.subprocess.Popen", return_value=CompletedProcess()
            ) as popen,
        ):
            result = registry.run_result("bash", {"cmd": "true"})

        self.assertTrue(result.ok)
        self.assertEqual(popen.call_args.args[0][0], "/mock/bwrap")
        self.assertFalse(popen.call_args.kwargs["shell"])


if __name__ == "__main__":
    unittest.main()
