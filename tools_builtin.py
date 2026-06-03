"""内置的文件和 shell 工具。"""

import glob as globlib
import os
import re
import subprocess

from theme import DIM, RESET


def read(args):
    """读取文件，并带上从 1 开始的行号。

    行号很重要，因为模型在解释或修改代码时，经常需要精确指到某一行。
    """
    lines = open(args["path"]).readlines()
    offset = args.get("offset", 0)
    limit = args.get("limit", len(lines))
    selected = lines[offset : offset + limit]
    return "".join(f"{offset + idx + 1:4}| {line}" for idx, line in enumerate(selected))


def write(args):
    """用给定内容覆盖写入文件。

    这是最直接的写入方式：模型给什么内容，我们就原样写到磁盘。
    """
    with open(args["path"], "w") as f:
        f.write(args["content"])
    return "ok"


def edit(args):
    """替换一个唯一字符串；如果要求，也可以替换全部匹配。

    我们更偏向字符串替换，而不是模糊 patch，因为它更容易推理，
    也更容易保持修改结果稳定可控。
    """
    text = open(args["path"]).read()
    old, new = args["old"], args["new"]
    if old not in text:
        return "error: old_string not found"
    count = text.count(old)
    if not args.get("all") and count > 1:
        return f"error: old_string appears {count} times, must be unique (use all=true)"
    replacement = text.replace(old, new) if args.get("all") else text.replace(old, new, 1)
    with open(args["path"], "w") as f:
        f.write(replacement)
    return "ok"


def glob(args):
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


def grep(args):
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


def bash(args):
    """执行 shell 命令，并把合并后的输出实时打印到终端。

    这是一个“逃生口”：凡是用 shell 做更顺手的事情，都可以走这里。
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


TOOLS = {
    "read": (
        "Read file with line numbers (file path, not directory)",
        {"path": "string", "offset": "number?", "limit": "number?"},
        read,
    ),
    "write": (
        "Write content to file",
        {"path": "string", "content": "string"},
        write,
    ),
    "edit": (
        "Replace old with new in file (old must be unique unless all=true)",
        {"path": "string", "old": "string", "new": "string", "all": "boolean?"},
        edit,
    ),
    "glob": (
        "Find files by pattern, sorted by mtime",
        {"pat": "string", "path": "string?"},
        glob,
    ),
    "grep": (
        "Search files for regex pattern",
        {"pat": "string", "path": "string?"},
        grep,
    ),
    "bash": (
        "Run shell command",
        {"cmd": "string"},
        bash,
    ),
}
