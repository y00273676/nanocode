from __future__ import annotations

"""统一工具注册表：内置工具 + MCP 工具 + skills 工具。"""

from hooks import HookRunner
from mcp_manager import MCPManager
from config.normalize import NormalizedSkill
from retry import retry_with_backoff
from result_types import ToolResult, format_fatal_result, format_tool_error
from snapshots import SnapshotRecorder, SnapshotStore
from tool_backends import BuiltinToolBackend, MCPToolBackend, SkillToolBackend, ToolBackend
from tool_spec import BACKEND_MCP, BACKEND_SKILL, HookBinding, Param, Tool
from errors import FatalError, RetryableError, ToolError
from tools_builtin import make_builtin_tools


_SKILL_TOOLS: list[Tool] = [
    Tool(
        name="list_skills",
        description="List available skills with ids, names, sources, and descriptions",
        params=[],
        category="skill",
        backend_key=BACKEND_SKILL,
    ),
    Tool(
        name="load_skill",
        description="Load the full body of a relevant skill by id, name, or path",
        params=[
            Param(name="skill", type="string", description="Skill id, name, or path"),
        ],
        category="skill",
        backend_key=BACKEND_SKILL,
    ),
]


class ToolRegistry:
    """所有工具的统一注册和委派。"""

    def __init__(self) -> None:
        self._tools: dict[str, Tool] = {}
        self._backends: list[ToolBackend] = []

    def register(self, tool: Tool) -> None:
        self._tools[tool.name] = tool

    def add_backend(self, backend: ToolBackend) -> None:
        self._backends.append(backend)

    def register_builtins(self, tools: list[Tool]) -> None:
        for tool in tools:
            self.register(tool)
        self.add_backend(BuiltinToolBackend(tools))

    def register_skills(self, skills: list[NormalizedSkill] | None) -> None:
        if not skills:
            return
        for tool in _SKILL_TOOLS:
            self.register(tool)
        self.add_backend(SkillToolBackend(skills))

    def register_mcp(self, mcp: MCPManager | None) -> None:
        if not mcp:
            return
        mcp_hooks_before = [HookBinding("before_mcp")]
        mcp_hooks_after = [HookBinding("after_mcp")]
        for schema in mcp.tool_schemas():
            tool = Tool(
                name=schema["name"],
                description=schema["description"],
                category="mcp",
                backend_key=BACKEND_MCP,
                before_hooks=mcp_hooks_before,
                after_hooks=mcp_hooks_after,
            )
            self.register(tool)
        self.add_backend(MCPToolBackend(mcp))

    def get(self, name: str) -> Tool | None:
        return self._tools.get(name)

    def schema(self) -> list[dict]:
        return [tool.schema() for tool in self._tools.values()]

    def run(
        self,
        name: str,
        args: dict,
        *,
        hooks: HookRunner | None = None,
    ) -> str:
        tool = self._tools.get(name)
        if not tool:
            result = format_fatal_result(
                "tool_not_found",
                f"Tool '{name}' does not exist",
                "Use only tools from the provided schema",
            )
            return result.to_model_text()

        if hooks:
            args, deny = hooks.before_tool(tool, args)
            if deny:
                result = format_fatal_result(
                    "hook_denied",
                    deny,
                    "Adjust the request or disable the hook",
                )
                hooks.after_tool(tool, args or {}, result.to_model_text())
                return result.to_model_text()
            if args is None:
                result = format_fatal_result("hook_denied", "denied by hook")
                hooks.after_tool(tool, {}, result.to_model_text())
                return result.to_model_text()

        try:
            result = retry_with_backoff(lambda: self._execute(tool, args))
        except RetryableError as err:
            from result_types import format_retry_exhausted_result

            result = format_retry_exhausted_result(str(err), 3)
        except FatalError as err:
            result = format_tool_error(err)
        except ToolError as err:
            result = format_tool_error(err)
        except Exception as err:
            result = format_tool_error(err)

        if hooks:
            hooks.after_tool(tool, args, result.to_model_text())
        return result.to_model_text()

    def _execute(self, tool: Tool, args: dict) -> ToolResult:
        for backend in self._backends:
            if backend.supports(tool):
                return backend.execute(tool, args)
        return format_fatal_result(
            "backend_not_found",
            f"No backend available for tool '{tool.name}'",
        )

    def get_tool_category(self, name: str) -> str:
        tool = self._tools.get(name)
        return tool.category if tool else ""


def make_registry(
    mcp: MCPManager | None = None,
    skills: list[NormalizedSkill] | None = None,
    store: SnapshotRecorder | None = None,
) -> ToolRegistry:
    """按我们希望模型看到的顺序，组装完整的工具注册表。"""
    snapshot_store = store if store is not None else SnapshotStore()
    registry = ToolRegistry()
    registry.register_builtins(make_builtin_tools(snapshot_store))
    registry.register_skills(skills)
    registry.register_mcp(mcp)
    return registry
