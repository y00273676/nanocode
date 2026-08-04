"""统一工具注册表：内置工具 + MCP 工具 + skills 工具。"""

from __future__ import annotations

from collections.abc import Callable

from approval import ApprovalPolicy, Decision
from config.normalize import NormalizedSkill
from errors import FatalError, RetryableError, ToolError
from hooks import HookRunner
from mcp_manager import MCPManager
from result_types import (
    ToolResult,
    format_fatal_result,
    format_tool_error,
    parse_tool_result_text,
)
from retry import retry_with_backoff
from runtime_control import CancellationToken
from sandbox import SandboxPolicy
from snapshots import SnapshotRecorder, SnapshotStore
from tool_backends import (
    BuiltinToolBackend,
    MCPToolBackend,
    SkillToolBackend,
    ToolBackend,
)
from tool_spec import (
    BACKEND_MCP,
    BACKEND_SKILL,
    HookBinding,
    Param,
    SideEffectMetadata,
    Tool,
)
from tools_builtin import make_builtin_tools

_SKILL_TOOLS: list[Tool] = [
    Tool(
        name="list_skills",
        description="List available skills with ids, names, sources, and descriptions",
        params=[],
        category="skill",
        backend_key=BACKEND_SKILL,
        parallel_safe=True,
    ),
    Tool(
        name="load_skill",
        description="Load the full body of a relevant skill by id, name, or path",
        params=[
            Param(name="skill", type="string", description="Skill id, name, or path"),
        ],
        category="skill",
        backend_key=BACKEND_SKILL,
        parallel_safe=True,
    ),
]


class ToolRegistry:
    """所有工具的统一注册和委派。"""

    def __init__(self, approval_policy: ApprovalPolicy | None = None) -> None:
        self._tools: dict[str, Tool] = {}
        self._backends: list[ToolBackend] = []
        self._mcp: MCPManager | None = None
        self._mcp_tool_names: set[str] = set()
        self.approval_policy = approval_policy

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
        self._mcp = mcp
        self.refresh_mcp_tools()
        self.add_backend(MCPToolBackend(mcp))

    def refresh_mcp_tools(self) -> None:
        """同步 MCP 动态工具，保留内置和 skill 工具。"""
        if not self._mcp:
            return
        mcp_hooks_before = [HookBinding("before_mcp")]
        mcp_hooks_after = [HookBinding("after_mcp")]
        schemas = self._mcp.tool_schemas()
        current_names = {schema["name"] for schema in schemas}
        for name in self._mcp_tool_names - current_names:
            tool = self._tools.get(name)
            if tool and tool.backend_key == BACKEND_MCP:
                del self._tools[name]
        for schema in schemas:
            tool = Tool(
                name=schema["name"],
                description=schema["description"],
                input_schema=schema["input_schema"],
                category="mcp",
                backend_key=BACKEND_MCP,
                side_effects=SideEffectMetadata(external=True, network=True),
                before_hooks=mcp_hooks_before,
                after_hooks=mcp_hooks_after,
            )
            self.register(tool)
        self._mcp_tool_names = current_names

    def get(self, name: str) -> Tool | None:
        return self._tools.get(name)

    def schema(self) -> list[dict]:
        self.refresh_mcp_tools()
        return [tool.schema() for tool in self._tools.values()]

    def run_result(
        self,
        name: str,
        args: dict,
        *,
        hooks: HookRunner | None = None,
        on_retry: Callable[[int, float, RetryableError], None] | None = None,
        approval_context: dict[str, str] | None = None,
    ) -> ToolResult:
        # 保留旧脚本和测试通过替换 registry.run 注入执行器的能力。
        bound_run = object.__getattribute__(self, "run")
        if getattr(bound_run, "__func__", None) is not ToolRegistry.run:
            legacy = bound_run(name, args, hooks=hooks)
            return (
                legacy
                if isinstance(legacy, ToolResult)
                else parse_tool_result_text(legacy)
            )

        tool = self._tools.get(name)
        if not tool:
            return format_fatal_result(
                "tool_not_found",
                f"Tool '{name}' does not exist",
                "Use only tools from the provided schema",
            )

        if hooks:
            updated_args, deny = hooks.before_tool(tool, args)
            if deny:
                result = format_fatal_result(
                    "hook_denied",
                    deny,
                    "Adjust the request or disable the hook",
                )
                hooks.after_tool(tool, args or {}, result.to_model_text())
                return result
            if updated_args is None:
                result = format_fatal_result("hook_denied", "denied by hook")
                hooks.after_tool(tool, {}, result.to_model_text())
                return result
            args = updated_args

        try:
            args = tool.validate_args(args)
            approval = self._approval_decision(
                tool, args, audit_context=approval_context
            )
            if approval and approval.decision is Decision.DENY:
                result = format_fatal_result(
                    "approval_denied",
                    approval.reason or f"approval denied for tool '{tool.name}'",
                    "Ask the user to approve this side effect and retry.",
                )
            else:
                result = retry_with_backoff(
                    lambda: self._execute(tool, args),
                    on_retry=on_retry,
                )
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
        return result

    def run_result_with_audit(
        self,
        name: str,
        args: dict,
        *,
        hooks: HookRunner | None = None,
        on_retry: Callable[[int, float, RetryableError], None] | None = None,
        approval_context: dict[str, str] | None = None,
    ) -> ToolResult:
        """执行工具并向审计调用方暴露每次退避重试。"""
        return self.run_result(
            name,
            args,
            hooks=hooks,
            on_retry=on_retry,
            approval_context=approval_context,
        )

    def _approval_decision(
        self,
        tool: Tool,
        args: dict,
        *,
        audit_context: dict[str, str] | None = None,
    ):
        """在调用后端前应用可选的副作用审批策略。"""
        if self.approval_policy is None:
            return None
        return self.approval_policy.decide(tool, args, audit_context=audit_context)

    def run(
        self,
        name: str,
        args: dict,
        *,
        hooks: HookRunner | None = None,
    ) -> str:
        """执行工具并返回兼容旧调用方的模型文本。"""
        return self.run_result(name, args, hooks=hooks).to_model_text()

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
    sandbox: SandboxPolicy | None = None,
    approval_policy: ApprovalPolicy | None = None,
    cancellation: CancellationToken | None = None,
) -> ToolRegistry:
    """按我们希望模型看到的顺序，组装完整的工具注册表。"""
    snapshot_store = store if store is not None else SnapshotStore()
    registry = ToolRegistry(approval_policy=approval_policy)
    registry.register_builtins(
        make_builtin_tools(snapshot_store, sandbox=sandbox, cancellation=cancellation)
    )
    registry.register_skills(skills)
    registry.register_mcp(mcp)
    return registry
