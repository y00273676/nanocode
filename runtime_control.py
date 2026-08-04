"""Agent 运行时预算、终止状态与协作式取消。"""

from __future__ import annotations

import json
import os
import signal
import threading
import time
from dataclasses import dataclass, field
from enum import Enum
from typing import Any

from result_types import ToolResult

DEFAULT_MAX_TOOL_ROUNDS = 50
DEFAULT_MAX_TOKENS = 1_000_000
DEFAULT_MAX_DURATION_SECONDS = 3600.0


class TerminationReason(str, Enum):
    """一次 agent turn 被主动停止的机器可读原因。"""

    CANCELLED = "cancelled"
    TOOL_ROUND_LIMIT = "tool_round_limit"
    TOKEN_LIMIT = "token_limit"
    COST_LIMIT = "cost_limit"
    TIME_LIMIT = "time_limit"
    NO_PROGRESS = "no_progress"
    REPEATED_TOOL_CALL = "repeated_tool_call"


@dataclass(frozen=True)
class Termination:
    """终止原因及当时的可观测运行状态。"""

    reason: TerminationReason
    message: str
    metadata: dict[str, Any] = field(default_factory=dict)

    def to_dict(self) -> dict[str, Any]:
        return {
            "reason": self.reason.value,
            "message": self.message,
            "metadata": dict(self.metadata),
        }


@dataclass(frozen=True)
class RuntimeBudget:
    """单个 agent turn 的资源与循环上限；None 表示不限制。"""

    max_tool_rounds: int | None = DEFAULT_MAX_TOOL_ROUNDS
    max_tokens: int | None = DEFAULT_MAX_TOKENS
    max_cost_usd: float | None = None
    max_duration_seconds: float | None = DEFAULT_MAX_DURATION_SECONDS
    max_no_progress_rounds: int | None = 3
    max_repeated_tool_calls: int | None = 3

    def __post_init__(self) -> None:
        for name, value in (
            ("max_tool_rounds", self.max_tool_rounds),
            ("max_tokens", self.max_tokens),
            ("max_no_progress_rounds", self.max_no_progress_rounds),
            ("max_repeated_tool_calls", self.max_repeated_tool_calls),
        ):
            if value is not None and value < 1:
                raise ValueError(f"{name} must be at least 1")
        for name, value in (
            ("max_cost_usd", self.max_cost_usd),
            ("max_duration_seconds", self.max_duration_seconds),
        ):
            if value is not None and value <= 0:
                raise ValueError(f"{name} must be positive")

    @classmethod
    def from_env(cls) -> RuntimeBudget:
        """从环境读取预算；未设置时采用适合交互 CLI 的默认上限。"""

        def integer(name: str, default: int | None) -> int | None:
            value = os.environ.get(name)
            if value is None or not value.strip():
                return default
            if value.strip().lower() in {"off", "none", "unlimited"}:
                return None
            return int(value)

        def decimal(name: str, default: float | None) -> float | None:
            value = os.environ.get(name)
            if value is None or not value.strip():
                return default
            if value.strip().lower() in {"off", "none", "unlimited"}:
                return None
            return float(value)

        return cls(
            max_tool_rounds=integer(
                "NANOCODE_MAX_TOOL_ROUNDS", DEFAULT_MAX_TOOL_ROUNDS
            ),
            max_tokens=integer("NANOCODE_MAX_TOKENS", DEFAULT_MAX_TOKENS),
            max_cost_usd=decimal("NANOCODE_MAX_COST_USD", None),
            max_duration_seconds=decimal(
                "NANOCODE_MAX_DURATION_SECONDS", DEFAULT_MAX_DURATION_SECONDS
            ),
            max_no_progress_rounds=integer("NANOCODE_MAX_NO_PROGRESS_ROUNDS", 3),
            max_repeated_tool_calls=integer("NANOCODE_MAX_REPEATED_TOOL_CALLS", 3),
        )

    def controller(self, *, clock=time.monotonic) -> RuntimeController:
        """为一次独立的 agent turn 创建可变的运行状态。"""
        return RuntimeController(self, clock=clock)


class CancellationToken:
    """跨 agent loop 与子进程共享的协作式取消令牌。"""

    def __init__(self) -> None:
        self._event = threading.Event()
        self._lock = threading.Lock()
        self._processes: set[Any] = set()

    @property
    def cancelled(self) -> bool:
        return self._event.is_set()

    def reset(self) -> None:
        """在上一个任务已清理完子进程后复用令牌。"""
        with self._lock:
            if self._processes:
                raise RuntimeError(
                    "cannot reset cancellation token with active processes"
                )
            self._event.clear()

    def cancel(self) -> None:
        """通知所有执行者停止，并立即终止已登记的进程组。"""
        self._event.set()
        with self._lock:
            processes = list(self._processes)
        for proc in processes:
            self._terminate_process_group(proc)

    def register_process(self, proc: Any) -> bool:
        """登记子进程；若已取消，调用方不应继续等待该进程。"""
        with self._lock:
            self._processes.add(proc)
            cancelled = self._event.is_set()
        if cancelled:
            self._terminate_process_group(proc)
        return not cancelled

    def unregister_process(self, proc: Any) -> None:
        """在子进程 reap 后移除登记。"""
        with self._lock:
            self._processes.discard(proc)

    @staticmethod
    def _terminate_process_group(proc: Any) -> None:
        if getattr(proc, "poll", lambda: None)() is not None:
            return
        try:
            if os.name == "posix":
                os.killpg(proc.pid, signal.SIGKILL)
            else:
                proc.kill()
        except (OSError, ProcessLookupError):
            pass


