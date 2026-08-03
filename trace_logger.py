"""JSONL 执行 trace，递归隐藏密钥和敏感环境变量。"""

from __future__ import annotations

import datetime as dt
import hashlib
import json
import os
import re
import threading
from typing import Any

from fs_utils import safe_append

_SECRET_KEY = re.compile(
    r"(?:api[_-]?key|token|secret|password|authorization|cookie|credential|private[_-]?key)",
    re.IGNORECASE,
)
_SECRET_VALUE = re.compile(r"(?:sk-[A-Za-z0-9_-]{8,}|Bearer\s+[A-Za-z0-9._-]+)")


class TraceLogger:
    """可选的 JSONL trace 写入器。"""

    def __init__(self, path: str | None):
        self.path = (
            os.path.realpath(os.path.abspath(os.path.expanduser(path)))
            if path
            else None
        )
        self._lock = threading.Lock()

    @classmethod
    def from_env(cls, cwd: str) -> TraceLogger:
        configured = os.environ.get("NANOCODE_TRACE_FILE")
        if configured:
            return cls(configured)
        if os.environ.get("NANOCODE_TRACE") != "1":
            return cls(None)
        digest = hashlib.sha256(os.path.realpath(cwd).encode()).hexdigest()[:16]
        return cls(os.path.join("~/.nanocode/traces", f"{digest}.jsonl"))

    @property
    def enabled(self) -> bool:
        return self.path is not None

    def record(self, event: str, **fields) -> None:
        if not self.path:
            return
        os.makedirs(os.path.dirname(self.path), exist_ok=True)
        payload = {
            "timestamp": dt.datetime.now(dt.timezone.utc).isoformat(),
            "event": event,
            **_redact(fields),
        }
        with self._lock:
            try:
                safe_append(self.path, json.dumps(payload, ensure_ascii=False) + "\n")
            except Exception:
                pass

    def close(self) -> None:
        """保留接口，JSONL 每次 record 已经原子追加。"""


def _redact(value: Any, *, key: str = "") -> Any:
    if _SECRET_KEY.search(key):
        return "[REDACTED]"
    if isinstance(value, dict):
        return {str(k): _redact(v, key=str(k)) for k, v in value.items()}
    if isinstance(value, list):
        return [_redact(item, key=key) for item in value]
    if isinstance(value, str):
        return _SECRET_VALUE.sub("[REDACTED]", value)
    return value
