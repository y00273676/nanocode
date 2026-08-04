"""读取审计 trace，并重建任务执行与失败因果时间线。"""

from __future__ import annotations

import json
from collections import defaultdict
from collections.abc import Iterable, Mapping
from dataclasses import dataclass
from typing import Any

from fs_utils import safe_read


@dataclass(frozen=True)
class TraceEvent:
    """一条已验证的 JSONL 审计事件。"""

    line: int
    timestamp: str
    event: str
    fields: dict[str, Any]

    @property
    def correlation(self) -> dict[str, str]:
        """返回可用于筛选事件的关联字段。"""
        keys = ("session_id", "task_id", "turn_id", "batch_id", "tool_use_id")
        return {
            key: value
            for key in keys
            if isinstance((value := self.fields.get(key)), str)
        }


@dataclass(frozen=True)
class FailureTimelineItem:
    """失败或恢复相关事件的紧凑视图。"""

    timestamp: str
    event: str
    correlation: dict[str, str]
    tool: str | None = None
    error_type: str | None = None
    causes: tuple[str, ...] = ()


class TraceReplay:
    """无副作用地重建一份 JSONL trace 的执行轨迹。"""

    def __init__(self, events: Iterable[TraceEvent]) -> None:
        self.events = tuple(events)

    @classmethod
    def load(cls, path: str) -> TraceReplay:
        """加载有效 JSONL 行；损坏或不完整行会被忽略。"""
        events: list[TraceEvent] = []
        for line_number, raw_line in enumerate(safe_read(path).splitlines(), 1):
            try:
                raw = json.loads(raw_line)
            except json.JSONDecodeError:
                continue
            if not isinstance(raw, Mapping):
                continue
            event = raw.get("event")
            timestamp = raw.get("timestamp")
            if not isinstance(event, str) or not isinstance(timestamp, str):
                continue
            events.append(
                TraceEvent(
                    line=line_number,
                    timestamp=timestamp,
                    event=event,
                    fields=dict(raw),
                )
            )
        return cls(events)

    def task_events(self, task_id: str) -> tuple[TraceEvent, ...]:
        """返回一个任务的所有事件，保留原始排序。"""
        return tuple(
            event for event in self.events if event.fields.get("task_id") == task_id
        )

    def replay(self) -> dict[str, dict[str, dict[str, list[TraceEvent]]]]:
        """按 session/task/turn 分组，用于只读执行回放。"""
        sessions: dict[str, dict[str, dict[str, list[TraceEvent]]]] = defaultdict(
            lambda: defaultdict(lambda: defaultdict(list))
        )
        for event in self.events:
            session = str(event.fields.get("session_id", "unknown"))
            task = str(event.fields.get("task_id", "unscoped"))
            turn = str(event.fields.get("turn_id", "unscoped"))
            sessions[session][task][turn].append(event)
        return {
            session: {task: dict(turns) for task, turns in tasks.items()}
            for session, tasks in sessions.items()
        }

    def failure_timeline(self) -> tuple[FailureTimelineItem, ...]:
        """返回失败、重试、审批拒绝和回滚事件，保留因果关联。"""
        timeline: list[FailureTimelineItem] = []
        for event in self.events:
            fields = event.fields
            is_tool_failure = event.event == "tool_end" and fields.get("ok") is False
            is_failure_event = event.event in {
                "model_error",
                "session_error",
                "runtime_terminated",
                "retry",
                "approval_decision",
                "rollback_start",
                "rollback_completed",
                "rollback_failed",
                "rollback_discarded",
            }
            denied = (
                event.event == "approval_decision" and fields.get("approved") is False
            )
            if not (is_tool_failure or is_failure_event or denied):
                continue
            causes = fields.get("caused_by_tool_ids", ())
            if not isinstance(causes, list):
                causes = ()
            timeline.append(
                FailureTimelineItem(
                    timestamp=event.timestamp,
                    event=event.event,
                    correlation=event.correlation,
                    tool=fields.get("tool")
                    if isinstance(fields.get("tool"), str)
                    else None,
                    error_type=(
                        fields.get("error_type")
                        if isinstance(fields.get("error_type"), str)
                        else None
                    ),
                    causes=tuple(item for item in causes if isinstance(item, str)),
                )
            )
        return tuple(timeline)


def format_trace_replay(replay: TraceReplay) -> str:
    """生成 CLI 友好的任务/轮次回放摘要。"""
    grouped = replay.replay()
    if not replay.events:
        return "Trace is empty."
    lines = [f"Trace events: {len(replay.events)}"]
    for session_id, tasks in grouped.items():
        lines.append(f"session {session_id}: {len(tasks)} task(s)")
        for task_id, turns in tasks.items():
            lines.append(f"  task {task_id}: {len(turns)} turn(s)")
    return "\n".join(lines)


def format_failure_timeline(replay: TraceReplay) -> str:
    """生成无需原始输入输出的失败时间线。"""
    items = replay.failure_timeline()
    if not items:
        return "No failures recorded."
    lines = []
    for item in items:
        detail = item.event
        if item.tool:
            detail += f" tool={item.tool}"
        if item.error_type:
            detail += f" error={item.error_type}"
        if item.causes:
            detail += f" caused_by={','.join(item.causes)}"
        correlation = " ".join(
            f"{key}={value}" for key, value in item.correlation.items()
        )
        lines.append(f"{item.timestamp} {detail} {correlation}".rstrip())
    return "\n".join(lines)
