from __future__ import annotations

import json
import os
import tempfile
import unittest

from approval import ApprovalPolicy, Decision
from registry import make_registry
from result_types import ToolResult
from snapshots import SnapshotStore
from trace_logger import TraceLogger, payload_summary
from trace_replay import TraceReplay, format_failure_timeline, format_trace_replay


class TraceAuditTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tempdir = tempfile.TemporaryDirectory()
        self.path = os.path.join(self.tempdir.name, "trace.jsonl")

    def tearDown(self) -> None:
        self.tempdir.cleanup()

    def _events(self) -> list[dict]:
        with open(self.path, encoding="utf-8") as file:
            return [json.loads(line) for line in file if line.strip()]

    def test_tool_audit_uses_correlations_summaries_and_duration(self):
        trace = TraceLogger(self.path, session_id="session_test")
        task_id = trace.task_start("change password=very-secret")
        turn_id = trace.turn_start(task_id)
        trace.tool_start(
            task_id=task_id,
            turn_id=turn_id,
            batch_id="batch_test",
            tool="write",
            tool_use_id="tool_test",
            input_value={"path": "secret.txt", "content": "sk-sensitive-value"},
        )
        trace.tool_end(
            task_id=task_id,
            turn_id=turn_id,
            batch_id="batch_test",
            tool="write",
            tool_use_id="tool_test",
            result=ToolResult.success("Bearer a-very-long-secret-token"),
        )

        events = self._events()
        start = next(event for event in events if event["event"] == "tool_start")
        end = next(event for event in events if event["event"] == "tool_end")
        self.assertEqual(start["session_id"], "session_test")
        self.assertEqual(start["task_id"], task_id)
        self.assertEqual(start["turn_id"], turn_id)
        self.assertEqual(start["tool_use_id"], "tool_test")
        self.assertEqual(start["input_summary"]["keys"], ["content", "path"])
        self.assertNotIn("sk-sensitive-value", json.dumps(events))
        self.assertIn("output_summary", end)
        self.assertIsInstance(end["duration_ms"], int)

    def test_redaction_covers_url_environment_and_private_key(self):
        trace = TraceLogger(self.path)
        trace.record(
            "diagnostic",
            message=(
                "https://example.test/?access_token=abc123 "
                "NANOCODE_API_KEY=visible "
                "-----BEGIN PRIVATE KEY-----\nprivate\n-----END PRIVATE KEY-----"
            ),
        )

        serialized = json.dumps(self._events())
        self.assertNotIn("abc123", serialized)
        self.assertNotIn("visible", serialized)
        self.assertNotIn("private\\n", serialized)
        self.assertIn("[REDACTED]", serialized)

    def test_rotation_retains_numbered_history(self):
        trace = TraceLogger(self.path, max_bytes=1, retention=1)
        trace.record("one", marker="first")
        trace.record("two", marker="second")
        trace.record("three", marker="third")

        self.assertTrue(os.path.isfile(self.path))
        self.assertTrue(os.path.isfile(f"{self.path}.1"))
        self.assertFalse(os.path.exists(f"{self.path}.2"))

    def test_replay_groups_events_and_exposes_rollback_cause(self):
        trace = TraceLogger(self.path, session_id="session_replay")
        task_id = trace.task_start("safe task")
        turn_id = trace.turn_start(task_id)
        trace.tool_start(
            task_id=task_id,
            turn_id=turn_id,
            batch_id="batch_replay",
            tool="bash",
            tool_use_id="tool_failed",
            input_value={"cmd": "false"},
        )
        trace.retry(
            task_id=task_id,
            turn_id=turn_id,
            batch_id="batch_replay",
            tool="bash",
            tool_use_id="tool_failed",
            attempt=1,
            delay_sec=0,
            error="temporary token=secret",
        )
        trace.tool_end(
            task_id=task_id,
            turn_id=turn_id,
            batch_id="batch_replay",
            tool="bash",
            tool_use_id="tool_failed",
            result=ToolResult.fatal("command_failed", "secret output"),
        )
        trace.rollback(
            "completed",
            task_id=task_id,
            turn_id=turn_id,
            batch_id="batch_replay",
            caused_by_tool_ids=["tool_failed"],
        )

        replay = TraceReplay.load(self.path)
        self.assertIn("session_replay", replay.replay())
        timeline = replay.failure_timeline()
        self.assertEqual(
            [item.event for item in timeline],
            ["retry", "tool_end", "rollback_completed"],
        )
        self.assertEqual(timeline[-1].causes, ("tool_failed",))
        self.assertIn("task", format_trace_replay(replay))
        self.assertIn("caused_by=tool_failed", format_failure_timeline(replay))

    def test_payload_summary_never_contains_string_value(self):
        summary = payload_summary({"value": "do-not-log-me"})

        self.assertNotIn("do-not-log-me", json.dumps(summary))
        self.assertEqual(summary["type"], "dict")

    def test_approval_policy_automatically_records_approved_and_denied_tools(self):
        trace = TraceLogger(self.path, session_id="session_approval")
        responses = iter((Decision.ONCE, Decision.DENY))
        policy = ApprovalPolicy(
            responder=lambda _request: next(responses),
            interactive=True,
            audit=trace.record_approval_event,
        )
        registry = make_registry(store=SnapshotStore(), approval_policy=policy)
        context = {
            "task_id": "task_approval",
            "turn_id": "turn_approval",
        }

        approved = registry.run_result(
            "write",
            {"path": os.path.join(self.tempdir.name, "approved.txt"), "content": "ok"},
            approval_context={**context, "tool_use_id": "tool_approved"},
        )
        denied = registry.run_result(
            "write",
            {"path": os.path.join(self.tempdir.name, "denied.txt"), "content": "no"},
            approval_context={**context, "tool_use_id": "tool_denied"},
        )

        self.assertTrue(approved.ok)
        self.assertEqual(denied.error_type, "approval_denied")
        approval_events = [
            event for event in self._events() if event["event"].startswith("approval_")
        ]
        self.assertEqual(
            [event["event"] for event in approval_events],
            [
                "approval_requested",
                "approval_decision",
                "approval_requested",
                "approval_decision",
            ],
        )
        self.assertEqual(
            [
                event["approved"]
                for event in approval_events
                if event["event"] == "approval_decision"
            ],
            [True, False],
        )
        for event in approval_events:
            self.assertEqual(event["session_id"], "session_approval")
            self.assertEqual(event["task_id"], "task_approval")
            self.assertEqual(event["turn_id"], "turn_approval")
        self.assertEqual(
            {event["tool_use_id"] for event in approval_events},
            {"tool_approved", "tool_denied"},
        )


if __name__ == "__main__":
    unittest.main()
