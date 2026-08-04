from __future__ import annotations

import os
import threading
import time
import unittest
from types import SimpleNamespace
from unittest import mock

import nanocode
from agent_loop import run_agent_turn
from registry import make_registry
from runtime_control import (
    CancellationToken,
    RuntimeBudget,
    TerminationReason,
)
from snapshots import SnapshotStore


def tool_response(identifier: str, *, usage: dict | None = None) -> dict:
    return {
        "content": [
            {
                "type": "tool_use",
                "id": identifier,
                "name": "glob",
                "input": {"pat": "*.py"},
            }
        ],
        "usage": usage or {"input_tokens": 1, "output_tokens": 1},
    }


class ScriptedProvider:
    def __init__(self, responses: list[dict]) -> None:
        self.responses = responses
        self.calls = 0

    def complete(self, *_args, **_kwargs) -> dict:
        response = self.responses[self.calls]
        self.calls += 1
        return response


class TestRuntimeBudget(unittest.TestCase):
    def test_environment_uses_production_defaults_and_allows_off(self):
        with mock.patch.dict(os.environ, {}, clear=True):
            defaults = RuntimeBudget.from_env()
        with mock.patch.dict(
            os.environ,
            {
                "NANOCODE_MAX_TOOL_ROUNDS": "off",
                "NANOCODE_MAX_TOKENS": "123",
                "NANOCODE_MAX_DURATION_SECONDS": "unlimited",
            },
            clear=True,
        ):
            overridden = RuntimeBudget.from_env()

        self.assertEqual(defaults.max_tool_rounds, 50)
        self.assertEqual(defaults.max_tokens, 1_000_000)
        self.assertEqual(defaults.max_duration_seconds, 3600)
        self.assertIsNone(overridden.max_tool_rounds)
        self.assertEqual(overridden.max_tokens, 123)
        self.assertIsNone(overridden.max_duration_seconds)

    def test_cost_and_duration_limits_have_structured_reasons(self):
        cost_runtime = RuntimeBudget(max_cost_usd=0.25).controller()
        cost_runtime.record_usage({"cost_usd": 0.25})
        cost = cost_runtime.check_before_model()

        clock = iter((10.0, 11.0)).__next__
        time_runtime = RuntimeBudget(max_duration_seconds=1).controller(clock=clock)
        duration = time_runtime.check_before_model()

        self.assertEqual(cost.reason, TerminationReason.COST_LIMIT)
        self.assertEqual(cost.to_dict()["reason"], "cost_limit")
        self.assertEqual(duration.reason, TerminationReason.TIME_LIMIT)

    def _run(self, provider, runtime, *, cancellation=None, checkpoint=None):
        return run_agent_turn(
            registry=make_registry(store=SnapshotStore(), cancellation=cancellation),
            messages=[{"role": "user", "content": "test"}],
            system_prompt="system",
            tools_schema=[],
            hook_runner=None,
            store=SnapshotStore(),
            model_provider=provider,
            runtime=runtime,
            cancellation=cancellation,
            checkpoint=checkpoint,
        )

    def test_token_budget_stops_before_tool_execution(self):
        runtime = RuntimeBudget(max_tokens=5).controller()
        provider = ScriptedProvider(
            [tool_response("glob-1", usage={"input_tokens": 5, "output_tokens": 1})]
        )
        checkpoints = []

        with mock.patch("agent_loop.print_tool_result"):
            completed = self._run(
                provider, runtime, checkpoint=lambda: checkpoints.append(1)
            )

        self.assertFalse(completed)
        self.assertEqual(provider.calls, 1)
        self.assertEqual(runtime.termination.reason, TerminationReason.TOKEN_LIMIT)
        self.assertEqual(checkpoints, [1])

    def test_tool_round_limit_stops_next_batch(self):
        runtime = RuntimeBudget(max_tool_rounds=1).controller()
        provider = ScriptedProvider([tool_response("glob-1"), tool_response("glob-2")])

        with mock.patch("agent_loop.print_tool_result"):
            completed = self._run(provider, runtime)

        self.assertFalse(completed)
        self.assertEqual(provider.calls, 2)
        self.assertEqual(runtime.tool_rounds, 1)
        self.assertEqual(runtime.termination.reason, TerminationReason.TOOL_ROUND_LIMIT)

    def test_repeated_tool_batch_is_blocked_before_third_execution(self):
        runtime = RuntimeBudget(
            max_repeated_tool_calls=2,
            max_no_progress_rounds=None,
        ).controller()
        provider = ScriptedProvider([tool_response("glob-1"), tool_response("glob-2")])

        with mock.patch("agent_loop.print_tool_result"):
            completed = self._run(provider, runtime)

        self.assertFalse(completed)
        self.assertEqual(runtime.tool_rounds, 1)
        self.assertEqual(
            runtime.termination.reason, TerminationReason.REPEATED_TOOL_CALL
        )

    def test_unchanged_tool_results_are_reported_as_no_progress(self):
        runtime = RuntimeBudget(
            max_repeated_tool_calls=None,
            max_no_progress_rounds=1,
        ).controller()
        provider = ScriptedProvider([tool_response("glob-1"), tool_response("glob-2")])

        with mock.patch("agent_loop.print_tool_result"):
            completed = self._run(provider, runtime)

        self.assertFalse(completed)
        self.assertEqual(runtime.tool_rounds, 2)
        self.assertEqual(runtime.termination.reason, TerminationReason.NO_PROGRESS)


