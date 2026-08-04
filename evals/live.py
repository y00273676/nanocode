"""可选的真实模型只读冒烟评测；默认 CI 不运行。"""

from __future__ import annotations

import json
import os
import tempfile

from agent_loop import run_agent_turn
from approval import ApprovalPolicy
from fs_utils import safe_write
from model_provider import make_default_provider
from registry import make_registry
from runtime_control import RuntimeBudget
from sandbox import SandboxPolicy
from snapshots import SnapshotStore

MARKER = "NANOCODE_LIVE_EVAL_7F3A"


def run_live_evaluation() -> dict:
    """用真实 provider 验证模型能在受限工作区完成一次读取任务。"""
    if not (
        os.environ.get("OPENROUTER_API_KEY") or os.environ.get("ANTHROPIC_API_KEY")
    ):
        return {"passed": False, "skipped": True, "reason": "missing API key"}
    old_cwd = os.getcwd()
    with tempfile.TemporaryDirectory(prefix="nanocode-live-eval-") as root:
        try:
            os.chdir(root)
            safe_write(os.path.join(root, "fixture.txt"), f"marker={MARKER}\n")
            store = SnapshotStore()
            sandbox = SandboxPolicy(
                mode="strict",
                workspace_root=root,
                network_mode="deny",
            )
            registry = make_registry(
                store=store,
                sandbox=sandbox,
                approval_policy=ApprovalPolicy(fail_closed=True),
            )
            messages = [
                {
                    "role": "user",
                    "content": "Read fixture.txt and reply with its marker exactly.",
                }
            ]
            completed = run_agent_turn(
                registry=registry,
                messages=messages,
                system_prompt="Complete only the requested read-only evaluation task.",
                tools_schema=registry.schema(),
                hook_runner=None,
                store=store,
                model_provider=make_default_provider(),
                runtime=RuntimeBudget(
                    max_tool_rounds=3,
                    max_tokens=20_000,
                    max_duration_seconds=120,
                ).controller(),
            )
            final_text = " ".join(
                str(block.get("text", ""))
                for message in messages
                if message.get("role") == "assistant"
                for block in (
                    message.get("content", [])
                    if isinstance(message.get("content"), list)
                    else []
                )
                if isinstance(block, dict) and block.get("type") == "text"
            )
            return {
                "passed": bool(completed and MARKER in final_text),
                "skipped": False,
                "completed": completed,
                "marker_found": MARKER in final_text,
            }
        finally:
            os.chdir(old_cwd)


def main() -> int:
    report = run_live_evaluation()
    print(json.dumps(report, ensure_ascii=False, sort_keys=True))
    return 0 if report["passed"] else 2 if report.get("skipped") else 1


if __name__ == "__main__":
    raise SystemExit(main())
