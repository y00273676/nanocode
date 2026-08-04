"""内置的文件和 shell 工具。"""

from __future__ import annotations

import glob as globlib
import os
import re
import signal
import subprocess
import tempfile
import time

from fs_utils import safe_read, safe_readlines, safe_write
from patch_utils import apply_unified_patch, unified_diff
from result_types import ToolResult
from runtime_control import CancellationToken
from sandbox import SandboxPolicy, SandboxViolation
from snapshots import _BASELINE_MISSING, SnapshotRecorder
from theme import DIM, RESET
from tool_spec import BACKEND_BUILTIN, HookBinding, Param, SideEffectMetadata, Tool

BASH_TIMEOUT_SECONDS = 30
MAX_BASH_OUTPUT_CHARS = 100_000


def make_builtin_tools(
    store: SnapshotRecorder,
    sandbox: SandboxPolicy | None = None,
    cancellation: CancellationToken | None = None,
) -> list[Tool]:
    """根据注入的快照 store 构建内置工具列表。"""

    def _path(path: str, *, write: bool = False) -> str:
        return sandbox.resolve_path(path, write=write) if sandbox else path

    def _glob_pattern(base: str, pattern: str) -> str:
        if sandbox:
            return sandbox.resolve_glob_pattern(base, pattern)
        return (base + "/" + pattern).replace("//", "/")

    def _allowed_matches(files: list[str]) -> list[str]:
        if not sandbox:
            return files
        result = []
        for filepath in files:
            try:
                result.append(sandbox.resolve_path(filepath))
            except SandboxViolation:
                # 符号链接可能把 glob 命中带到工作区外，直接隐藏该结果。
                continue
        return result

    def _read_handler(args: dict) -> str:
        lines = safe_readlines(_path(args["path"]))
        offset = args.get("offset", 0)
        limit = args.get("limit", len(lines))
        selected = lines[offset : offset + limit]
        return "".join(
            f"{offset + idx + 1:4}| {line}" for idx, line in enumerate(selected)
        )

    def _write_handler(args: dict) -> str:
        path = _path(args["path"], write=True)
        store.record_file(path)
        safe_write(path, args["content"])
        return "ok"

    def _edit_handler(args: dict) -> ToolResult:
        path = _path(args["path"], write=True)
        text = safe_read(path)
        old, new = args["old"], args["new"]
        if old not in text:
            return ToolResult.fatal("edit_failed", "old_string not found")
        count = text.count(old)
        if not args.get("all") and count > 1:
            return ToolResult.fatal(
                "edit_failed",
                f"old_string appears {count} times, must be unique (use all=true)",
            )
        store.record_file(path)
        replacement = (
            text.replace(old, new) if args.get("all") else text.replace(old, new, 1)
        )
        safe_write(path, replacement)
        return ToolResult.success("ok")

    def _glob_handler(args: dict) -> str:
        pattern = _glob_pattern(args.get("path", "."), args["pat"])
        files = _allowed_matches(globlib.glob(pattern, recursive=True))
        files = sorted(
            files,
            key=lambda f: os.path.getmtime(f) if os.path.isfile(f) else 0,
            reverse=True,
        )
        return "\n".join(files) or "none"

    def _grep_handler(args: dict) -> str:
        pattern = re.compile(args["pat"])
        hits = []
        search_pattern = _glob_pattern(args.get("path", "."), "**")
        for filepath in _allowed_matches(globlib.glob(search_pattern, recursive=True)):
            try:
                for line_num, line in enumerate(safe_readlines(filepath), 1):
                    if pattern.search(line):
                        hits.append(f"{filepath}:{line_num}:{line.rstrip()}")
            except Exception:
                pass
        return "\n".join(hits[:50]) or "none"

    def _bash_handler(args: dict) -> ToolResult:
        command = args["cmd"]
        if sandbox:
            sandbox.check_command(command)
        store.record_bash(command)
        timed_out = False
        cancelled = False
        timeout = sandbox.command_timeout if sandbox else BASH_TIMEOUT_SECONDS
        max_output_chars = (
            sandbox.max_output_chars if sandbox else MAX_BASH_OUTPUT_CHARS
        )
        with tempfile.TemporaryFile(mode="w+t", encoding="utf-8") as output_file:
            popen_kwargs = {
                "shell": True,
                "stdout": output_file,
                "stderr": subprocess.STDOUT,
                "text": True,
            }
            if sandbox is not None:
                popen_kwargs.update(sandbox.child_process_kwargs())
                wrapped_command = sandbox.wrap_os_command(
                    ["/bin/sh", "-lc", command],
                    cwd=popen_kwargs.get("cwd", sandbox.workspace_root),
                    env=popen_kwargs.get("env", dict(os.environ)),
                )
                if wrapped_command:
                    command = wrapped_command
                    popen_kwargs["shell"] = False
                    popen_kwargs.setdefault("cwd", sandbox.workspace_root)
                else:
                    popen_kwargs.setdefault("start_new_session", True)
            else:
                popen_kwargs["start_new_session"] = True
            proc = subprocess.Popen(
                command,
                **popen_kwargs,
            )
            if cancellation:
                cancellation.register_process(proc)
            try:
                deadline = time.monotonic() + timeout
                while proc.poll() is None:
                    if cancellation and cancellation.cancelled:
                        cancelled = True
                        cancellation.cancel()
                        break
                    remaining = deadline - time.monotonic()
                    if remaining <= 0:
                        timed_out = True
                        break
                    try:
                        proc.wait(timeout=min(remaining, 0.1))
                    except subprocess.TimeoutExpired:
                        continue
                if proc.poll() is None:
                    if os.name == "posix":
                        try:
                            os.killpg(proc.pid, signal.SIGKILL)
                        except ProcessLookupError:
                            pass
                    else:
                        proc.kill()
                    proc.wait()
            except KeyboardInterrupt:
                if cancellation:
                    cancellation.cancel()
                raise
            finally:
                if cancellation:
                    cancellation.unregister_process(proc)

            if cancellation and cancellation.cancelled:
                cancelled = True

            output_file.seek(0)
            output = output_file.read(max_output_chars + 1)

        truncated = len(output) > max_output_chars
        output = output[:max_output_chars]
        for line in output.splitlines():
            print(f"  {DIM}│ {line}{RESET}", flush=True)
        if truncated:
            output += f"\n(output truncated after {max_output_chars} characters)"
        if cancelled:
            output += "\n(cancelled)"
        elif timed_out:
            output += f"\n(timed out after {timeout}s)"
        elif proc.returncode:
            output += f"\n(exit code {proc.returncode})"
        output = output.strip() or "(empty)"
        metadata = {
            "exit_code": proc.returncode,
            "timed_out": timed_out,
            "cancelled": cancelled,
            "truncated": truncated,
            "output_chars": len(output),
        }
        if sandbox:
            metadata["os_isolation"] = sandbox.os_isolation_status
        if cancelled:
            return ToolResult.fatal(
                "cancelled",
                output,
                suggestion="Start a new task when ready.",
                metadata=metadata,
            )
        if timed_out:
            return ToolResult.fatal(
                "command_timeout",
                output,
                metadata=metadata,
            )
        if proc.returncode:
            return ToolResult.fatal(
                "command_failed",
                output,
                metadata=metadata,
            )
        return ToolResult.success(output, metadata=metadata)

    def _undo_handler(_args: dict) -> ToolResult:
        return store.undo()

    def _diff_handler(args: dict) -> ToolResult:
        path = _path(args["path"])
        baseline = store.baseline(path)
        if baseline is _BASELINE_MISSING:
            return ToolResult.fatal(
                "no_baseline",
                "no baseline for this file (no prior write/edit recorded)",
            )
        assert baseline is None or isinstance(baseline, str)
        current = safe_read(path)
        return ToolResult.success(unified_diff(baseline, current, path))

    def _patch_handler(args: dict) -> str:
        path = _path(args["path"], write=True)
        text = safe_read(path)
        store.record_file(path)
        patched = apply_unified_patch(text, args["hunks"])
        safe_write(path, patched)
        return "ok"

    read_before = [HookBinding("before_read", match_literal="Read")]

    return [
        Tool(
            name="read",
            description="Read file with line numbers (file path, not directory)",
            params=[
                Param(name="path", type="string", description="File path to read"),
                Param(
                    name="offset",
                    type="integer",
                    description="Start line offset",
                    required=False,
                    default=0,
                ),
                Param(
                    name="limit",
                    type="integer",
                    description="Max lines to read",
                    required=False,
                ),
            ],
            handler=_read_handler,
            category="file",
            backend_key=BACKEND_BUILTIN,
            parallel_safe=True,
            side_effects=SideEffectMetadata(read_args=("path",)),
            before_hooks=read_before,
        ),
        Tool(
            name="write",
            description="Write content to file",
            params=[
                Param(name="path", type="string", description="File path to write"),
                Param(name="content", type="string", description="Content to write"),
            ],
            handler=_write_handler,
            category="file",
            backend_key=BACKEND_BUILTIN,
            side_effects=SideEffectMetadata(write_args=("path",)),
            before_hooks=read_before,
            after_hooks=[HookBinding("after_edit")],
        ),
        Tool(
            name="edit",
            description="Replace old with new in file (old must be unique unless all=true)",
            params=[
                Param(name="path", type="string", description="File path to edit"),
                Param(name="old", type="string", description="Text to replace"),
                Param(name="new", type="string", description="Replacement text"),
                Param(
                    name="all",
                    type="boolean",
                    description="Replace all occurrences",
                    required=False,
                    default=False,
                ),
            ],
            handler=_edit_handler,
            category="file",
            backend_key=BACKEND_BUILTIN,
            side_effects=SideEffectMetadata(read_args=("path",), write_args=("path",)),
            before_hooks=read_before,
            after_hooks=[HookBinding("after_edit")],
        ),
        Tool(
            name="glob",
            description="Find files by pattern, sorted by mtime",
            params=[
                Param(name="pat", type="string", description="Glob pattern"),
                Param(
                    name="path",
                    type="string",
                    description="Base directory",
                    required=False,
                    default=".",
                ),
            ],
            handler=_glob_handler,
            category="file",
            backend_key=BACKEND_BUILTIN,
            parallel_safe=True,
            side_effects=SideEffectMetadata(read_args=("path",)),
        ),
        Tool(
            name="grep",
            description="Search files for regex pattern",
            params=[
                Param(name="pat", type="string", description="Regex pattern"),
                Param(
                    name="path",
                    type="string",
                    description="Base directory",
                    required=False,
                    default=".",
                ),
            ],
            handler=_grep_handler,
            category="file",
            backend_key=BACKEND_BUILTIN,
            parallel_safe=True,
            side_effects=SideEffectMetadata(read_args=("path",)),
        ),
        Tool(
            name="bash",
            description="Run shell command",
            params=[
                Param(name="cmd", type="string", description="Shell command to run"),
            ],
            handler=_bash_handler,
            category="shell",
            backend_key=BACKEND_BUILTIN,
            side_effects=SideEffectMetadata(
                external=True, description="Runs a local shell command"
            ),
            before_hooks=[HookBinding("before_shell", match_arg="cmd")],
            after_hooks=[HookBinding("after_shell", match_arg="cmd")],
        ),
        Tool(
            name="undo",
            description="Revert the last write/edit/patch change batch",
            params=[],
            handler=_undo_handler,
            category="file",
            backend_key=BACKEND_BUILTIN,
            side_effects=SideEffectMetadata(
                mutating=True, description="Restores recorded files"
            ),
        ),
        Tool(
            name="diff",
            description="Show unified diff since last write/edit on this file",
            params=[
                Param(name="path", type="string", description="File path"),
            ],
            handler=_diff_handler,
            category="file",
            backend_key=BACKEND_BUILTIN,
            parallel_safe=True,
            side_effects=SideEffectMetadata(read_args=("path",)),
        ),
        Tool(
            name="patch",
            description="Apply unified diff hunks to a file",
            params=[
                Param(name="path", type="string", description="File path"),
                Param(name="hunks", type="string", description="Unified diff hunks"),
            ],
            handler=_patch_handler,
            category="file",
            backend_key=BACKEND_BUILTIN,
            side_effects=SideEffectMetadata(read_args=("path",), write_args=("path",)),
            before_hooks=read_before,
            after_hooks=[HookBinding("after_edit")],
        ),
    ]


# 兼容旧导入；测试或脚本若未注入 store，会走全局默认 store。
def _default_builtin_tools() -> list[Tool]:
    from snapshots import get_store

    return make_builtin_tools(get_store())


BUILTIN_TOOLS: list[Tool] = _default_builtin_tools()
