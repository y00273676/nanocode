from __future__ import annotations

import os
import tempfile
import unittest
from unittest import mock

from agent_loop import run_tool_batch
from approval import ApprovalDecision, ApprovalPolicy, Decision
from registry import make_registry
from snapshots import SnapshotStore


class TestApprovalPolicy(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.mkdtemp()
        self.old_cwd = os.getcwd()
        os.chdir(self.tmp)
        self.store = SnapshotStore()

    def tearDown(self) -> None:
        os.chdir(self.old_cwd)

    def test_read_only_tool_skips_approval(self):
        responder = mock.Mock(return_value=Decision.DENY)
        registry = make_registry(
            store=self.store,
            approval_policy=ApprovalPolicy(responder=responder, interactive=True),
        )
        with open("note.txt", "w", encoding="utf-8") as stream:
            stream.write("hello\n")

        result = registry.run_result("read", {"path": "note.txt"})

        self.assertTrue(result.ok)
        responder.assert_not_called()

    def test_denial_stops_write_before_handler(self):
        policy = ApprovalPolicy(
            responder=lambda _request: ApprovalDecision(Decision.DENY, "no writes"),
            interactive=True,
            fail_closed=True,
        )
        registry = make_registry(store=self.store, approval_policy=policy)

        result = registry.run_result("write", {"path": "note.txt", "content": "hello"})

        self.assertFalse(result.ok)
        self.assertEqual(result.error_type, "approval_denied")
        self.assertFalse(os.path.exists("note.txt"))

    def test_once_approval_is_not_remembered(self):
        responder = mock.Mock(return_value=Decision.ONCE)
        registry = make_registry(
            store=self.store,
            approval_policy=ApprovalPolicy(responder=responder, interactive=True),
        )

        self.assertTrue(
            registry.run_result("write", {"path": "one.txt", "content": "one"}).ok
        )
        self.assertTrue(
            registry.run_result("write", {"path": "two.txt", "content": "two"}).ok
        )
        self.assertEqual(responder.call_count, 2)

    def test_session_approval_is_scoped_to_tool_and_effect_kind(self):
        responder = mock.Mock(return_value=Decision.SESSION)
        registry = make_registry(
            store=self.store,
            approval_policy=ApprovalPolicy(responder=responder, interactive=True),
        )

        self.assertTrue(
            registry.run_result("write", {"path": "one.txt", "content": "one"}).ok
        )
        self.assertTrue(
            registry.run_result("write", {"path": "two.txt", "content": "two"}).ok
        )
        self.assertEqual(responder.call_count, 1)

    def test_unattended_policy_is_configurable_fail_closed(self):
        denied = make_registry(
            store=self.store,
            approval_policy=ApprovalPolicy(interactive=False, fail_closed=True),
        )
        allowed = make_registry(
            store=self.store,
            approval_policy=ApprovalPolicy(interactive=False, fail_closed=False),
        )

        denied_result = denied.run_result(
            "write", {"path": "denied.txt", "content": "no"}
        )
        allowed_result = allowed.run_result(
            "write", {"path": "allowed.txt", "content": "yes"}
        )

        self.assertEqual(denied_result.error_type, "approval_denied")
        self.assertTrue(allowed_result.ok)
        self.assertTrue(os.path.exists("allowed.txt"))

    def test_programmatic_responder_can_approve_non_interactive_execution(self):
        registry = make_registry(
            store=self.store,
            approval_policy=ApprovalPolicy(
                responder=lambda _request: Decision.ONCE,
                interactive=False,
                fail_closed=True,
            ),
        )

        result = registry.run_result(
            "write", {"path": "approved.txt", "content": "yes"}
        )

        self.assertTrue(result.ok)

    def test_external_side_effects_also_require_approval(self):
        registry = make_registry(
            store=self.store,
            approval_policy=ApprovalPolicy(interactive=False, fail_closed=True),
        )

        result = registry.run_result("bash", {"cmd": "true"})

        self.assertEqual(result.error_type, "approval_denied")

    def test_invalid_arguments_do_not_trigger_approval(self):
        responder = mock.Mock(return_value=Decision.ONCE)
        registry = make_registry(
            store=self.store,
            approval_policy=ApprovalPolicy(responder=responder, interactive=True),
        )

        result = registry.run_result("write", {"path": "note.txt"})

        self.assertEqual(result.error_type, "parameter_error")
        responder.assert_not_called()

    def test_agent_batch_returns_denial_without_executing_effect(self):
        registry = make_registry(
            store=self.store,
            approval_policy=ApprovalPolicy(interactive=False, fail_closed=True),
        )
        blocks = [
            {
                "id": "write-1",
                "name": "write",
                "input": {"path": "note.txt", "content": "hello"},
            }
        ]

        with mock.patch("agent_loop.print_tool_result"):
            results = run_tool_batch(registry, blocks, hooks=None, store=self.store)

        self.assertTrue(results[0]["is_error"])
        self.assertFalse(os.path.exists("note.txt"))


if __name__ == "__main__":
    unittest.main()