class TestCancellation(unittest.TestCase):
    def test_top_level_interrupt_cancels_before_checkpoint(self):
        events = []

        class Token:
            def cancel(self):
                events.append("cancel")

            def reset(self):
                events.append("reset")

        class Store:
            @classmethod
            def from_env(cls, _cwd):
                return cls()

            def load(self):
                return None

            def save(self, *_args, **_kwargs):
                events.append("checkpoint")

        class Trace:
            session_id = "test-session"

            def record(self, *_args, **_kwargs):
                pass

            def close(self):
                pass

        registry = mock.Mock()
        registry.schema.return_value = []
        config = SimpleNamespace(hooks=[], mcp_servers=[], skills=[])
        sandbox = SimpleNamespace(mode="workspace")

        with (
            mock.patch.object(nanocode, "CancellationToken", return_value=Token()),
            mock.patch.object(nanocode, "SessionStore", Store),
            mock.patch.object(nanocode.TraceLogger, "from_env", return_value=Trace()),
            mock.patch.object(nanocode.SandboxPolicy, "from_env", return_value=sandbox),
            mock.patch.object(nanocode, "make_default_provider", return_value=object()),
            mock.patch.object(nanocode, "load_all", return_value=config),
            mock.patch.object(nanocode, "make_registry", return_value=registry),
            mock.patch.object(nanocode, "build_system_prompt", return_value="system"),
            mock.patch.object(nanocode, "print_status"),
            mock.patch.object(nanocode, "separator", return_value=""),
            mock.patch("builtins.input", side_effect=KeyboardInterrupt),
            mock.patch("sys.argv", ["nanocode"]),
        ):
            nanocode.main()

        self.assertEqual(events[:2], ["cancel", "checkpoint"])

    def test_agent_interrupt_cancels_and_checkpoints(self):
        token = CancellationToken()
        runtime = RuntimeBudget().controller()

        class InterruptingProvider:
            def complete(self, *_args, **_kwargs):
                raise KeyboardInterrupt

        checkpoints = []
        completed = run_agent_turn(
            registry=make_registry(store=SnapshotStore(), cancellation=token),
            messages=[{"role": "user", "content": "test"}],
            system_prompt="system",
            tools_schema=[],
            hook_runner=None,
            store=SnapshotStore(),
            model_provider=InterruptingProvider(),
            runtime=runtime,
            cancellation=token,
            checkpoint=lambda: checkpoints.append(1),
        )

        self.assertFalse(completed)
        self.assertTrue(token.cancelled)
        self.assertEqual(runtime.termination.reason, TerminationReason.CANCELLED)
        self.assertEqual(checkpoints, [1])

    def test_cancel_token_kills_registered_bash_process_group(self):
        token = CancellationToken()
        registry = make_registry(store=SnapshotStore(), cancellation=token)
        observed = []

        def run_bash() -> None:
            observed.append(registry.run_result("bash", {"cmd": "sleep 10"}))

        thread = threading.Thread(target=run_bash)
        started = time.monotonic()
        thread.start()
        time.sleep(0.15)
        token.cancel()
        thread.join(timeout=2)

        self.assertFalse(thread.is_alive())
        self.assertLess(time.monotonic() - started, 2)
        self.assertEqual(len(observed), 1)
        self.assertFalse(observed[0].ok)
        self.assertEqual(observed[0].error_type, "cancelled")


if __name__ == "__main__":
    unittest.main()
