from __future__ import annotations

import unittest
from unittest import mock

from agent_loop import run_tool_batch
from metrics import Metrics
from result_types import ToolResult
from tool_spec import SideEffectMetadata, Tool


class FakeRegistry:
    def __init__(
        self,
        results: dict[str, ToolResult],
        tools: dict[str, Tool] | None = None,
    ) -> None:
        self.results = results
        self.tools = tools or {}

    def get(self, name: str):
        return self.tools.get(name)

    def run_result(self, name: str, args: dict, *, hooks=None) -> ToolResult:
        return self.results[name]


class RollbackStore:
    def __init__(self, *, rollback_error: Exception | None = None) -> None:
        self.rollback_error = rollback_error
        self.rollback_calls = 0
        self.discard_calls = 0

    def begin_batch(self) -> None:
        pass

    def commit_batch(self) -> None:
        pass

    def discard_batch(self) -> None:
        self.discard_calls += 1

    def rollback_batch(self) -> None:
        self.rollback_calls += 1
        if self.rollback_error:
            raise self.rollback_error


class DiscardOnlyStore:
    def __init__(self) -> None:
        self.discard_calls = 0

    def begin_batch(self) -> None:
        pass

    def commit_batch(self) -> None:
        pass

    def discard_batch(self) -> None:
        self.discard_calls += 1


def failure_block(tool_id: str = "failed") -> dict:
    return {"id": tool_id, "name": "failed", "input": {}}


class TestMetricsRecovery(unittest.TestCase):
    def test_record_tools_counts_failed_batch_once_and_keeps_tool_failures(self):
        metrics = Metrics()

        metrics.record_tools(
            [
                ToolResult.fatal("first", "first failure"),
                ToolResult.fatal("second", "second failure"),
            ]
        )
        metrics.record_tools([ToolResult.success("ok")])

        self.assertEqual(metrics.tool_failures, 2)
        self.assertEqual(metrics.failed_batches, 1)
        self.assertEqual(metrics.recovered_batches, 0)
        self.assertEqual(metrics.recovery_rate, 0.0)

    def test_success_batch_does_not_create_failure_denominator(self):
        metrics = Metrics()

        metrics.record_tools([ToolResult.success("ok")])

        self.assertEqual(metrics.failed_batches, 0)
        self.assertEqual(metrics.recovered_batches, 0)
        self.assertEqual(metrics.recovery_rate, 0.0)

    def test_recovery_rate_is_exported(self):
        metrics = Metrics()
        metrics.record_tools(
            [ToolResult.fatal("failed", "failed")],
            rollback_succeeded=True,
        )
        metrics.record_tools([ToolResult.fatal("failed", "failed")])

        self.assertEqual(metrics.failed_batches, 2)
        self.assertEqual(metrics.recovered_batches, 1)
        self.assertEqual(metrics.recovery_rate, 0.5)
        self.assertEqual(metrics.to_dict()["recovery_rate"], 0.5)
        self.assertIn("failed_batches=2", metrics.summary())
        self.assertIn("recovery_rate=50%", metrics.summary())

    def test_run_tool_batch_counts_successful_rollback_as_recovery(self):
        metrics = Metrics()
        store = RollbackStore()
        registry = FakeRegistry(
            {
                "ok": ToolResult.success("ok"),
                "failed": ToolResult.fatal("command_failed", "failed"),
            }
        )

        with mock.patch("agent_loop.print_tool_result"):
            run_tool_batch(
                registry,
                [
                    {"id": "ok", "name": "ok", "input": {}},
                    failure_block(),
                ],
                hooks=None,
                store=store,
                metrics=metrics,
            )

        self.assertEqual(store.rollback_calls, 1)
        self.assertEqual(metrics.failed_batches, 1)
        self.assertEqual(metrics.recovered_batches, 1)
        self.assertEqual(metrics.recovery_rate, 1.0)

    def test_rollback_rewrite_does_not_change_tool_failure_count(self):
        metrics = Metrics()
        store = RollbackStore()
        registry = FakeRegistry(
            {
                "write": ToolResult.success("ok"),
                "failed": ToolResult.fatal("command_failed", "failed"),
            },
            {
                "write": Tool(
                    name="write",
                    description="write a file",
                    side_effects=SideEffectMetadata(write_args=("path",)),
                )
            },
        )

        with mock.patch("agent_loop.print_tool_result"):
            results = run_tool_batch(
                registry,
                [
                    {"id": "write-1", "name": "write", "input": {}},
                    failure_block(),
                ],
                hooks=None,
                store=store,
                metrics=metrics,
            )

        self.assertTrue(results[0]["is_error"])
        self.assertEqual(metrics.tool_failures, 1)
        self.assertEqual(metrics.failed_batches, 1)
        self.assertEqual(metrics.recovered_batches, 1)

    def test_run_tool_batch_fallback_discard_is_not_recovery(self):
        metrics = Metrics()
        store = DiscardOnlyStore()
        registry = FakeRegistry(
            {"failed": ToolResult.fatal("command_failed", "failed")}
        )

        with mock.patch("agent_loop.print_tool_result"):
            run_tool_batch(
                registry,
                [failure_block()],
                hooks=None,
                store=store,
                metrics=metrics,
            )

        self.assertEqual(store.discard_calls, 1)
        self.assertEqual(metrics.failed_batches, 1)
        self.assertEqual(metrics.recovered_batches, 0)
        self.assertEqual(metrics.recovery_rate, 0.0)

    def test_run_tool_batch_rollback_error_counts_failure_without_recovery(self):
        metrics = Metrics()
        store = RollbackStore(rollback_error=RuntimeError("rollback failed"))
        registry = FakeRegistry(
            {"failed": ToolResult.fatal("command_failed", "failed")}
        )

        with mock.patch("agent_loop.print_tool_result"):
            with self.assertRaisesRegex(RuntimeError, "rollback failed"):
                run_tool_batch(
                    registry,
                    [failure_block()],
                    hooks=None,
                    store=store,
                    metrics=metrics,
                )

        self.assertEqual(store.rollback_calls, 1)
        self.assertEqual(metrics.failed_batches, 1)
        self.assertEqual(metrics.recovered_batches, 0)
        self.assertEqual(metrics.recovery_rate, 0.0)


if __name__ == "__main__":
    unittest.main()
