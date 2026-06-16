from __future__ import annotations

"""文件 I/O 帮助函数。"""

from errors import ToolError


def safe_read(path: str, *, binary: bool = False) -> str | bytes:
    """统一的文件读取，附带结构化错误。"""
    try:
        mode = "rb" if binary else "r"
        return open(path, mode).read()
    except FileNotFoundError:
        raise ToolError(f"file not found: {path}")
    except PermissionError:
        raise ToolError(f"permission denied: {path}")
    except IsADirectoryError:
        raise ToolError(f"is a directory: {path}")


def safe_readlines(path: str) -> list[str]:
    """统一读取文件行。"""
    try:
        return open(path).readlines()
    except FileNotFoundError:
        raise ToolError(f"file not found: {path}")
    except PermissionError:
        raise ToolError(f"permission denied: {path}")
    except IsADirectoryError:
        raise ToolError(f"is a directory: {path}")


def safe_write(path: str, content: str) -> None:
    """统一的文件写入。"""
    try:
        with open(path, "w") as f:
            f.write(content)
    except PermissionError:
        raise ToolError(f"permission denied: {path}")
    except IsADirectoryError:
        raise ToolError(f"is a directory: {path}")
