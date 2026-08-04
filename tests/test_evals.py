"""离线端到端评测框架自身的回归测试。"""

from __future__ import annotations

import json
import os
import tempfile
import unittest

from evals.runner import EvalThresholds, main, run_evaluations
from fs_utils import safe_read


class TestOfflineAgentEvaluations(unittest.TestCase):
    def test_all_scripted_agent_scenarios_pass_the_default_gate(self):
        report = run_evaluations()

        self.assertTrue(report.gate_passed, report.gate_failures)
        self.assertEqual(report.aggregate["tasks_started"], 13)
        self.assertEqual(report.aggregate["tasks_completed"], 13)
        self.assertEqual(report.aggregate["task_completion_rate"], 1.0)
        self.assertGreater(report.aggregate["tool_rounds"], 0)
        self.assertGreater(report.aggregate["input_tokens"], 0)
        self.assertEqual(report.aggregate["human_interventions"], 0)
        self.assertTrue(all(case.passed for case in report.cases))
        self.assertTrue(
            all(
                "model_request" in case.details["trace_events"] for case in report.cases
            )
        )
        self.assertEqual(report.cases[0].details["trace_events"].count("tool_start"), 2)

    def test_thresholds_turn_a_regression_into_a_failed_gate(self):
        report = run_evaluations(EvalThresholds(max_tool_rounds=0))

        self.assertFalse(report.gate_passed)
        self.assertIn("tool rounds exceed maximum", report.gate_failures)

    def test_cli_writes_machine_readable_report(self):
        with tempfile.TemporaryDirectory() as root:
            path = os.path.join(root, "report.json")
            exit_code = main(["--json", path])

            payload = json.loads(safe_read(path))
            self.assertEqual(exit_code, 0)
            self.assertTrue(payload["gate_passed"])
            self.assertEqual(payload["aggregate"]["tasks_completed"], 13)
            self.assertEqual(len(payload["cases"]), 13)


if __name__ == "__main__":
    unittest.main()
