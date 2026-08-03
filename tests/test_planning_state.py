from __future__ import annotations

import unittest

from planning import (
    CONTINUE_NUDGE,
    PLAN_FIRST_SUFFIX,
    PlanState,
    after_tool_nudge,
    prepare_user_turn,
    update_plan_state,
)


COMPLEX_TASK = "创建项目、写测试、运行测试、修复失败测试、然后提交"


def assistant_plan(text: str) -> dict:
    return {
        "role": "assistant",
        "content": [{"type": "text", "text": text}],
    }


class TestPlanningStateLifecycle(unittest.TestCase):
    def test_completed_or_abandoned_state_allows_new_plan(self):
        old_messages = [assistant_plan("[PLAN]\n1. [x] old work\n[/PLAN]")]

        for status in ("completed", "abandoned"):
            with self.subTest(status=status):
                prepared = prepare_user_turn(
                    COMPLEX_TASK,
                    old_messages,
                    plan_state=PlanState(status=status),
                )
                self.assertIn(PLAN_FIRST_SUFFIX, prepared)

    def test_active_state_blocks_new_plan_and_keeps_nudge(self):
        state = PlanState(status="active")
        messages = [assistant_plan("[PLAN]\n1. implement\n[/PLAN]")]

        self.assertNotIn(
            PLAN_FIRST_SUFFIX,
            prepare_user_turn(COMPLEX_TASK, messages, plan_state=state),
        )
        self.assertEqual(
            after_tool_nudge(
                [{"content": "ok"}],
                messages,
                plan_state=state,
            ),
            CONTINUE_NUDGE,
        )

    def test_completed_or_abandoned_state_disables_nudge(self):
        messages = [assistant_plan("[PLAN]\n1. implement\n[/PLAN]")]

        for status in ("completed", "abandoned"):
            with self.subTest(status=status):
                self.assertIsNone(
                    after_tool_nudge(
                        [{"content": "ok"}],
                        messages,
                        plan_state=PlanState(status=status),
                    )
                )

    def test_response_without_plan_does_not_revive_explicit_state(self):
        state = PlanState(status="completed", reason="completed by user")
        messages = [
            assistant_plan("[PLAN]\n1. old work\n[/PLAN]"),
            {"role": "user", "content": "继续"},
            assistant_plan("已完成，没有新的计划。"),
        ]

        update_plan_state(state, messages)

        self.assertEqual(state.status, "completed")
        self.assertEqual(state.reason, "completed by user")

    def test_only_current_response_plan_updates_state(self):
        state = PlanState(status="abandoned")
        messages = [
            assistant_plan("[PLAN]\n1. old work\n[/PLAN]"),
            {"role": "user", "content": "开始新任务"},
            assistant_plan("[PLAN]\n1. new work\n[/PLAN]"),
        ]

        update_plan_state(state, messages)

        self.assertEqual(state.status, "active")
        self.assertEqual([step.text for step in state.steps], ["new work"])


if __name__ == "__main__":
    unittest.main()
