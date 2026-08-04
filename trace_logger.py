"""JSONL 审计 trace：关联执行、脱敏载荷和有限保留。"""

from __future__ import annotations

import datetime as dt
import hashlib
import json
import os
import re
import threading
import uuid
from collections.abc import Mapping
from typing import Any

from fs_utils import safe_append

_SECRET_KEY = re.compile(
    r"(?:api[_-]?key|token|secret|password|authorization|cookie|credential|"
    r"private[_-]?key|client[_-]?secret|session(?:[_-]?id)?|bearer)",
    re.IGNORECASE,
)
_SECRET_VALUE = re.compile(
    r"(?:\bsk-[A-Za-z0-9_-]{8,}|\bBearer\s+[A-Za-z0-9._~+/=-]+|"
    r"\bgh[pousr]_[A-Za-z0-9_]{20,}|\bxox[baprs]-[A-Za-z0-9-]{10,}|"
    r"\bAKIA[0-9A-Z]{16}\b|-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END "
    r"[A-Z ]*PRIVATE KEY-----)",
    re.IGNORECASE | re.DOTALL,
)
_QUERY_SECRET = re.compile(
    r"([?&](?:api[_-]?key|access[_-]?token|token|secret|password|"
    r"authorization|signature)=)[^&#\s]+",
    re.IGNORECASE,
)
_ENV_SECRET = re.compile(
    r"\b([A-Za-z_][A-Za-z0-9_]*(?:TOKEN|SECRET|PASSWORD|API[_-]?KEY|"
    r"PRIVATE[_-]?KEY))=([^\s]+)",
    re.IGNORECASE,
)


def new_correlation_id(prefix: str) -> str:
    """生成不可从业务数据反推的审计关联 ID。"""
    return f"{prefix}_{uuid.uuid4().hex}"


def payload_summary(value: Any) -> dict[str, Any]:
    """返回可审计但不保留原文的载荷摘要。"""
    redacted = _redact(value)
    encoded = json.dumps(
        redacted,
        ensure_ascii=False,
        sort_keys=True,
        default=_json_fallback,
        separators=(",", ":"),
    ).encode("utf-8")
    summary: dict[str, Any] = {
        "sha256": hashlib.sha256(encoded).hexdigest(),
        "bytes": len(encoded),
        "type": type(value).__name__,
    }
    if isinstance(value, Mapping):
        summary["keys"] = sorted(str(key) for key in value)[:32]
        summary["key_count"] = len(value)
    elif isinstance(value, (list, tuple)):
        summary["item_count"] = len(value)
    return summary


def _json_fallback(value: object) -> str:
    return f"<{type(value).__name__}>"


