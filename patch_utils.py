from __future__ import annotations

"""Unified diff 应用。"""

import re

from tool_types import ToolError


def apply_unified_patch(content: str, patch: str) -> str:
    """把 unified diff hunks 应用到文件内容。"""
    patch = patch.strip("\n")
    if not patch.strip():
        raise ToolError("empty patch")

    trailing_newline = content.endswith("\n") or not content
    lines = _split_lines(content)
    diff_lines = patch.splitlines()
    out: list[str] = []
    src_idx = 0
    i = 0

    while i < len(diff_lines):
        line = diff_lines[i]
        if not line.startswith("@@"):
            i += 1
            continue

        match = re.match(r"@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@", line)
        if not match:
            raise ToolError(f"invalid hunk header: {line}")

        old_start = int(match.group(1))
        hunk_start = old_start - 1
        out.extend(lines[src_idx:hunk_start])
        src_idx = hunk_start
        i += 1

        while i < len(diff_lines) and not diff_lines[i].startswith("@@"):
            hline = diff_lines[i]
            if hline.startswith("\\"):
                i += 1
                continue
            if not hline:
                i += 1
                continue
            tag = hline[0]
            text = hline[1:] if len(hline) > 1 else ""
            if tag == " ":
                if src_idx >= len(lines) or lines[src_idx] != text:
                    raise ToolError(f"context mismatch at line {src_idx + 1}")
                out.append(lines[src_idx])
                src_idx += 1
            elif tag == "-":
                if src_idx >= len(lines) or lines[src_idx] != text:
                    raise ToolError(f"delete mismatch at line {src_idx + 1}")
                src_idx += 1
            elif tag == "+":
                out.append(text)
            else:
                raise ToolError(f"invalid hunk line: {hline}")
            i += 1

    out.extend(lines[src_idx:])
    return _join_lines(out, trailing_newline=trailing_newline)


def unified_diff(before: str | None, after: str, path: str) -> str:
    """生成单文件 unified diff。"""
    import difflib

    before_lines = _split_lines(before or "")
    after_lines = _split_lines(after)
    diff = difflib.unified_diff(
        before_lines,
        after_lines,
        fromfile=f"a/{path}",
        tofile=f"b/{path}",
        lineterm="",
    )
    return "\n".join(diff) or "(no changes)"


def _split_lines(text: str) -> list[str]:
    if not text:
        return []
    if text.endswith("\n"):
        return text[:-1].split("\n")
    return text.split("\n")


def _join_lines(lines: list[str], *, trailing_newline: bool = True) -> str:
    if not lines:
        return "\n" if trailing_newline and not lines else ""
    result = "\n".join(lines)
    if trailing_newline:
        result += "\n"
    return result
