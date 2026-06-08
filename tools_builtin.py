"""内置的文件和 shell 工具。"""

from __future__ import annotations

import glob as globlib
import os
import re
import subprocess

from theme import DIM, RESET
from tool_types import Param, Tool, safe_read, safe_readlines, safe_write


def _read_handler(args: dict) -> str:
    """读取文件，并带上从 1 开始的行号。

    行号很重要，因为模型在解释或修改代码时，经常需要精确指到某一行。
    """
    lines = safe_readlines(args["path"])
    offset = args.get("offset", 0)
    limit = args.get("limit", len(lines))
    selected = lines[offset : offset + limit]
    return "".join(f"{offset + idx + 1:4}| {line}" for idx, line in enumerate(selected))


def _write_handler(args: dict) -> str:
    """用给定内容覆盖写入文件。

    这是最直接的写入方式：模型给什么内容，我们就原样写到磁盘。
    """
    safe_write(args["path"], args["content"])
    return "ok"


def _edit_handler(args: dict) -> str:
    """替换一个唯一字符串；如果要求，也可以替换全部匹配。

    我们更偏向字符串替换，而不是模糊 patch，因为它更容易推理，
    也更容易保持修改结果稳定可控。
    """
    text = safe_read(args["path"])
    old, new = args["old"], args["new"]
    if old not in text:
        return "error: old_string not found"
    count = text.count(old)
    if not args.get("all") and count > 1:
        return f"error: old_string appears {count} times, must be unique (use all=true)"
    replacement = text.replace(old, new) if args.get("all") else text.replace(old, new, 1)
    safe_write(args["path"], replacement)
    return "ok"


def _glob_handler(args: dict) -> str:
    """查找匹配的文件，并优先返回最近改过的。

    对 agent 来说，最近修改过的文件往往就是用户正在处理的文件。
    """
    pattern = (args.get("path", ".") + "/" + args["pat"]).replace("//", "/")
    files = globlib.glob(pattern, recursive=True)
    files = sorted(
        files,
        key=lambda f: os.path.getmtime(f) if os.path.isfile(f) else 0,
        reverse=True,
    )
    return "\n".join(files) or "none"


def _grep_handler(args: dict) -> str:
    """递归搜索文件，并限制输出长度，避免把上下文冲满。

    50 行上限能让搜索结果保持有用，同时不会把模型上下文挤爆。
    """
    pattern = re.compile(args["pat"])
    hits = []
    for filepath in globlib.glob(args.get("path", ".") + "/**", recursive=True):
        try:
            for line_num, line in enumerate(open(filepath), 1):
                if pattern.search(line):
                    hits.append(f"{filepath}:{line_num}:{line.rstrip()}")
        except Exception:
            # 忽略不可读文件和二进制 blob。
            pass
    return "\n".join(hits[:50]) or "none"


def _bash_handler(args: dict) -> str:
    """执行 shell 命令，并把合并后的输出实时打印到终端。

    这是一个"逃生口"：凡是用 shell 做更顺手的事情，都可以走这里。
    """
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


# 所有内置工具，统一用 Tool dataclass 定义。
# category 会在注册到 ToolRegistry 时自动推断。
BUILTIN_TOOLS: list[Tool] = [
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
    ),
    Tool(
        name="bash",
        description="Run shell command",
        params=[
            Param(name="cmd", type="string", description="Shell command to run"),
        ],
        handler=_bash_handler,
        category="shell",
    ),
]