class TraceLogger:
    """可选的 JSONL 审计日志写入器。"""

    def __init__(
        self,
        path: str | None,
        *,
        session_id: str | None = None,
        max_bytes: int = 5 * 1024 * 1024,
        retention: int = 5,
    ) -> None:
        self.path = (
            os.path.realpath(os.path.abspath(os.path.expanduser(path)))
            if path
            else None
        )
        self.session_id = session_id or new_correlation_id("session")
        self.max_bytes = max(0, max_bytes)
        self.retention = max(0, retention)
        self._lock = threading.Lock()
        self._tool_starts: dict[str, float] = {}
        self._task_starts: dict[str, float] = {}
        self._turn_starts: dict[str, float] = {}
        self._rollback_starts: dict[str, float] = {}

    @classmethod
    def from_env(cls, cwd: str, *, session_id: str | None = None) -> TraceLogger:
        configured = os.environ.get("NANOCODE_TRACE_FILE")
        if configured:
            path = configured
        elif os.environ.get("NANOCODE_TRACE") == "1":
            digest = hashlib.sha256(os.path.realpath(cwd).encode()).hexdigest()[:16]
            path = os.path.join("~/.nanocode/traces", f"{digest}.jsonl")
        else:
            path = None
        return cls(
            path,
            session_id=session_id,
            max_bytes=_env_int("NANOCODE_TRACE_MAX_BYTES", 5 * 1024 * 1024),
            retention=_env_int("NANOCODE_TRACE_RETENTION", 5),
        )

    @property
    def enabled(self) -> bool:
        return self.path is not None

    def task_start(self, user_input: object | None = None) -> str:
        """开始一个用户任务并返回任务 ID。"""
        task_id = new_correlation_id("task")
        with self._lock:
            self._task_starts[task_id] = _monotonic_ms()
        fields: dict[str, Any] = {"task_id": task_id}
        if user_input is not None:
            fields["input_summary"] = payload_summary(user_input)
        self.record("task_start", **fields)
        return task_id

    def task_end(self, task_id: str, *, completed: bool) -> None:
        """结束任务，保持结果和所属会话可查询。"""
        with self._lock:
            started = self._task_starts.pop(task_id, None)
        self.record(
            "task_end",
            task_id=task_id,
            completed=completed,
            duration_ms=_duration_ms(started),
        )

    def turn_start(self, task_id: str) -> str:
        """开始一次模型/工具循环。"""
        turn_id = new_correlation_id("turn")
        with self._lock:
            self._turn_starts[turn_id] = _monotonic_ms()
        self.record("turn_start", task_id=task_id, turn_id=turn_id)
        return turn_id

    def turn_end(self, task_id: str, turn_id: str, *, completed: bool) -> None:
        """记录一轮循环的终止状态。"""
        with self._lock:
            started = self._turn_starts.pop(turn_id, None)
        self.record(
            "turn_end",
            task_id=task_id,
            turn_id=turn_id,
            completed=completed,
            duration_ms=_duration_ms(started),
        )

    def tool_start(
        self,
        *,
        task_id: str | None,
        turn_id: str | None,
        tool: str,
        tool_use_id: str,
        input_value: object,
        batch_id: str | None = None,
    ) -> None:
        """记录工具开始和脱敏输入摘要。"""
        with self._lock:
            self._tool_starts[tool_use_id] = _monotonic_ms()
        self.record(
            "tool_start",
            task_id=task_id,
            turn_id=turn_id,
            batch_id=batch_id,
            tool=tool,
            tool_use_id=tool_use_id,
            input_summary=payload_summary(input_value),
        )

    def tool_end(
        self,
        *,
        task_id: str | None,
        turn_id: str | None,
        tool: str,
        tool_use_id: str,
        result: object,
        batch_id: str | None = None,
    ) -> None:
        """记录工具结束、耗时和脱敏输出摘要。"""
        with self._lock:
            started = self._tool_starts.pop(tool_use_id, None)
        fields = _tool_result_fields(result)
        self.record(
            "tool_end",
            task_id=task_id,
            turn_id=turn_id,
            batch_id=batch_id,
            tool=tool,
            tool_use_id=tool_use_id,
            duration_ms=_duration_ms(started),
            **fields,
        )

    def retry(
        self,
        *,
        tool: str,
        attempt: int,
        delay_sec: float,
        error: object,
        task_id: str | None = None,
        turn_id: str | None = None,
        tool_use_id: str | None = None,
        batch_id: str | None = None,
    ) -> None:
        """记录可重试失败，不保留异常原文。"""
        self.record(
            "retry",
            task_id=task_id,
            turn_id=turn_id,
            batch_id=batch_id,
            tool=tool,
            tool_use_id=tool_use_id,
            attempt=attempt,
            delay_ms=round(delay_sec * 1000),
            error_summary=payload_summary(str(error)),
        )

    def rollback(
        self,
        phase: str,
        *,
        task_id: str | None,
        turn_id: str | None,
        batch_id: str,
        caused_by_tool_ids: list[str],
        error: object | None = None,
    ) -> None:
        """记录批次回滚及其失败工具因果关系。"""
        fields: dict[str, Any] = {
            "task_id": task_id,
            "turn_id": turn_id,
            "batch_id": batch_id,
            "caused_by_tool_ids": list(caused_by_tool_ids),
        }
        if error is not None:
            fields["error_summary"] = payload_summary(str(error))
        if phase == "start":
            with self._lock:
                self._rollback_starts[batch_id] = _monotonic_ms()
        elif phase in {"completed", "failed", "discarded"}:
            with self._lock:
                started = self._rollback_starts.pop(batch_id, None)
            fields["duration_ms"] = _duration_ms(started)
        self.record(f"rollback_{phase}", **fields)

    def approval_requested(
        self,
        *,
        tool: str,
        input_value: object,
        task_id: str | None = None,
        turn_id: str | None = None,
        tool_use_id: str | None = None,
        approval_id: str | None = None,
    ) -> str:
        """供审批实现挂接的请求事件。"""
        approval_id = approval_id or new_correlation_id("approval")
        self.record(
            "approval_requested",
            task_id=task_id,
            turn_id=turn_id,
            tool=tool,
            tool_use_id=tool_use_id,
            approval_id=approval_id,
            input_summary=payload_summary(input_value),
        )
        return approval_id

    def approval_decision(
        self,
        approval_id: str,
        *,
        approved: bool,
        reason: object | None = None,
        task_id: str | None = None,
        turn_id: str | None = None,
        tool_use_id: str | None = None,
    ) -> None:
        """供审批实现挂接的决策事件。"""
        fields: dict[str, Any] = {
            "approval_id": approval_id,
            "approved": approved,
            "task_id": task_id,
            "turn_id": turn_id,
            "tool_use_id": tool_use_id,
        }
        if reason is not None:
            fields["reason_summary"] = payload_summary(str(reason))
        self.record("approval_decision", **fields)

    def record_approval_event(self, event: object) -> None:
        """接收 ApprovalPolicy 生命周期事件，保留其调用关联。"""
        phase = getattr(event, "phase", "")
        request = getattr(event, "request", None)
        context = getattr(event, "context", {})
        if not isinstance(context, Mapping) or request is None:
            return
        tool = getattr(request, "tool_name", "")
        args = getattr(request, "args", {})
        approval_id = getattr(event, "approval_id", "")
        if not isinstance(tool, str) or not isinstance(approval_id, str):
            return
        common = {
            "task_id": _string_or_none(context.get("task_id")),
            "turn_id": _string_or_none(context.get("turn_id")),
            "tool_use_id": _string_or_none(context.get("tool_use_id")),
        }
        if phase == "requested":
            self.approval_requested(
                tool=tool,
                input_value=args,
                approval_id=approval_id,
                **common,
            )
            return
        decision = getattr(event, "decision", None)
        allowed = bool(getattr(decision, "allowed", False))
        self.approval_decision(
            approval_id,
            approved=allowed,
            reason=getattr(decision, "reason", ""),
            **common,
        )

    def record(self, event: str, **fields: Any) -> None:
        """写入一条已脱敏的审计事件，日志失败不影响 agent。"""
        if not self.path:
            return
        payload = {
            "timestamp": dt.datetime.now(dt.timezone.utc).isoformat(),
            "event": str(event),
            "session_id": self.session_id,
            **_redact(fields),
        }
        encoded = json.dumps(payload, ensure_ascii=False, default=_json_fallback) + "\n"
        with self._lock:
            try:
                directory = os.path.dirname(self.path)
                os.makedirs(directory, mode=0o700, exist_ok=True)
                try:
                    os.chmod(directory, 0o700)
                except OSError:
                    pass
                self._rotate_if_needed(len(encoded.encode("utf-8")))
                safe_append(self.path, encoded)
                try:
                    os.chmod(self.path, 0o600)
                except OSError:
                    pass
            except Exception:
                pass

    def _rotate_if_needed(self, incoming_bytes: int) -> None:
        """在追加前进行简单编号轮转，避免 trace 无限增长。"""
        if not self.path or self.max_bytes <= 0:
            return
        try:
            current_bytes = os.path.getsize(self.path)
        except FileNotFoundError:
            return
        if current_bytes + incoming_bytes <= self.max_bytes:
            return
        if self.retention <= 0:
            os.unlink(self.path)
            return
        oldest = f"{self.path}.{self.retention}"
        if os.path.exists(oldest):
            os.unlink(oldest)
        for index in range(self.retention - 1, 0, -1):
            source = f"{self.path}.{index}"
            if os.path.exists(source):
                os.replace(source, f"{self.path}.{index + 1}")
        os.replace(self.path, f"{self.path}.1")

    def close(self) -> None:
        """保留接口，JSONL 每次 record 已经原子追加。"""


