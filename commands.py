"""斜杠命令注册与处理。"""

from __future__ import annotations

from collections.abc import Callable

from config.loader import NanocodeConfig
from hooks import HookRunner, list_hooks_text
from mcp_manager import MCPManager
from memory import maybe_compress
from metrics import Metrics
from model_provider import ModelProvider
from planning import PlanState, format_plan
from registry import ToolRegistry
from sandbox import SandboxPolicy
from session import SessionStore
from snapshots import SnapshotRecorder
from theme import GREEN, RED, RESET
from trace_logger import TraceLogger


class CommandContext:
    """命令执行时的上下文，持有所有可变状态。"""

    def __init__(self) -> None:
        self.messages: list[dict] = []
        self.should_exit = False
        self.cfg: NanocodeConfig | None = None
        self.hook_runner: HookRunner | None = None
        self.mcp: MCPManager | None = None
        self.registry: ToolRegistry | None = None
        self.store: SnapshotRecorder | None = None
        self.sandbox: SandboxPolicy | None = None
        self.provider: ModelProvider | None = None
        self.plan_state = PlanState()
        self.session_store: SessionStore | None = None
        self.metrics: Metrics | None = None
        self.trace: TraceLogger | None = None


COMMANDS: dict[str, Callable[[CommandContext, str], None]] = {}


def command(name: str):
    def decorator(fn: Callable[[CommandContext, str], None]):
        COMMANDS[name] = fn
        return fn

    return decorator


@command("/q")
def _quit_cmd(ctx: CommandContext, args: str):
    ctx.should_exit = True


@command("/c")
def _clear_cmd(ctx: CommandContext, args: str):
    ctx.messages = []
    ctx.plan_state = PlanState()
    if ctx.store:
        ctx.store.clear()
    if ctx.session_store:
        ctx.session_store.clear()
    print(f"{GREEN}⏺ Cleared conversation{RESET}")


@command("/plan")
def _plan_cmd(ctx: CommandContext, args: str):
    action = args.strip().lower()
    if action == "abandon":
        ctx.plan_state.status = "abandoned"
        ctx.plan_state.reason = "abandoned by user"
    elif action == "complete":
        ctx.plan_state.status = "completed"
        ctx.plan_state.reason = "completed by user"
    print(format_plan(ctx.plan_state))


@command("/compact")
def _compact_cmd(ctx: CommandContext, args: str):
    before = len(ctx.messages)
    ctx.messages = maybe_compress(ctx.messages, force=True, keep_recent_turns=2)
    print(
        f"{GREEN}⏺ Compacted conversation: {before} -> {len(ctx.messages)} messages{RESET}"
    )


@command("/save")
def _save_cmd(ctx: CommandContext, args: str):
    if not ctx.session_store:
        print(f"{RED}⏺ Session persistence is not configured{RESET}")
        return
    ctx.session_store.save(ctx.messages, ctx.plan_state)
    print(f"{GREEN}⏺ Session saved{RESET}")


@command("/restore")
def _restore_cmd(ctx: CommandContext, args: str):
    if not ctx.session_store:
        print(f"{RED}⏺ Session persistence is not configured{RESET}")
        return
    state = ctx.session_store.load()
    if not state:
        print(f"{RED}⏺ No saved session found{RESET}")
        return
    ctx.messages = state.messages
    ctx.plan_state = state.plan_state
    print(f"{GREEN}⏺ Session restored{RESET}")


@command("/undo")
def _undo_cmd(ctx: CommandContext, args: str):
    if not ctx.registry:
        print(f"{RED}⏺ Registry is not ready{RESET}")
        return
    print(ctx.registry.run("undo", {}))


@command("/diff")
def _diff_cmd(ctx: CommandContext, args: str):
    path = args.strip()
    if not path:
        print(f"{RED}⏺ Usage: /diff <path>{RESET}")
        return
    if not ctx.registry:
        print(f"{RED}⏺ Registry is not ready{RESET}")
        return
    print(ctx.registry.run("diff", {"path": path}))


@command("/status")
def _status_cmd(ctx: CommandContext, args: str):
    from cli_ui import print_status

    if ctx.cfg is None:
        print(f"{RED}⏺ Configuration is not ready{RESET}")
        return
    print_status(ctx.cfg, ctx.mcp, [], ctx.sandbox, ctx.provider, ctx.metrics)


@command("/skills")
def _skills_cmd(ctx: CommandContext, args: str):
    from skills import list_skills_text

    if ctx.cfg is None:
        print(f"{RED}⏺ Configuration is not ready{RESET}")
        return
    print(list_skills_text(ctx.cfg.skills))


@command("/hooks")
def _hooks_cmd(ctx: CommandContext, args: str):
    if ctx.cfg is None:
        print(f"{RED}⏺ Configuration is not ready{RESET}")
        return
    print(list_hooks_text(ctx.cfg.hooks))


@command("/trace")
def _trace_cmd(ctx: CommandContext, args: str):
    """回放当前或指定 trace，并可显示失败时间线。"""
    from trace_replay import TraceReplay, format_failure_timeline, format_trace_replay

    parts = args.strip().split(maxsplit=1)
    failures_only = bool(parts and parts[0] == "failures")
    path = (
        parts[1]
        if failures_only and len(parts) > 1
        else (parts[0] if parts and not failures_only else "")
    )
    if not path and ctx.trace:
        path = ctx.trace.path or ""
    if not path:
        print(f"{RED}⏺ Usage: /trace [failures] [path]{RESET}")
        return
    try:
        replay = TraceReplay.load(path)
    except Exception as err:
        print(f"{RED}⏺ Cannot read trace: {err}{RESET}")
        return
    print(
        format_failure_timeline(replay)
        if failures_only
        else format_trace_replay(replay)
    )


@command("/skill")
def _skill_cmd(ctx: CommandContext, args: str):
    from skills import load_skill_body

    name = args.strip()
    if not name:
        print(f"{RED}⏺ Usage: /skill <name>{RESET}")
        return
    if ctx.cfg is None:
        print(f"{RED}⏺ Configuration is not ready{RESET}")
        return
    match = next((s for s in ctx.cfg.skills if s.name == name or s.id == name), None)
    if not match:
        print(f"{RED}⏺ Skill not found: {name}{RESET}")
        return
    body = load_skill_body(match.path)
    ctx.messages.append({"role": "user", "content": f"Use this skill:\n\n{body}"})
    print(f"{GREEN}⏺ Loaded skill: {match.name}{RESET}")


def handle_command(ctx: CommandContext, user_input: str) -> bool:
    if not user_input.startswith("/"):
        return False
    parts = user_input.split(maxsplit=1)
    cmd_name = parts[0]
    cmd_args = parts[1] if len(parts) > 1 else ""
    handler = COMMANDS.get(cmd_name)
    if not handler:
        return False
    handler(ctx, cmd_args)
    return True
