"""内置的文件和 shell 工具。"""

from __future__ import annotations

import glob as globlib
import os
import re
import subprocess

from fs_utils import safe_read, safe_readlines, safe_write
from patch_utils import apply_unified_patch, unified_diff
from result_types import ToolResult
from snapshots import SnapshotRecorder, _BASELINE_MISSING
from theme import DIM, RESET
from tool_spec import BACKEND_BUILTIN, HookBinding, Param, Tool


def make_builtin_tools(store: SnapshotRecorder) -> list[Tool]:
    """根据注入的快照 store 构建内置工具列表。"""

    def _read_handler(args: dict) -> str:
        lines = safe_readlines(args["path"])
        offset = args.get("offset", 0)
        limit = args.get("limit", len(lines))
        selected = lines[offset : offset + limit]
        return "".join(f"{offset + idx + 1:4}| {line}" for idx, line in enumerate(selected))

    def _write_handler(args: dict) -> str:
        path = args["path"]
        store.record_file(path)
        safe_write(path, args["content"])
        return "ok"

    def _edit_handler(args: dict) -> ToolResult:
        path = args["path"]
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
        replacement = text.replace(old, new) if args.get("all") else text.replace(old, new, 1)
        safe_write(path, replacement)
        return ToolResult.success("ok")

    def _glob_handler(args: dict) -> str:
        pattern = (args.get("path", ".") + "/" + args["pat"]).replace("//", "/")
        files = globlib.glob(pattern, recursive=True)
        files = sorted(
            files,
            key=lambda f: os.path.getmtime(f) if os.path.isfile(f) else 0,
            reverse=True,
        )
        return "\n".join(files) or "none"

    def _grep_handler(args: dict) -> str:
        pattern = re.compile(args["pat"])
        hits = []
        for filepath in globlib.glob(args.get("path", ".") + "/**", recursive=True):
            try:
                for line_num, line in enumerate(open(filepath), 1):
                    if pattern.search(line):
                        hits.append(f"{filepath}:{line_num}:{line.rstrip()}")
            except Exception:
                pass
        return "\n".join(hits[:50]) or "none"

    def _bash_handler(args: dict) -> str:
        store.record_bash(args["cmd"])
        proc = subprocess.Popen(
            args["cmd"],
            shell=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
        )
        output_lines = []
        try:
            while True:
                line = proc.stdout.readline()
                if not line and proc.poll() is not None:
                    break
                if line:
                    print(f"  {DIM}│ {line.rstrip()}{RESET}", flush=True)
                    output_lines.append(line)
            proc.wait(timeout=30)
        except subprocess.TimeoutExpired:
            proc.kill()
            output_lines.append("\n(timed out after 30s)")
        return "".join(output_lines).strip() or "(empty)"

    def _undo_handler(_args: dict) -> ToolResult:
        return store.undo()

    def _diff_handler(args: dict) -> ToolResult:
        path = args["path"]
        baseline = store.baseline(path)
        if baseline is _BASELINE_MISSING:
            return ToolResult.fatal(
                "no_baseline",
                "no baseline for this file (no prior write/edit recorded)",
            )
        current = safe_read(path)
        return ToolResult.success(unified_diff(baseline, current, path))

    def _patch_handler(args: dict) -> str:
        path = args["path"]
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
                Param(name="offset", type="integer", description="Start line offset", required=False, default=0),
                Param(name="limit", type="integer", description="Max lines to read", required=False),
            ],
            handler=_read_handler,
            category="file",
            backend_key=BACKEND_BUILTIN,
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
                Param(name="all", type="boolean", description="Replace all occurrences", required=False, default=False),
            ],
            handler=_edit_handler,
            category="file",
            backend_key=BACKEND_BUILTIN,
            before_hooks=read_before,
            after_hooks=[HookBinding("after_edit")],
        ),
        Tool(
            name="glob",
            description="Find files by pattern, sorted by mtime",
            params=[
                Param(name="pat", type="string", description="Glob pattern"),
                Param(name="path", type="string", description="Base directory", required=False, default="."),
            ],
            handler=_glob_handler,
            category="file",
            backend_key=BACKEND_BUILTIN,
        ),
        Tool(
            name="grep",
            description="Search files for regex pattern",
            params=[
                Param(name="pat", type="string", description="Regex pattern"),
                Param(name="path", type="string", description="Base directory", required=False, default="."),
            ],
            handler=_grep_handler,
            category="file",
            backend_key=BACKEND_BUILTIN,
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
            before_hooks=[HookBinding("before_shell", match_arg="cmd")],
            after_hooks=[HookBinding("after_shell", match_arg="cmd")],
        ),
        Tool(
            name="undo",
            description="Revert the last write/edit/bash change batch",
            params=[],
            handler=_undo_handler,
            category="file",
            backend_key=BACKEND_BUILTIN,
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
            before_hooks=read_before,
            after_hooks=[HookBinding("after_edit")],
        ),
    ]


# 兼容旧导入；测试或脚本若未注入 store，会走全局默认 store。
def _default_builtin_tools() -> list[Tool]:
    from snapshots import get_store

    return make_builtin_tools(get_store())


BUILTIN_TOOLS: list[Tool] = _default_builtin_tools()
