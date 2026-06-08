from __future__ import annotations

"""统一工具注册表：内置工具 + MCP 工具 + skills 工具。"""

from hooks import HookRunner
from mcp_manager import MCPManager
from config.normalize import NormalizedSkill
from skills import find_skill_matches, list_skills_text, load_skill_body
from tool_types import Param, Tool, ToolError
from tools_builtin import BUILTIN_TOOLS


# skills 相关的虚拟工具：它们不是真正的可执行代码，
# 但被做成工具后模型就能在合适的时机主动发现并加载 skill。
_SKILL_TOOLS: list[Tool] = [
    Tool(
        name="list_skills",
        description="List available skills with ids, names, sources, and descriptions",
        params=[],
        category="skill",
    ),
    Tool(
        name="load_skill",
        description="Load the full body of a relevant skill by id, name, or path",
        params=[
            Param(name="skill", type="string", description="Skill id, name, or path"),
        ],
        category="skill",
    ),
]


class ToolRegistry:
    """所有工具的统一注册和分发。

    之前 run_tool() 里用 if-elif 链硬编码分发，每加一种工具类型就要改代码。
    现在所有工具（内置、skills、MCP）都注册到同一个 registry，
    分发逻辑统一由 run() 方法处理。
    """

    def __init__(self) -> None:
        self._tools: dict[str, Tool] = {}

    def register(self, tool: Tool) -> None:
        """注册一个工具。同名工具会覆盖。"""
        self._tools[tool.name] = tool

    def register_builtins(self) -> None:
        """注册所有内置工具。"""
        for tool in BUILTIN_TOOLS:
            self.register(tool)

    def register_skills(self, skills: list[NormalizedSkill] | None) -> None:
        """注册 skills 相关的虚拟工具。

        只有在有 skills 可用时才注册，避免给模型看到它用不了的工具。
        """
        if not skills:
            return
        for tool in _SKILL_TOOLS:
            self.register(tool)
        self._skills = skills

    def register_mcp(self, mcp: MCPManager | None) -> None:
        """注册 MCP server 提供的所有工具。

        MCP 工具会被映射成 mcp__server__tool 的形式，
        这样不会和内置工具冲突，也方便 hooks 按前缀匹配。
        """
        if not mcp:
            return
        self._mcp = mcp
        for schema in mcp.tool_schemas():
            tool = Tool(
                name=schema["name"],
                description=schema["description"],
                handler=None,  # MCP 工具的执行走 mcp.call()
                category="mcp",
            )
            self.register(tool)

    def get(self, name: str) -> Tool | None:
        return self._tools.get(name)

    def schema(self) -> list[dict]:
        """生成所有已注册工具的 API schema。"""
        return [tool.schema() for tool in self._tools.values()]

    def run(
        self,
        name: str,
        args: dict,
        *,
        hooks: HookRunner | None = None,
    ) -> str:
        """分发并执行工具调用。

        先让 hooks 有机会改写参数或拒绝执行，
        再路由到正确的后端（内置/skills/MCP）。
        """
        tool = self._tools.get(name)
        if not tool:
            return f"error: unknown tool {name}"

        # hooks 可以改写参数或拒绝执行
        if hooks:
            args, deny = hooks.before_tool(tool, args)
            if deny:
                return f"error: {deny}"
            if args is None:
                return "error: denied by hook"

        try:
            result = self._dispatch(tool, args)
        except ToolError as err:
            result = f"error: {err}"
        except Exception as err:
            result = f"error: {err}"

        # hooks 的 after 回调只做审计和轻量通知
        if hooks:
            hooks.after_tool(tool, args, result)
        return result

    def _dispatch(self, tool: Tool, args: dict) -> str:
        """把工具调用路由到正确的后端。"""
        # skills 虚拟工具：直接在这里处理
        if tool.name == "list_skills":
            return list_skills_text(getattr(self, "_skills", []) or [])
        if tool.name == "load_skill":
            skills = getattr(self, "_skills", None)
            if not skills:
                return "error: no skills available"
            query = args.get("skill", "")
            matches = find_skill_matches(skills, query)
            if not matches:
                return f"error: skill not found: {query}"
            if len(matches) > 1:
                options = "\n".join(
                    f"- {skill.id} | {skill.name} [{skill.source}] — {skill.path}"
                    for skill in matches[:10]
                )
                return f"error: skill query matched multiple skills:\n{options}"
            return load_skill_body(matches[0].path)

        # MCP 工具：交给 MCPManager
        if tool.category == "mcp":
            mcp = getattr(self, "_mcp", None)
            if not mcp:
                return f"error: MCP not available"
            return mcp.call(tool.name, args)

        # 内置工具：直接调用 handler
        return tool.invoke(args)

    def get_tool_category(self, name: str) -> str:
        """查询工具的类别，供 hooks 使用。"""
        tool = self._tools.get(name)
        return tool.category if tool else ""


def make_registry(
    mcp: MCPManager | None = None,
    skills: list[NormalizedSkill] | None = None,
) -> ToolRegistry:
    """按我们希望模型看到的顺序，组装完整的工具注册表。"""
    registry = ToolRegistry()
    registry.register_builtins()
    registry.register_skills(skills)
    registry.register_mcp(mcp)
    return registry
