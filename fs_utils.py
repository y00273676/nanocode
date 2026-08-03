"""文件 I/O 帮助函数。"""

from __future__ import annotations

from typing import Literal, overload

from errors import ToolError


@overload
def safe_read(path: str, *, binary: Literal[False] = False) -> str: ...


@overload
def safe_read(path: str, *, binary: Literal[True]) -> bytes: ...


def safe_read(path: str, *, binary: bool = False) -> str | bytes:
    """统一的文件读取，附带结构化错误。"""
    try:
        mode = "rb" if binary else "r"
        with open(path, mode) as file:
            return file.read()
    except FileNotFoundError:
        raise ToolError(f"file not found: {path}", error_type="not_found")
    except PermissionError:
        raise ToolError(f"permission denied: {path}", error_type="permission_denied")
    except IsADirectoryError:
        raise ToolError(f"is a directory: {path}", error_type="invalid_path")


def safe_readlines(path: str) -> list[str]:
    """统一读取文件行。"""
    try:
        with open(path) as file:
            return file.readlines()
    except FileNotFoundError:
        raise ToolError(f"file not found: {path}", error_type="not_found")
    except PermissionError:
        raise ToolError(f"permission denied: {path}", error_type="permission_denied")
    except IsADirectoryError:
        raise ToolError(f"is a directory: {path}", error_type="invalid_path")


def safe_write(path: str, content: str) -> None:
    """统一的文件写入。"""
    try:
        with open(path, "w", encoding="utf-8") as f:
            f.write(content)
    except PermissionError:
        raise ToolError(f"permission denied: {path}", error_type="permission_denied")
    except IsADirectoryError:
        raise ToolError(f"is a directory: {path}", error_type="invalid_path")


def safe_append(path: str, content: str) -> None:
    """安全追加文本，用于不会覆盖旧记录的 trace 日志。"""
    try:
        with open(path, "a", encoding="utf-8") as file:
            file.write(content)
    except PermissionError:
        raise ToolError(f"permission denied: {path}", error_type="permission_denied")
    except IsADirectoryError:
        raise ToolError(f"is a directory: {path}", error_type="invalid_path")
