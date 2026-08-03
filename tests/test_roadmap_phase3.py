from __future__ import annotations

import unittest

from memory import maybe_compress
from planning import PlanState, format_plan, parse_plan


class TestPlanState(unittest.TestCase):
    def test_plan_dataclass_tracks_completion(self):
        state = parse_plan(
            """[PLAN]\n1. [x] inspect\n2. [→] implement\n3. test\n[/PLAN]"""
        )

        self.assertEqual(state.status, "active")
        self.assertEqual(state.steps[0].status, "completed")
        self.assertIn("[→] implement", format_plan(state))

    def test_compression_reserves_system_and_tools_budget(self):
        messages = []
        for index in range(8):
            messages.append({"role": "user", "content": f"constraint {index}"})
            messages.append(
                {
                    "role": "assistant",
                    "content": [
                        {"type": "text", "text": "decision"},
                        {
                            "type": "tool_use",
                            "name": "write",
                            "input": {"path": f"file{index}.py"},
                        },
                    ],
                }
            )

        compressed = maybe_compress(
            messages,
            token_budget=1000,
            reserved_tokens=800,
            keep_recent_turns=2,
        )

        summary = compressed[0]["content"]
        self.assertIn("[User constraints]", summary)
        self.assertIn("[Modified files]", summary)
        self.assertIn("[Test results]", summary)
        self.assertIn("[Key decisions]", summary)
        self.assertIn("[Remaining steps]", summary)

    def test_fifty_plus_turns_keep_recent_work_and_fixed_summary(self):
        messages = []
        for index in range(55):
            messages.append({"role": "user", "content": f"constraint {index}"})
            messages.append(
                {
                    "role": "assistant",
                    "content": [
                        {"type": "text", "text": f"decision {index}"},
                        {
                            "type": "tool_use",
                            "name": "write",
                            "input": {"path": f"file{index}.py"},
                        },
                    ],
                }
            )

        compressed = maybe_compress(messages, token_budget=1000, keep_recent_turns=6)

        self.assertLess(len(compressed), len(messages))
        self.assertIn("[User constraints]", compressed[0]["content"])
        self.assertIn("constraint 54", " ".join(str(item) for item in compressed[-12:]))

    def test_recompress_merges_previous_summary_without_losing_history(self):
        early_constraint = "早期约束：保持兼容 Python 3.10"
        early_file = "src/early.py"
        messages = [
            {"role": "user", "content": early_constraint},
            {
                "role": "assistant",
                "content": [
                    {
                        "type": "tool_use",
                        "name": "write",
                        "input": {"path": early_file},
                    }
                ],
            },
            {"role": "user", "content": "完成第一阶段实现"},
            {
                "role": "assistant",
                "content": [
                    {
                        "type": "tool_use",
                        "name": "write",
                        "input": {"path": "src/phase1.py"},
                    }
                ],
            },
            {"role": "user", "content": "运行第一轮测试"},
            {
                "role": "assistant",
                "content": [
                    {
                        "type": "tool_use",
                        "name": "write",
                        "input": {"path": "src/tests.py"},
                    }
                ],
            },
            # 这两条位于第一次压缩保留的窗口中，第二次压缩会与历史摘要合并。
            {"role": "user", "content": early_constraint},
            {
                "role": "assistant",
                "content": [
                    {
                        "type": "tool_use",
                        "name": "write",
                        "input": {"path": early_file},
                    }
                ],
            },
            {"role": "user", "content": "继续最近的实现"},
            {
                "role": "assistant",
                "content": [
                    {
                        "type": "tool_use",
                        "name": "write",
                        "input": {"path": "src/latest.py"},
                    }
                ],
            },
        ]

        first = maybe_compress(messages, force=True, keep_recent_turns=2)
        second = maybe_compress(first, force=True, keep_recent_turns=1)
        summary = second[0]["content"]

        self.assertIn(early_constraint, summary)
        self.assertIn(early_file, summary)
        self.assertEqual(summary.count(early_constraint), 1)
        self.assertEqual(summary.count(early_file), 1)
        for section in (
            "[User constraints]",
            "[Modified files]",
            "[Test results]",
            "[Key decisions]",
            "[Remaining steps]",
        ):
            self.assertEqual(summary.count(section), 1)

    def test_recompress_replaces_stale_remaining_steps_with_latest_plan(self):
        first_messages = [
            {"role": "user", "content": "开始实现 parser"},
            {
                "role": "assistant",
                "content": [
                    {
                        "type": "text",
                        "text": "[PLAN]\n1. implement parser\n[/PLAN]",
                    }
                ],
            },
            {"role": "user", "content": "继续处理其他工作"},
            {"role": "assistant", "content": [{"type": "text", "text": "继续"}]},
        ]
        first = maybe_compress(first_messages, force=True, keep_recent_turns=1)
        self.assertIn("implement parser", first[0]["content"])

        second_input = [
            *first,
            {"role": "user", "content": "更新 parser 计划"},
            {
                "role": "assistant",
                "content": [
                    {
                        "type": "text",
                        "text": "[PLAN]\n1. [x] implement parser\n[/PLAN]",
                    }
                ],
            },
            {"role": "user", "content": "最近的操作"},
            {"role": "assistant", "content": [{"type": "text", "text": "完成"}]},
        ]

        second = maybe_compress(second_input, force=True, keep_recent_turns=1)
        summary = second[0]["content"]

        self.assertIn("[Remaining steps]\n- None recorded", summary)
        self.assertNotIn("- implement parser", summary)

    def test_summary_only_records_paths_from_mutating_tools(self):
        messages = [
            {"role": "user", "content": "检查并修改文件"},
            {
                "role": "assistant",
                "content": [
                    {
                        "type": "tool_use",
                        "name": "read",
                        "input": {"path": "src/read-only.py"},
                    },
                    {
                        "type": "tool_use",
                        "name": "diff",
                        "input": {"path": "src/diff-only.py"},
                    },
                    {
                        "type": "tool_use",
                        "name": "write",
                        "input": {"path": "src/changed.py"},
                    },
                ],
            },
            {"role": "user", "content": "继续处理"},
            {"role": "assistant", "content": [{"type": "text", "text": "完成"}]},
        ]

        compressed = maybe_compress(messages, force=True, keep_recent_turns=1)
        summary = compressed[0]["content"]

        self.assertIn("src/changed.py", summary)
        self.assertNotIn("src/read-only.py", summary)
        self.assertNotIn("src/diff-only.py", summary)


if __name__ == "__main__":
    unittest.main()
