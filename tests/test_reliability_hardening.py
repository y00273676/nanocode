from __future__ import annotations

import copy
import io
import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import snapshots
from agent_loop import run_agent_turn
from mcp_client import MCPClient
from model_provider import MessagesAPIProvider
from planning import PlanState
from registry import make_registry
from sandbox import SandboxPolicy
from session import SessionStore
from snapshots import SnapshotStore


class TestStreamHardening(unittest.TestCase):
    def test_malformed_events_and_incomplete_tool_use_are_ignored(self):
        provider = MessagesAPIProvider(
            endpoint="https://example.test", api_key="secret", model="test"
        )
        body = b"".join(
            [
                b"data: []\n\n",
                b'data: {"type":"content_block_start","index":"bad"}\n\n',
                b'data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":1}}\n\n',
                b'data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"safe"}}\n\n',
                b'data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","name":"write"}}\n\n',
                b'data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":[]}}\n\n',
                b'data: {"choices":[{"delta":{"tool_calls":["bad",{"index":"bad","function":null}]}}]}\n\n',
            ]
        )
        received: list[str] = []

        result = provider._consume_stream(io.BytesIO(body), received.append)

        self.assertEqual(received, ["safe"])
        self.assertEqual(result["content"], [{"type": "text", "text": "safe"}])

    def test_agent_skips_malformed_tool_blocks_without_losing_valid_text(self):
        class Provider:
            model = "fixture"

            def complete(self, *_args, **_kwargs):
                return {
                    "content": [
                        {"type": "tool_use"},
                        {"type": "text", "text": 1},
                        {"type": "text", "text": "safe"},
                    ]
                }

        messages = [{"role": "user", "content": "continue"}]
        with mock.patch("agent_loop.print_tool_result"), mock.patch("builtins.print"):
            completed = run_agent_turn(
                registry=make_registry(store=SnapshotStore()),
                messages=messages,
                system_prompt="system",
                tools_schema=[],
                hook_runner=None,
                store=SnapshotStore(),
                model_provider=Provider(),
            )

        self.assertTrue(completed)
        self.assertEqual(messages[-1]["content"], [{"type": "text", "text": "safe"}])


class TestMCPHardening(unittest.TestCase):
    def _client_with_response(self, response: object) -> MCPClient:
        class Transport:
            def request(self, _method, _params):
                return response

            def shutdown(self):
                pass

        client = MCPClient(type("Server", (), {"name": "demo"})())
        client._transport = Transport()
        return client

    def test_malformed_call_results_become_structured_failures(self):
        for response in (None, [], {"content": "not a list"}):
            with self.subTest(response=response):
                result = self._client_with_response(response).call_tool_result(
                    "mcp__demo__lookup", {}
                )
                self.assertTrue(result.is_failure())
                self.assertEqual(result.error_type, "mcp_protocol_error")

    def test_oversized_text_is_bounded_in_model_and_message_content(self):
        result = self._client_with_response(
            {
                "content": [
                    {"type": "text", "text": "x" * 10000},
                    {
                        "type": "resource",
                        "resource": {
                            "uri": "file:///tmp/large.txt",
                            "text": "y" * 10000,
                        },
                    },
                ]
            }
        ).call_tool_result("mcp__demo__lookup", {})
        message = result.to_message_block("tool-use-1")

        self.assertTrue(result.ok)
        self.assertLessEqual(len(result.content), 4096)
        self.assertTrue(all(len(block["text"]) <= 4096 for block in message["content"]))
        self.assertIn("truncated", result.content)


