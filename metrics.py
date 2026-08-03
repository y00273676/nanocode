from __future__ import annotations

"""会话级完成率、工具轮次和失败恢复指标。"""

from dataclasses import dataclass

from result_types import ToolResult


@dataclass
class Metrics:
    """记录一次 nanocode 会话的可观测执行指标。"""

    api_requests: int = 0
    api_failures: int = 0
    tool_rounds: int = 0
    tools_executed: int = 0
    tool_failures: int = 0
    failed_batches: int = 0
    recovered_batches: int = 0
    tasks_started: int = 0
    tasks_completed: int = 0
    tasks_abandoned: int = 0
    input_tokens: int = 0
    output_tokens: int = 0

    def record_task_start(self) -> None:
        self.tasks_started += 1

    def record_task_completed(self) -> None:
        self.tasks_completed += 1

    def record_task_abandoned(self) -> None:
        self.tasks_abandoned += 1

    def record_usage(self, usage: dict | None) -> None:
        if not usage:
            return
        self.input_tokens += int(
            usage.get("input_tokens", usage.get("prompt_tokens", 0)) or 0
        )
        self.output_tokens += int(
            usage.get("output_tokens", usage.get("completion_tokens", 0)) or 0
        )

    def record_api(self, *, failed: bool = False) -> None:
        self.api_requests += 1
        if failed:
            self.api_failures += 1

    def record_tools(
        self,
        results: list[ToolResult],
        *,
        rollback_succeeded: bool = False,
    ) -> None:
        self.tool_rounds += 1
        self.tools_executed += len(results)
        self.tool_failures += sum(result.is_failure() for result in results)
        if results and any(result.is_failure() for result in results):
            self.failed_batches += 1
            if rollback_succeeded:
                self.recovered_batches += 1

    def summary(self) -> str:
        return (
            f"api={self.api_requests}/{self.api_failures} failed, "
            f"tool_rounds={self.tool_rounds}, tools={self.tools_executed}, "
            f"tool_failures={self.tool_failures}, failed_batches={self.failed_batches}, "
            f"recovered={self.recovered_batches}, recovery_rate={self.recovery_rate:.0%}, "
            f"completion={self.completion_rate:.0%}, tokens={self.input_tokens}/{self.output_tokens}"
        )

    @property
    def completion_rate(self) -> float:
        return self.tasks_completed / self.tasks_started if self.tasks_started else 0.0

    @property
    def recovery_rate(self) -> float:
        return (
            self.recovered_batches / self.failed_batches if self.failed_batches else 0.0
        )

    def to_dict(self) -> dict:
        return {
            "api_requests": self.api_requests,
            "api_failures": self.api_failures,
            "tool_rounds": self.tool_rounds,
            "tools_executed": self.tools_executed,
            "tool_failures": self.tool_failures,
            "failed_batches": self.failed_batches,
            "recovered_batches": self.recovered_batches,
            "tasks_started": self.tasks_started,
            "tasks_completed": self.tasks_completed,
            "tasks_abandoned": self.tasks_abandoned,
            "input_tokens": self.input_tokens,
            "output_tokens": self.output_tokens,
            "completion_rate": self.completion_rate,
            "recovery_rate": self.recovery_rate,
        }
