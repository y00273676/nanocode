from __future__ import annotations

"""变更快照：支持 undo 和 diff 基线追踪。"""

import os
import subprocess
import threading
from typing import Protocol

from result_types import ToolResult


class SnapshotRecorder(Protocol):
    """快照记录抽象，供工具与 agent 循环注入。"""

    def begin_batch(self) -> None: ...
    def commit_batch(self) -> None: ...
    def discard_batch(self) -> None: ...
    def record_file(self, path: str) -> None: ...
    def record_bash(self, cmd: str) -> None: ...
    def undo(self) -> ToolResult: ...
    def baseline(self, path: str): ...
    def clear(self) -> None: ...


class SnapshotStore:
    """内存快照栈，生命周期与对话一致。"""

    def __init__(self) -> None:
        self._stack: list[dict] = []
        self._pending_files: dict[str, str | None] | None = None
        self._pending_git_stash = False
        self._baselines: dict[str, str | None] = {}
        self._lock = threading.Lock()

    def clear(self) -> None:
        with self._lock:
            self._stack.clear()
            self._pending_files = None
            self._pending_git_stash = False
            self._baselines.clear()

    def begin_batch(self) -> None:
        with self._lock:
            self._pending_files = {}
            self._pending_git_stash = False

    def discard_batch(self) -> None:
        with self._lock:
            self._pending_files = None
            self._pending_git_stash = False

    def commit_batch(self) -> None:
        with self._lock:
            if not self._pending_files and not self._pending_git_stash:
                self._pending_files = None
                return
            entry = {
                "files": dict(self._pending_files or {}),
                "git_stash": self._pending_git_stash,
            }
            self._stack.append(entry)
            for path, content in entry["files"].items():
                self._baselines[path] = content
            self._pending_files = None
            self._pending_git_stash = False

    def record_file(self, path: str) -> None:
        abs_path = os.path.abspath(path)
        with self._lock:
            if self._pending_files is None:
                self._pending_files = {}
            if abs_path in self._pending_files:
                return
            if os.path.isfile(abs_path):
                with open(abs_path, encoding="utf-8", errors="replace") as f:
                    self._pending_files[abs_path] = f.read()
            else:
                self._pending_files[abs_path] = None

    def record_bash(self, cmd: str) -> None:
        with self._lock:
            if self._pending_files is None:
                self._pending_files = {}
        if _git_available():
            result = subprocess.run(
                ["git", "stash", "push", "-u", "-m", "nanocode-undo"],
                capture_output=True,
                text=True,
            )
            if result.returncode == 0:
                with self._lock:
                    self._pending_git_stash = True

    def undo(self) -> ToolResult:
        with self._lock:
            if not self._stack:
                return ToolResult.fatal("nothing_to_undo", "nothing to undo")
            entry = self._stack.pop()

        if entry.get("git_stash"):
            result = subprocess.run(["git", "stash", "pop"], capture_output=True, text=True)
            if result.returncode != 0:
                msg = result.stderr.strip() or result.stdout.strip()
                return ToolResult.fatal("git_undo_failed", f"git stash pop failed: {msg}")

        restored: list[str] = []
        for path, content in entry.get("files", {}).items():
            if content is None:
                if os.path.isfile(path):
                    os.remove(path)
                    restored.append(f"removed {path}")
            else:
                with open(path, "w", encoding="utf-8") as f:
                    f.write(content)
                restored.append(path)
            with self._lock:
                self._baselines[path] = content

        if not restored and entry.get("git_stash"):
            return ToolResult.success("ok: restored git stash")
        if not restored:
            return ToolResult.success("ok")
        return ToolResult.success("ok: restored " + ", ".join(restored))

    def baseline(self, path: str) -> str | None | _BaselineMissing:
        abs_path = os.path.abspath(path)
        with self._lock:
            if abs_path not in self._baselines:
                return _BASELINE_MISSING
            return self._baselines[abs_path]


class _BaselineMissing:
    pass


_BASELINE_MISSING = _BaselineMissing()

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


def _git_available() -> bool:
    return subprocess.run(["git", "rev-parse", "--git-dir"], capture_output=True).returncode == 0
