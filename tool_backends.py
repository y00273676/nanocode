from __future__ import annotations

"""可插拔工具执行后端。"""

from typing import Protocol

from config.normalize import NormalizedSkill
from mcp_manager import MCPManager
from result_types import ToolResult, normalize_handler_result
from skills import find_skill_matches, list_skills_text, load_skill_body
from tool_spec import BACKEND_BUILTIN, BACKEND_MCP, BACKEND_SKILL, Tool
from errors import FatalError


class ToolBackend(Protocol):
    def supports(self, tool: Tool) -> bool: ...
    def execute(self, tool: Tool, args: dict) -> ToolResult: ...


class BuiltinToolBackend:
    """内置工具后端。"""

    def __init__(self, tools: list[Tool]) -> None:
        self._handlers = {tool.name: tool.handler for tool in tools if tool.handler}

    def supports(self, tool: Tool) -> bool:
        return tool.backend_key == BACKEND_BUILTIN or tool.name in self._handlers

    def execute(self, tool: Tool, args: dict) -> ToolResult:
        handler = tool.handler or self._handlers.get(tool.name)
        if not handler:
            raise FatalError(
                f"no handler for tool {tool.name}",
                error_type="tool_error",
            )
        return normalize_handler_result(handler(args))


class SkillToolBackend:
    """skills 虚拟工具后端。"""

    def __init__(self, skills: list[NormalizedSkill]) -> None:
        self._skills = skills

    def supports(self, tool: Tool) -> bool:
        return tool.backend_key == BACKEND_SKILL

    def execute(self, tool: Tool, args: dict) -> ToolResult:
        if tool.name == "list_skills":
            return ToolResult.success(list_skills_text(self._skills))
        if tool.name == "load_skill":
            query = args.get("skill", "")
            matches = find_skill_matches(self._skills, query)
            if not matches:
                raise FatalError(
                    f"skill not found: {query}",
                    error_type="skill_not_found",
                    suggestion="Use list_skills to see available skills",
                )
            if len(matches) > 1:
                options = "\n".join(
                    f"- {skill.id} | {skill.name} [{skill.source}] — {skill.path}"
                    for skill in matches[:10]
                )
                raise FatalError(
                    f"skill query matched multiple skills:\n{options}",
                    error_type="skill_ambiguous",
                    suggestion="Provide a more specific skill name or id",
                )
            return ToolResult.success(load_skill_body(matches[0].path))
        raise FatalError(
            f"unknown skill tool {tool.name}",
            error_type="tool_error",
        )


class MCPToolBackend:
    """MCP 工具后端。"""

    def __init__(self, mcp: MCPManager) -> None:
        self._mcp = mcp

    def supports(self, tool: Tool) -> bool:
        return tool.backend_key == BACKEND_MCP

    def execute(self, tool: Tool, args: dict) -> ToolResult:
        call_result = getattr(self._mcp, "call_result", None)
        if call_result:
            return call_result(tool.name, args)
        return ToolResult.success(self._mcp.call(tool.name, args))
