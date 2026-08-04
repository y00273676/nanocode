from __future__ import annotations

import io
import json
import os
import tempfile
import unittest
from contextlib import redirect_stdout
from types import SimpleNamespace
from unittest import mock

import nanocode
from session import SessionConflictError


class ScriptedProvider:
    def __init__(self, responses: list[dict]) -> None:
        self.responses = responses
        self.calls = 0
        self.model = "test-model"

    def complete(self, *_args, **_kwargs) -> dict:
        response = self.responses[self.calls]
        self.calls += 1
        return response


class TestCLIContract(unittest.TestCase):
    def test_prompt_json_emits_one_machine_readable_result(self):
        def fake_run(_prompt: str, *, cwd: str):
            print("ordinary terminal output must not escape")
            return (
                {
                    "ok": True,
                    "result": "done",
                    "task_id": "task_test",
                    "metrics": {},
                    "mcp_errors": [],
                    "termination": None,
                    "error": None,
                },
                nanocode.EXIT_OK,
            )

        output = io.StringIO()
        with mock.patch.object(nanocode, "run_non_interactive", side_effect=fake_run):
            with redirect_stdout(output):
                exit_code = nanocode.main(["--prompt", "hello", "--json"])

        self.assertEqual(exit_code, nanocode.EXIT_OK)
        payload = json.loads(output.getvalue())
        self.assertEqual(payload["result"], "done")
        self.assertEqual(payload["exit_code"], nanocode.EXIT_OK)
        self.assertNotIn("ordinary terminal output", output.getvalue())

    def test_diagnose_redacts_api_key_values_and_reports_configuration_error(self):
        with tempfile.TemporaryDirectory():
            output = io.StringIO()
            with mock.patch.dict(
                os.environ,
                {
                    "NANOCODE_PROVIDERS": "unknown",
                    "ANTHROPIC_API_KEY": "do-not-print-this-key",
                },
                clear=True,
            ):
                with redirect_stdout(output):
                    exit_code = nanocode.main(["--diagnose"])

        payload = json.loads(output.getvalue())
        self.assertEqual(exit_code, nanocode.EXIT_CONFIGURATION_ERROR)
        self.assertTrue(payload["api_keys"]["anthropic"]["present"])
        self.assertIn("unknown_provider", str(payload["configuration"]["errors"]))
        self.assertNotIn("do-not-print-this-key", output.getvalue())

    def test_non_interactive_execution_denies_write_by_default(self):
        config = SimpleNamespace(skills=[], hooks=[], mcp_servers=[], providers=[])
        provider = ScriptedProvider(
            [
                {
                    "content": [
                        {
                            "type": "tool_use",
                            "id": "write-1",
                            "name": "write",
                            "input": {"path": "blocked.txt", "content": "no"},
                        }
                    ],
                    "usage": {"input_tokens": 1, "output_tokens": 1},
                },
                {
                    "content": [{"type": "text", "text": "write was denied"}],
                    "usage": {"input_tokens": 1, "output_tokens": 1},
                },
            ]
        )
        with tempfile.TemporaryDirectory() as cwd:
            with (
                mock.patch.dict(os.environ, {}, clear=True),
                mock.patch.object(nanocode, "load_all", return_value=config),
                mock.patch.object(
                    nanocode, "make_default_provider", return_value=provider
                ),
                mock.patch("agent_loop.print_tool_result"),
            ):
                with redirect_stdout(io.StringIO()):
                    result, exit_code = nanocode.run_non_interactive(
                        "write a file", cwd=cwd
                    )

            self.assertFalse(os.path.exists(os.path.join(cwd, "blocked.txt")))

        self.assertEqual(exit_code, nanocode.EXIT_OK)
        self.assertTrue(result["ok"])
        self.assertEqual(result["result"], "write was denied")
        self.assertEqual(result["metrics"]["tool_failures"], 1)

    def test_usage_error_has_stable_exit_code(self):
        with self.assertRaises(SystemExit) as raised:
            nanocode.main(["--json"])

        self.assertEqual(raised.exception.code, nanocode.EXIT_USAGE_ERROR)

    def test_session_save_failure_does_not_skip_cleanup(self):
        events: list[str] = []

        class Store:
            @classmethod
            def from_env(cls, _cwd):
                return cls()

            def load(self):
                return None

            def save(self, *_args, **_kwargs):
                raise SessionConflictError("conflict")

        class Trace:
            session_id = "session-test"

            def record(self, event, **_kwargs):
                events.append(event)

            def close(self):
                events.append("trace_close")

        class Hooks:
            def session_start(self):
                events.append("hook_start")

            def session_end(self):
                events.append("hook_end")

        class MCP:
            def __init__(self, *_args, **_kwargs):
                pass

            def start_all(self):
                return []

            def shutdown(self):
                events.append("mcp_shutdown")

        config = SimpleNamespace(
            skills=[], hooks=[object()], mcp_servers=[object()], providers=[]
        )
        registry = mock.Mock()
        registry.schema.return_value = []
        with (
            mock.patch.object(nanocode.SessionStore, "from_env", Store.from_env),
            mock.patch.object(nanocode.TraceLogger, "from_env", return_value=Trace()),
            mock.patch.object(
                nanocode.SandboxPolicy,
                "from_env",
                return_value=SimpleNamespace(mode="workspace"),
            ),
            mock.patch.object(nanocode, "make_default_provider", return_value=object()),
            mock.patch.object(nanocode, "load_all", return_value=config),
            mock.patch.object(nanocode, "HookRunner", return_value=Hooks()),
            mock.patch.object(nanocode, "MCPManager", MCP),
            mock.patch.object(nanocode, "make_registry", return_value=registry),
            mock.patch.object(nanocode, "build_system_prompt", return_value="system"),
            mock.patch.object(nanocode, "print_status"),
            mock.patch.object(nanocode, "separator", return_value=""),
            mock.patch("builtins.input", side_effect=EOFError),
            redirect_stdout(io.StringIO()),
        ):
            exit_code = nanocode.main([])

        self.assertEqual(exit_code, nanocode.EXIT_OK)
        self.assertIn("trace_close", events)
        self.assertIn("hook_end", events)
        self.assertIn("mcp_shutdown", events)


if __name__ == "__main__":
    unittest.main()
