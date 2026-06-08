from __future__ import annotations

"""工具系统的核心类型定义。

这里定义了工具注册、分发、执行所需的基础类型，
让整个工具链路有清晰的类型约束，而不是靠字符串解析。
"""

from dataclasses import dataclass, field
from typing import Callable, Protocol


class ToolError(Exception):
    """工具执行失败时抛出的异常。

    替代之前到处返回 'error: xxx' 字符串的做法，
    让错误处理更结构化，也更容易被上层分类和重试。
    """
    pass


# 工具类别，决定 hook 事件的路由
TOOL_CATEGORY_SHELL = "shell"
TOOL_CATEGORY_FILE = "file"
TOOL_CATEGORY_READ = "read"
TOOL_CATEGORY_MCP = "mcp"
TOOL_CATEGORY_SKILL = "skill"


@dataclass
class Param:
    """工具参数的类型定义。

    替代之前用 'string'/'number?'/'boolean?' 字符串表示参数的方式。
    这样 schema 生成和参数验证都能直接用结构化数据，不需要字符串解析。
    """
    name: str
    type: str  # "string", "integer", "boolean", "number", "array", "object"
    description: str = ""
    required: bool = True
    default: object = None


@dataclass
class Tool:
    """工具的统一定义。

    一个 Tool 包含了模型看到的所有信息（名字、描述、参数 schema），
    以及本地执行时的处理函数。category 字段决定了 hook 事件的路由。
    """
    name: str
    description: str
    params: list[Param] = field(default_factory=list)
    handler: Callable[[dict], str] | None = None
    category: str = ""  # 由注册时自动推断或手动指定

    def schema(self) -> dict:
        """生成 Anthropic Messages API 兼容的工具 schema。"""
        properties = {}
        required = []
        for param in self.params:
            properties[param.name] = {
                "type": param.type,
            }
            if param.description:
                properties[param.name]["description"] = param.description
            if param.required:
                required.append(param.name)
        return {
            "name": self.name,
            "description": self.description,
            "input_schema": {
                "type": "object",
                "properties": properties,
                "required": required,
            },
        }

    def invoke(self, args: dict) -> str:
        """执行工具处理函数，统一错误处理。"""
        if not self.handler:
            raise ToolError(f"tool {self.name} has no handler")
        return self.handler(args)


def safe_read(path: str, *, binary: bool = False) -> str | bytes:
    """统一的文件读取，附带结构化错误。

    之前 tools_builtin.py 里直接 open()，文件不存在就崩了。
    现在统一走这里，错误会变成 ToolError 让上层决定怎么处理。
    """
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