def _tool_result_fields(result: object) -> dict[str, Any]:
    """从 ToolResult 取允许进入 trace 的结构化状态。"""
    return {
        "ok": bool(getattr(result, "ok", False)),
        "error_type": getattr(result, "error_type", None),
        "retryable": bool(getattr(result, "retryable", False)),
        "output_summary": payload_summary(getattr(result, "content", "")),
        "metadata_summary": payload_summary(getattr(result, "metadata", {})),
    }


def _env_int(name: str, default: int) -> int:
    try:
        return int(os.environ.get(name, default))
    except (TypeError, ValueError):
        return default


def _string_or_none(value: object) -> str | None:
    return value if isinstance(value, str) else None


def _monotonic_ms() -> float:
    import time

    return time.monotonic() * 1000


def _duration_ms(started: float | None) -> int | None:
    if started is None:
        return None
    return max(0, round(_monotonic_ms() - started))


def _redact(value: Any, *, key: str = "") -> Any:
    """递归隐藏密钥、URL 参数、环境变量和值中的常见凭据。"""
    if _SECRET_KEY.search(key):
        return "[REDACTED]"
    if isinstance(value, Mapping):
        return {str(k): _redact(v, key=str(k)) for k, v in value.items()}
    if isinstance(value, (list, tuple, set)):
        return [_redact(item, key=key) for item in value]
    if isinstance(value, bytes):
        return {"sha256": hashlib.sha256(value).hexdigest(), "bytes": len(value)}
    if isinstance(value, str):
        value = _SECRET_VALUE.sub("[REDACTED]", value)
        value = _QUERY_SECRET.sub(r"\1[REDACTED]", value)
        return _ENV_SECRET.sub(r"\1=[REDACTED]", value)
    return value