class RuntimeController:
    """累计 usage 并在安全边界给 agent loop 提供终止决定。"""

    def __init__(self, budget: RuntimeBudget, *, clock=time.monotonic) -> None:
        self.budget = budget
        self._clock = clock
        self.started_at = clock()
        self.tool_rounds = 0
        self.input_tokens = 0
        self.output_tokens = 0
        self.cost_usd = 0.0
        self.termination: Termination | None = None
        self._last_tool_batch = ""
        self._repeated_tool_batches = 0
        self._last_result_batch = ""
        self._no_progress_rounds = 0

    @property
    def total_tokens(self) -> int:
        return self.input_tokens + self.output_tokens

    def record_usage(self, usage: dict | None) -> None:
        """记录 provider usage；未知 cost 字段不会阻断执行。"""
        if not usage:
            return
        self.input_tokens += int(
            usage.get("input_tokens", usage.get("prompt_tokens", 0)) or 0
        )
        self.output_tokens += int(
            usage.get("output_tokens", usage.get("completion_tokens", 0)) or 0
        )
        for key in ("cost_usd", "total_cost_usd", "cost"):
            value = usage.get(key)
            if isinstance(value, (int, float)):
                self.cost_usd += float(value)
                break

    def check_before_model(
        self, cancellation: CancellationToken | None = None
    ) -> Termination | None:
        """在 API 请求前检查取消、时长与累计 usage。"""
        if cancellation and cancellation.cancelled:
            return self._stop(TerminationReason.CANCELLED, "Task cancelled")
        if self.budget.max_duration_seconds is not None:
            elapsed = self._clock() - self.started_at
            if elapsed >= self.budget.max_duration_seconds:
                return self._stop(
                    TerminationReason.TIME_LIMIT,
                    "Runtime duration limit reached",
                    elapsed_seconds=elapsed,
                    limit=self.budget.max_duration_seconds,
                )
        if (
            self.budget.max_tokens is not None
            and self.total_tokens >= self.budget.max_tokens
        ):
            return self._stop(
                TerminationReason.TOKEN_LIMIT,
                "Token budget reached",
                tokens=self.total_tokens,
                limit=self.budget.max_tokens,
            )
        if (
            self.budget.max_cost_usd is not None
            and self.cost_usd >= self.budget.max_cost_usd
        ):
            return self._stop(
                TerminationReason.COST_LIMIT,
                "Cost budget reached",
                cost_usd=self.cost_usd,
                limit=self.budget.max_cost_usd,
            )
        return self.termination

    def check_before_tools(self, tool_blocks: list[dict]) -> Termination | None:
        """在副作用发生前阻止超限或重复工具批次。"""
        if not tool_blocks:
            return self.termination
        if (
            self.budget.max_tool_rounds is not None
            and self.tool_rounds >= self.budget.max_tool_rounds
        ):
            return self._stop(
                TerminationReason.TOOL_ROUND_LIMIT,
                "Tool round limit reached",
                tool_rounds=self.tool_rounds,
                limit=self.budget.max_tool_rounds,
            )
        signature = self._tool_signature(tool_blocks)
        prospective_repeats = (
            self._repeated_tool_batches + 1 if signature == self._last_tool_batch else 1
        )
        if (
            self.budget.max_repeated_tool_calls is not None
            and prospective_repeats >= self.budget.max_repeated_tool_calls
        ):
            return self._stop(
                TerminationReason.REPEATED_TOOL_CALL,
                "Repeated identical tool call batch detected",
                repeats=prospective_repeats,
                limit=self.budget.max_repeated_tool_calls,
            )
        self._last_tool_batch = signature
        self._repeated_tool_batches = prospective_repeats
        return None

    def record_tool_results(self, results: list[ToolResult]) -> Termination | None:
        """统计工具轮次并识别连续不变的工具结果。"""
        self.tool_rounds += 1
        signature = json.dumps(
            [result.to_model_text() for result in results],
            ensure_ascii=False,
            sort_keys=True,
        )
        if signature == self._last_result_batch:
            self._no_progress_rounds += 1
        else:
            self._last_result_batch = signature
            self._no_progress_rounds = 0
        if (
            self.budget.max_no_progress_rounds is not None
            and self._no_progress_rounds >= self.budget.max_no_progress_rounds
        ):
            return self._stop(
                TerminationReason.NO_PROGRESS,
                "No progress across consecutive tool rounds",
                no_progress_rounds=self._no_progress_rounds,
                limit=self.budget.max_no_progress_rounds,
            )
        return self.termination

    def _stop(
        self,
        reason: TerminationReason,
        message: str,
        **metadata: Any,
    ) -> Termination:
        if self.termination is None:
            self.termination = Termination(reason, message, metadata)
        return self.termination

    @staticmethod
    def _tool_signature(tool_blocks: list[dict]) -> str:
        return json.dumps(
            [
                {"name": block.get("name"), "input": block.get("input", {})}
                for block in tool_blocks
            ],
            ensure_ascii=False,
            sort_keys=True,
            separators=(",", ":"),
        )
