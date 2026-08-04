"""会话持久化：原子保存消息、计划和恢复元数据。"""

from __future__ import annotations

import hashlib
import json
import os
import tempfile
import time
import uuid
from collections.abc import Iterator, Mapping
from contextlib import contextmanager
from dataclasses import dataclass, field
from typing import Protocol

from errors import ToolError
from fs_utils import safe_read, safe_write
from planning import PlanState


class SessionCodec(Protocol):
    """会话落盘编码器；实现可提供认证加密。"""

    def encode(self, payload: str) -> str: ...

    def decode(self, payload: str) -> str: ...


class PlaintextSessionCodec:
    """默认明文编码；依赖私有文件权限保护。"""

    def encode(self, payload: str) -> str:
        return payload

    def decode(self, payload: str) -> str:
        return payload


class FernetSessionCodec:
    """使用可选 cryptography 依赖提供认证加密。"""

    def __init__(self, key: str) -> None:
        try:
            from cryptography.fernet import (  # pyright: ignore[reportMissingImports]
                Fernet,
            )
        except ImportError as err:
            raise RuntimeError(
                "encrypted sessions require 'nanocode[encryption]'"
            ) from err
        try:
            self._fernet = Fernet(key.encode())
        except (TypeError, ValueError) as err:
            raise ValueError("NANOCODE_SESSION_ENCRYPTION_KEY is invalid") from err

    def encode(self, payload: str) -> str:
        return self._fernet.encrypt(payload.encode()).decode()

    def decode(self, payload: str) -> str:
        try:
            return self._fernet.decrypt(payload.encode()).decode()
        except Exception as err:
            raise ValueError("encrypted session authentication failed") from err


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
    def from_dict(cls, data: Mapping[str, object]) -> SessionState:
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

    def __init__(
        self,
        path: str,
        *,
        max_age_seconds: float | None = None,
        codec: SessionCodec | None = None,
    ):
        self.path = os.path.realpath(os.path.abspath(os.path.expanduser(path)))
        self.max_age_seconds = max_age_seconds
        self.owner_id = uuid.uuid4().hex
        self._revision: str | None = None
        self.codec = codec or PlaintextSessionCodec()

    @classmethod
    def from_env(cls, cwd: str) -> SessionStore:
        configured = os.environ.get("NANOCODE_SESSION_FILE")
        max_age_days = _positive_float(os.environ.get("NANOCODE_SESSION_MAX_AGE_DAYS"))
        max_age_seconds = max_age_days * 86400 if max_age_days else None
        encryption_key = os.environ.get("NANOCODE_SESSION_ENCRYPTION_KEY")
        codec: SessionCodec = (
            FernetSessionCodec(encryption_key)
            if encryption_key
            else PlaintextSessionCodec()
        )
        if configured:
            return cls(configured, max_age_seconds=max_age_seconds, codec=codec)
        digest = hashlib.sha256(os.path.realpath(cwd).encode()).hexdigest()[:16]
        return cls(
            os.path.join("~/.nanocode/sessions", f"{digest}.json"),
            max_age_seconds=max_age_seconds,
            codec=codec,
        )

    def load(self) -> SessionState | None:
        if not os.path.isfile(self.path):
            self._revision = None
            return None
        if self.max_age_seconds is not None:
            try:
                if time.time() - os.path.getmtime(self.path) > self.max_age_seconds:
                    self.clear()
                    return None
            except OSError:
                return None
        try:
            raw = safe_read(self.path)
            data = json.loads(self.codec.decode(raw))
        except (OSError, ToolError, ValueError, TypeError):
            return None
        if not isinstance(data, dict):
            return None
        try:
            state = SessionState.from_dict(data)
        except (AttributeError, KeyError, TypeError, ValueError):
            return None
        self._revision = _payload_revision(raw)
        return state

    def save(
        self,
        messages: list[dict],
        plan_state: PlanState,
        *,
        metadata: dict | None = None,
    ) -> None:
        directory = os.path.dirname(self.path)
        os.makedirs(directory, mode=0o700, exist_ok=True)
        try:
            os.chmod(directory, 0o700)
        except OSError:
            pass
        with _exclusive_file_lock(f"{self.path}.lock"):
            self._save_locked(messages, plan_state, metadata=metadata)

    def _save_locked(
        self,
        messages: list[dict],
        plan_state: PlanState,
        *,
        metadata: dict | None,
    ) -> None:
        """持有跨进程锁时完成版本检查和原子替换。"""
        if os.path.isfile(self.path) and self._revision is not None:
            current = safe_read(self.path)
            if _payload_revision(current) != self._revision:
                raise SessionConflictError(
                    "session was modified by another nanocode process; restore before saving"
                )
        payload = SessionState(
            messages=messages,
            plan_state=plan_state,
            metadata=metadata or {},
        ).to_dict()
        serialized = self.codec.encode(
            json.dumps(payload, ensure_ascii=False, indent=2)
        )
        fd, temp_path = tempfile.mkstemp(
            prefix=".nanocode-session-",
            suffix=".tmp",
            dir=os.path.dirname(self.path),
        )
        os.chmod(temp_path, 0o600)
        os.close(fd)
        try:
            safe_write(temp_path, serialized)
            os.replace(temp_path, self.path)
            try:
                os.chmod(self.path, 0o600)
            except OSError:
                pass
            self._revision = _payload_revision(serialized)
        finally:
            if os.path.exists(temp_path):
                os.unlink(temp_path)

    def clear(self) -> None:
        try:
            os.unlink(self.path)
        except FileNotFoundError:
            pass
        self._revision = None


class SessionConflictError(RuntimeError):
    """表示另一个进程已更新同一工作区会话。"""


def _payload_revision(payload: str) -> str:
    """计算会话内容版本，用于发现并发覆盖。"""
    return hashlib.sha256(payload.encode()).hexdigest()


def _positive_float(value: str | None) -> float | None:
    """解析可选正数配置。"""
    if not value:
        return None
    try:
        parsed = float(value)
    except ValueError:
        return None
    return parsed if parsed > 0 else None


@contextmanager
def _exclusive_file_lock(path: str) -> Iterator[None]:
    """使用宿主文件锁串行化同一会话的写入。"""
    descriptor = os.open(path, os.O_CREAT | os.O_RDWR, 0o600)
    try:
        try:
            import fcntl
        except ImportError:
            fcntl = None
        if fcntl is not None:
            fcntl.flock(descriptor, fcntl.LOCK_EX)
        yield
    finally:
        if fcntl is not None:
            fcntl.flock(descriptor, fcntl.LOCK_UN)
        os.close(descriptor)
