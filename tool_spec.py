"""工具 schema 与 hook 元数据定义。"""

from __future__ import annotations

from collections.abc import Callable
from dataclasses import dataclass, field
from typing import Any

from errors import FatalError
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


@dataclass(frozen=True)
class SideEffectMetadata:
    """描述工具可能读写的参数和外部副作用。"""

    read_args: tuple[str, ...] = ()
    write_args: tuple[str, ...] = ()
    mutating: bool = False
    external: bool = False
    network: bool = False
    description: str = ""


Handler = Callable[[dict], str | ToolResult]


@dataclass
class Tool:
    """工具定义：schema、类别、hook 绑定与可选 handler。"""

    name: str
    description: str
    params: list[Param] = field(default_factory=list)
    input_schema: dict | None = None
    handler: Handler | None = None
    category: str = ""
    backend_key: str = BACKEND_BUILTIN
    parallel_safe: bool = False
    side_effects: SideEffectMetadata = field(default_factory=SideEffectMetadata)
    before_hooks: list[HookBinding] = field(default_factory=list)
    after_hooks: list[HookBinding] = field(default_factory=list)

    def schema(self) -> dict:
        """生成 Anthropic Messages API 兼容的工具 schema。"""
        if self.input_schema is not None:
            return {
                "name": self.name,
                "description": self.description,
                "input_schema": self.input_schema,
            }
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

    def validate_args(self, args: dict) -> dict:
        """校验工具参数，并补上声明的默认值。"""
        if not isinstance(args, dict):
            raise FatalError(
                f"tool {self.name} input must be an object",
                error_type="parameter_error",
            )
        if self.input_schema is not None:
            return _validate_schema(args, self.input_schema, f"{self.name}.input")

        validated = dict(args)
        for param in self.params:
            if param.name not in validated:
                if param.required:
                    raise FatalError(
                        f"missing required parameter: {param.name}",
                        error_type="parameter_error",
                    )
                if param.default is not None:
                    validated[param.name] = param.default
                continue
            if not _matches_type(validated[param.name], param.type):
                raise FatalError(
                    f"parameter {param.name} must be {param.type}",
                    error_type="parameter_error",
                )
        return validated


def _matches_type(value: Any, type_name: str | list[str]) -> bool:
    """判断 JSON 值是否符合工具 schema 的基础类型。"""
    if isinstance(type_name, list):
        return any(
            isinstance(member, str) and _matches_type(value, member)
            for member in type_name
        )
    if not isinstance(type_name, str):
        return False
    if type_name == "string":
        return isinstance(value, str)
    if type_name == "integer":
        return isinstance(value, int) and not isinstance(value, bool)
    if type_name == "number":
        return isinstance(value, (int, float)) and not isinstance(value, bool)
    if type_name == "boolean":
        return isinstance(value, bool)
    if type_name == "array":
        return isinstance(value, list)
    if type_name == "object":
        return isinstance(value, dict)
    if type_name == "null":
        return value is None
    return True


def _json_values_equal(left: Any, right: Any) -> bool:
    """按 JSON 值语义比较 enum 候选值。"""
    if isinstance(left, bool) or isinstance(right, bool):
        return isinstance(left, bool) and isinstance(right, bool) and left == right
    if left is None or right is None:
        return left is None and right is None
    if isinstance(left, (int, float)) and isinstance(right, (int, float)):
        return left == right
    if isinstance(left, str) or isinstance(right, str):
        return isinstance(left, str) and isinstance(right, str) and left == right
    if isinstance(left, list) or isinstance(right, list):
        return (
            isinstance(left, list)
            and isinstance(right, list)
            and len(left) == len(right)
            and all(_json_values_equal(a, b) for a, b in zip(left, right))
        )
    if isinstance(left, dict) or isinstance(right, dict):
        return (
            isinstance(left, dict)
            and isinstance(right, dict)
            and left.keys() == right.keys()
            and all(_json_values_equal(left[key], right[key]) for key in left)
        )
    return type(left) is type(right) and left == right


def _validate_schema(value: Any, schema: dict, path: str) -> Any:
    """递归校验 MCP 或内置工具使用的 JSON schema 子集。"""
    expected = schema.get("type")
    if expected and not _matches_type(value, expected):
        raise FatalError(
            f"parameter {path} must be {expected}",
            error_type="parameter_error",
        )
    if "enum" in schema:
        choices = schema["enum"]
        if not isinstance(choices, list) or not any(
            _json_values_equal(value, choice) for choice in choices
        ):
            raise FatalError(
                f"parameter {path} must be one of {choices}",
                error_type="parameter_error",
            )

    if isinstance(value, dict):
        result = dict(value)
        properties = schema.get("properties", {})
        for name in schema.get("required", []):
            if name not in result:
                raise FatalError(
                    f"missing required parameter: {path}.{name}",
                    error_type="parameter_error",
                )
        for name, child_schema in properties.items():
            if name not in result:
                if isinstance(child_schema, dict) and "default" in child_schema:
                    result[name] = child_schema["default"]
                continue
            result[name] = _validate_schema(
                result[name], child_schema, f"{path}.{name}"
            )
        if schema.get("additionalProperties") is False:
            unknown = sorted(set(result) - set(properties))
            if unknown:
                raise FatalError(
                    f"unknown parameter: {path}.{unknown[0]}",
                    error_type="parameter_error",
                )
        return result

    if isinstance(value, list) and isinstance(schema.get("items"), dict):
        return [
            _validate_schema(item, schema["items"], f"{path}[{idx}]")
            for idx, item in enumerate(value)
        ]
    return value
