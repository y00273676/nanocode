import json
import unittest
from unittest import mock

from commands import CommandContext, handle_command
from errors import RetryableError
from hooks import HookRunner
from memory import estimate_tokens, maybe_compress
from planning import (
    CONTINUE_NUDGE,
    FAILURE_NUDGE,
    PLAN_OPEN,
    after_tool_nudge,
    has_active_plan,
    is_complex_task,
    prepare_user_turn,
    tool_result_failed,
)
from registry import make_registry
from result_types import ToolResult, format_fatal_result
from retry import retry_with_backoff
from snapshots import SnapshotStore
from tool_spec import HookBinding
from tools_builtin import make_builtin_tools


class TestMemory(unittest.TestCase):
    def test_estimate_tokens_grows_with_content(self):
        short = [{"role": "user", "content": "hi"}]
        long = [{"role": "user", "content": "x" * 400}]
        self.assertLess(estimate_tokens(short), estimate_tokens(long))

    def test_compresses_long_conversations(self):
        messages = []
        for i in range(12):
            messages.append({"role": "user", "content": f"question {i} " + "x" * 500})
            messages.append(
                {
                    "role": "assistant",
                    "content": [{"type": "text", "text": f"answer {i}"}],
                }
            )
        compressed = maybe_compress(messages, keep_recent_turns=6)
        self.assertLess(len(compressed), len(messages))
        self.assertTrue(
            compressed[0]["content"].startswith("[Earlier conversation summary")
        )


class TestPlanning(unittest.TestCase):
    def test_simple_task_not_complex(self):
        self.assertFalse(is_complex_task("what files are here?"))

    def test_multi_step_task_detected(self):
        self.assertTrue(
            is_complex_task("创建项目、写测试、运行测试、修复失败测试、然后提交")
        )

    def test_plan_first_injected_once(self):
        task = "创建项目、写测试、运行测试、修复失败测试、然后提交"
        first = prepare_user_turn(task, [])
        self.assertIn("Before calling any tools", first)
        msgs = [
            {
                "role": "assistant",
                "content": [{"type": "text", "text": f"{PLAN_OPEN}\n1. step\n[/PLAN]"}],
            }
        ]
        second = prepare_user_turn(task, msgs)
        self.assertNotIn("Before calling any tools", second)

    def test_tool_result_failure_and_nudges(self):
        msgs = [
            {
                "role": "assistant",
                "content": [{"type": "text", "text": f"{PLAN_OPEN}\n1. a\n[/PLAN]"}],
            }
        ]
        self.assertTrue(has_active_plan(msgs))
        failure_text = format_fatal_result(
            "edit_failed", "old_string not found"
        ).to_model_text()
        self.assertTrue(tool_result_failed(failure_text))
        self.assertFalse(tool_result_failed("ok"))
        self.assertEqual(after_tool_nudge([{"content": "ok"}], msgs), CONTINUE_NUDGE)
        self.assertEqual(
            after_tool_nudge([{"content": failure_text}], msgs),
            FAILURE_NUDGE,
        )
        self.assertIsNone(after_tool_nudge([{"content": "ok"}], []))


class TestRetry(unittest.TestCase):
    def test_retries_then_succeeds(self):
        attempts = {"n": 0}

        def flaky():
            attempts["n"] += 1
            if attempts["n"] < 3:
                raise RetryableError("transient")
            return "ok"

        self.assertEqual(retry_with_backoff(flaky, max_attempts=3, base_delay=0), "ok")
        self.assertEqual(attempts["n"], 3)


class TestRegistry(unittest.TestCase):
    def test_unknown_tool_structured_error(self):
        reg = make_registry()
        data = json.loads(reg.run("nonexistent_tool", {}))
        self.assertEqual(data["type"], "tool_not_found")
        self.assertFalse(data["retryable"])

    def test_edit_handler_missing_old_returns_structured_error(self):
        import os
        import tempfile

        tmp = tempfile.mkdtemp()
        path = os.path.join(tmp, "demo.txt")
        with open(path, "w", encoding="utf-8") as f:
            f.write("hello\n")
        store = SnapshotStore()
        reg = make_registry(store=store)
        old_cwd = os.getcwd()
        os.chdir(tmp)
        try:
            result = reg.run("edit", {"path": "demo.txt", "old": "missing", "new": "x"})
            data = json.loads(result)
            self.assertTrue(data["error"])
            self.assertEqual(data["type"], "edit_failed")
        finally:
            os.chdir(old_cwd)


class TestHooks(unittest.TestCase):
    def test_failure_result_triggers_post_tool_use_failure(self):
        from tool_spec import Tool

        runner = HookRunner([], project_cwd="/tmp")
        tool = Tool(
            name="edit",
            description="",
            after_hooks=[HookBinding("after_edit")],
        )
        failure = format_fatal_result("edit_failed", "boom").to_model_text()
        with mock.patch.object(runner, "run", wraps=runner.run) as run_mock:
            runner.after_tool(tool, {"path": "a.txt"}, failure)
            events = [call.args[0] for call in run_mock.call_args_list]
        self.assertIn("post_tool_use_failure", events)


class TestCommands(unittest.TestCase):
    def test_clear_command_clears_injected_store(self):
        store = SnapshotStore()
        store.begin_batch()
        store.commit_batch()
        ctx = CommandContext()
        ctx.store = store
        handle_command(ctx, "/c")
        self.assertEqual(ctx.messages, [])
        self.assertEqual(store._stack, [])


class TestBuiltinTools(unittest.TestCase):
    def test_bash_tool_declares_shell_hooks(self):
        tools = make_builtin_tools(SnapshotStore())
        bash = next(t for t in tools if t.name == "bash")
        self.assertEqual(bash.before_hooks[0].event, "before_shell")
        self.assertEqual(bash.after_hooks[0].event, "after_shell")

    def test_edit_tool_declares_after_edit_hook(self):
        tools = make_builtin_tools(SnapshotStore())
        edit = next(t for t in tools if t.name == "edit")
        self.assertEqual(edit.after_hooks[0].event, "after_edit")


if __name__ == "__main__":
    unittest.main()
