from __future__ import annotations

"""会话持久化：原子保存消息、计划和恢复元数据。"""

import hashlib
import json
import os
import tempfile
from collections.abc import Mapping
from dataclasses import dataclass, field

from errors import ToolError
from fs_utils import safe_read, safe_write
from planning import PlanState


@dataclass
class SessionState:
    """可恢复的会话状态。"""

    messages: list[dict] = field(default_factory=list)
    plan_state: PlanState = field(default_factory=PlanState)
    metadata: dict = field(default_factory=dict)

    def to_dict(self) -> dict:
        return {
            "messages": self.messages,
            "plan_state": self.plan_state.to_dict(),
            "metadata": self.metadata,
        }

    @classmethod
    def from_dict(cls, data: Mapping[str, object]) -> "SessionState":
        """严格恢复会话字段，并兼容缺失或显式 null 的旧字段。"""
        if not isinstance(data, Mapping):
            raise ValueError("session state must be an object")

        messages = _normalize_messages(data.get("messages"))
        plan_state = _normalize_plan_state(data.get("plan_state"))
        metadata = _normalize_metadata(data.get("metadata"))
        return cls(
            messages=messages,
            plan_state=plan_state,
            metadata=metadata,
        )


def _normalize_messages(value: object) -> list[dict]:
    """校验消息容器，保留 API 消息对象的额外字段。"""
    if value is None:
        return []
    if not isinstance(value, list):
        raise ValueError("session messages must be a list")

    messages: list[dict] = []
    for index, message in enumerate(value):
        if not isinstance(message, Mapping):
            raise ValueError(f"session message at index {index} must be an object")
        messages.append(dict(message))
    return messages


def _normalize_plan_state(value: object) -> PlanState:
    """校验并归一化计划状态，避免把坏结构交给 PlanState.from_dict。"""
    if value is None:
        return PlanState()
    if not isinstance(value, Mapping):
        raise ValueError("session plan_state must be an object")

    raw_steps = value.get("steps")
    if raw_steps is None:
        raw_steps = []
    if not isinstance(raw_steps, list):
        raise ValueError("session plan_state.steps must be a list")

    steps: list[dict[str, str]] = []
    for index, item in enumerate(raw_steps):
        if not isinstance(item, Mapping):
            raise ValueError(f"session plan step at index {index} must be an object")
        text = item.get("text")
        if not text:
            continue
        status = str(item.get("status", "pending"))
        if status not in {"pending", "active", "completed"}:
            status = "pending"
        steps.append({"text": str(text), "status": status})

    return PlanState.from_dict(
        {
            "status": value.get("status", "abandoned"),
            "steps": steps,
            "reason": value.get("reason", ""),
        }
    )


def _normalize_metadata(value: object) -> dict:
    """校验元数据对象并保留其 JSON 值。"""
    if value is None:
        return {}
    if not isinstance(value, Mapping):
        raise ValueError("session metadata must be an object")
    return dict(value)


class SessionStore:
    """使用临时文件 + replace 保存会话，避免崩溃留下半个 JSON。"""

    def __init__(self, path: str):
        self.path = os.path.realpath(os.path.abspath(os.path.expanduser(path)))

    @classmethod
    def from_env(cls, cwd: str) -> "SessionStore":
        configured = os.environ.get("NANOCODE_SESSION_FILE")
        if configured:
            return cls(configured)
        digest = hashlib.sha256(os.path.realpath(cwd).encode()).hexdigest()[:16]
        return cls(os.path.join("~/.nanocode/sessions", f"{digest}.json"))

    def load(self) -> SessionState | None:
        if not os.path.isfile(self.path):
            return None
        try:
            data = json.loads(safe_read(self.path))
        except (OSError, ToolError, ValueError, TypeError):
            return None
        if not isinstance(data, dict):
            return None
        try:
            return SessionState.from_dict(data)
        except (AttributeError, KeyError, TypeError, ValueError):
            return None

    def save(
        self,
        messages: list[dict],
        plan_state: PlanState,
        *,
        metadata: dict | None = None,
    ) -> None:
        os.makedirs(os.path.dirname(self.path), exist_ok=True)
        payload = SessionState(
            messages=messages,
            plan_state=plan_state,
            metadata=metadata or {},
        ).to_dict()
        fd, temp_path = tempfile.mkstemp(
            prefix=".nanocode-session-",
            suffix=".tmp",
            dir=os.path.dirname(self.path),
        )
        os.close(fd)
        try:
            safe_write(temp_path, json.dumps(payload, ensure_ascii=False, indent=2))
            os.replace(temp_path, self.path)
        finally:
            if os.path.exists(temp_path):
                os.unlink(temp_path)

    def clear(self) -> None:
        try:
            os.unlink(self.path)
        except FileNotFoundError:
            pass
