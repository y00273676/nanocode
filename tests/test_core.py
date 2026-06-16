import json
import unittest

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
from retry import retry_with_backoff
from tool_types import RetryableError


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
                {"role": "assistant", "content": [{"type": "text", "text": f"answer {i}"}]}
            )
        compressed = maybe_compress(messages, keep_recent_turns=6)
        self.assertLess(len(compressed), len(messages))
        self.assertTrue(compressed[0]["content"].startswith("[Earlier conversation summary"))


class TestPlanning(unittest.TestCase):
    def test_simple_task_not_complex(self):
        self.assertFalse(is_complex_task("what files are here?"))

    def test_multi_step_task_detected(self):
        self.assertTrue(is_complex_task("创建项目、写测试、运行测试、修复失败测试、然后提交"))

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
        self.assertTrue(tool_result_failed(json.dumps({"error": True})))
        self.assertFalse(tool_result_failed("ok"))
        self.assertEqual(after_tool_nudge([{"content": "ok"}], msgs), CONTINUE_NUDGE)
        self.assertEqual(
            after_tool_nudge([{"content": json.dumps({"error": True})}], msgs),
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


if __name__ == "__main__":
    unittest.main()
