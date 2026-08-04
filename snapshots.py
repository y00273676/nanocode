"""变更快照：支持 undo 和 diff 基线追踪。"""

from __future__ import annotations

import os
import threading
from typing import Protocol

from fs_utils import safe_read, safe_write
from result_types import ToolResult


class _BaselineMissing:
    pass


_BASELINE_MISSING = _BaselineMissing()


class SnapshotRecorder(Protocol):
    """快照记录抽象，供工具与 agent 循环注入。"""

    def begin_batch(self) -> None: ...
    def commit_batch(self) -> None: ...
    def discard_batch(self) -> None: ...
    def rollback_batch(self) -> None: ...
    def record_file(self, path: str) -> None: ...
    def record_bash(self, cmd: str) -> None: ...
    def undo(self) -> ToolResult: ...
    def baseline(self, path: str) -> str | None | _BaselineMissing: ...
    def clear(self) -> None: ...


class SnapshotStore:
    """内存快照栈，生命周期与对话一致。"""

    def __init__(self) -> None:
        self._stack: list[dict] = []
        self._pending_files: dict[str, str | None] | None = None
        self._baselines: dict[str, str | None] = {}
        self._lock = threading.Lock()

    def clear(self) -> None:
        with self._lock:
            self._stack.clear()
            self._pending_files = None
            self._baselines.clear()

    def begin_batch(self) -> None:
        with self._lock:
            self._pending_files = {}

    def discard_batch(self) -> None:
        with self._lock:
            self._pending_files = None

    def rollback_batch(self) -> None:
        """恢复当前 batch 已记录的文件，并丢弃这批快照。"""
        with self._lock:
            files = dict(self._pending_files or {})
            self._pending_files = None
        try:
            self._restore_files(files)
        except Exception:
            # 回滚本身失败时保留快照，调用方修复底层问题后可以重试。
            with self._lock:
                self._pending_files = files
            raise

    def commit_batch(self) -> None:
        with self._lock:
            if not self._pending_files:
                self._pending_files = None
                return
            entry = {
                "files": dict(self._pending_files or {}),
            }
            self._stack.append(entry)
            for path, content in entry["files"].items():
                self._baselines[path] = content
            self._pending_files = None

    def record_file(self, path: str) -> None:
        abs_path = os.path.abspath(path)
        with self._lock:
            if self._pending_files is None:
                self._pending_files = {}
            if abs_path in self._pending_files:
                return
            if os.path.isfile(abs_path):
                self._pending_files[abs_path] = safe_read(abs_path)
            else:
                self._pending_files[abs_path] = None

    def record_bash(self, cmd: str) -> None:
        """shell 副作用不可安全推断，因此不创建误导性的快照。"""

    def undo(self) -> ToolResult:
        with self._lock:
            if not self._stack:
                return ToolResult.fatal("nothing_to_undo", "nothing to undo")

            entry = self._stack[-1]
            try:
                restored = self._restore_files(entry.get("files", {}))
            except Exception as exc:
                return ToolResult(
                    ok=False,
                    content=f"failed to restore undo snapshot: {exc}",
                    error_type="undo_failed",
                    retryable=True,
                    suggestion="Fix the restore error and retry undo",
                )

            self._stack.pop()
            for path, content in entry.get("files", {}).items():
                self._baselines[path] = content

        if not restored:
            return ToolResult.success("ok")
        return ToolResult.success("ok: restored " + ", ".join(restored))

    def _restore_files(self, files: dict[str, str | None]) -> list[str]:
        """恢复一组文件快照，返回实际恢复的路径。"""
        restored: list[str] = []
        for path, content in files.items():
            if content is None:
                if os.path.isfile(path):
                    os.remove(path)
                    restored.append(f"removed {path}")
            else:
                safe_write(path, content)
                restored.append(path)
        return restored

    def baseline(self, path: str) -> str | None | _BaselineMissing:
        abs_path = os.path.abspath(path)
        with self._lock:
            if abs_path not in self._baselines:
                return _BASELINE_MISSING
            return self._baselines[abs_path]


_store: SnapshotStore | None = None


def get_store() -> SnapshotStore:
    """兼容层：新代码应通过依赖注入获取 store。"""
    global _store
    if _store is None:
        _store = SnapshotStore()
    return _store


def set_store(store: SnapshotStore) -> None:
    global _store
    _store = store
