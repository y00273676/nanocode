from __future__ import annotations

"""工具 schema 与 hook 元数据定义。"""

from dataclasses import dataclass, field
from typing import Callable, Union

from result_types import ToolResult, normalize_handler_result

BACKEND_BUILTIN = "builtin"
BACKEND_SKILL = "skill"
BACKEND_MCP = "mcp"

TOOL_CATEGORY_SHELL = "shell"
TOOL_CATEGORY_FILE = "file"
TOOL_CATEGORY_READ = "read"
TOOL_CATEGORY_MCP = "mcp"
TOOL_CATEGORY_SKILL = "skill"


@dataclass
class HookBinding:
    """声明工具应触发的 hook 事件。"""

    event: str
    match_arg: str = ""
    match_literal: str = ""


@dataclass
class Param:
    """工具参数的类型定义。"""
    name: str
    type: str
    description: str = ""
    required: bool = True
    default: object = None


Handler = Callable[[dict], Union[str, ToolResult]]


@dataclass
class Tool:
    """工具定义：schema、类别、hook 绑定与可选 handler。"""
    name: str
    description: str
    params: list[Param] = field(default_factory=list)
    handler: Handler | None = None
    category: str = ""
    backend_key: str = BACKEND_BUILTIN
    before_hooks: list[HookBinding] = field(default_factory=list)
    after_hooks: list[HookBinding] = field(default_factory=list)

    def schema(self) -> dict:
        """生成 Anthropic Messages API 兼容的工具 schema。"""
        properties = {}
        required = []
        for param in self.params:
            properties[param.name] = {"type": param.type}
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

    def invoke(self, args: dict) -> ToolResult:
        """执行工具处理函数。"""
        from errors import ToolError

        if not self.handler:
            raise ToolError(f"tool {self.name} has no handler")
        return normalize_handler_result(self.handler(args))