class TestPersistenceHardening(unittest.TestCase):
    def test_checkpoint_write_failure_preserves_previous_session_and_cleans_temp(self):
        with tempfile.TemporaryDirectory() as root:
            path = os.path.join(root, "session.json")
            store = SessionStore(path)
            store.save([{"role": "user", "content": "old"}], PlanState())
            before = Path(path).read_text(encoding="utf-8")

            with mock.patch("session.safe_write", side_effect=OSError("disk full")):
                with self.assertRaisesRegex(OSError, "disk full"):
                    store.save([{"role": "user", "content": "new"}], PlanState())

            self.assertEqual(Path(path).read_text(encoding="utf-8"), before)
            self.assertFalse(
                any(name.startswith(".nanocode-session-") for name in os.listdir(root))
            )

    def test_failed_batch_rollback_keeps_snapshot_for_retry(self):
        with tempfile.TemporaryDirectory() as root:
            path = os.path.join(root, "demo.txt")
            Path(path).write_text("before\n", encoding="utf-8")
            store = SnapshotStore()
            store.begin_batch()
            store.record_file(path)
            Path(path).write_text("after\n", encoding="utf-8")

            with mock.patch.object(
                snapshots, "safe_write", side_effect=OSError("temporary failure")
            ):
                with self.assertRaisesRegex(OSError, "temporary failure"):
                    store.rollback_batch()

            self.assertEqual(store._pending_files, {path: "before\n"})
            store.rollback_batch()
            self.assertEqual(Path(path).read_text(encoding="utf-8"), "before\n")
            self.assertIsNone(store._pending_files)

    def test_batch_keeps_first_snapshot_during_concurrent_file_change(self):
        with tempfile.TemporaryDirectory() as root:
            path = os.path.join(root, "demo.txt")
            Path(path).write_text("before\n", encoding="utf-8")
            store = SnapshotStore()
            store.begin_batch()
            store.record_file(path)
            Path(path).write_text("external change\n", encoding="utf-8")
            store.record_file(path)
            Path(path).write_text("tool change\n", encoding="utf-8")

            store.rollback_batch()

            self.assertEqual(Path(path).read_text(encoding="utf-8"), "before\n")


class TestSandboxSymlinkHardening(unittest.TestCase):
    def test_workspace_sandbox_rejects_symlink_to_outside_for_read_and_write(self):
        with (
            tempfile.TemporaryDirectory() as root,
            tempfile.TemporaryDirectory() as outside,
        ):
            target = os.path.join(outside, "secret.txt")
            Path(target).write_text("secret\n", encoding="utf-8")
            link = os.path.join(root, "escape")
            try:
                os.symlink(target, link)
            except (NotImplementedError, OSError) as err:
                self.skipTest(f"symlinks unavailable: {err}")
            registry = make_registry(
                store=SnapshotStore(),
                sandbox=SandboxPolicy(mode="workspace", workspace_root=root),
            )

            read = json.loads(registry.run("read", {"path": link}))
            write = json.loads(registry.run("write", {"path": link, "content": "bad"}))

            self.assertEqual(read["type"], "sandbox_denied")
            self.assertEqual(write["type"], "sandbox_denied")
            self.assertEqual(Path(target).read_text(encoding="utf-8"), "secret\n")


class TestCompressionToolState(unittest.TestCase):
    def test_compression_replacement_keeps_tool_results_for_next_model_call(self):
        with tempfile.TemporaryDirectory() as root:
            path = os.path.join(root, "demo.txt")
            Path(path).write_text("content\n", encoding="utf-8")
            store = SnapshotStore()
            registry = make_registry(store=store)
            messages = [{"role": "user", "content": "read the file"}]
            checkpoint_states: list[list[dict]] = []

            class Provider:
                model = "fixture"

                def __init__(self):
                    self.calls: list[list[dict]] = []

                def complete(self, current, *_args, **_kwargs):
                    self.calls.append(copy.deepcopy(current))
                    if len(self.calls) == 1:
                        return {
                            "content": [
                                {
                                    "type": "tool_use",
                                    "id": "read-1",
                                    "name": "read",
                                    "input": {"path": path},
                                }
                            ]
                        }
                    return {"content": [{"type": "text", "text": "done"}]}

            provider = Provider()
            with (
                mock.patch(
                    "agent_loop.maybe_compress",
                    side_effect=lambda current, **_kwargs: list(current),
                ),
                mock.patch("agent_loop.print_tool_result"),
                mock.patch("builtins.print"),
            ):
                completed = run_agent_turn(
                    registry=registry,
                    messages=messages,
                    system_prompt="system",
                    tools_schema=[],
                    hook_runner=None,
                    store=store,
                    model_provider=provider,
                    checkpoint=lambda: checkpoint_states.append(
                        copy.deepcopy(messages)
                    ),
                )

            self.assertTrue(completed)
            self.assertEqual(len(provider.calls), 2)
            self.assertEqual(
                provider.calls[1][-1]["content"][0]["tool_use_id"], "read-1"
            )
            self.assertEqual(
                checkpoint_states[0][-1]["content"][0]["tool_use_id"], "read-1"
            )


if __name__ == "__main__":
    unittest.main()
