from __future__ import annotations

"""斜杠命令注册与处理。"""

from typing import Callable

from hooks import HookRunner, list_hooks_text
from mcp_manager import MCPManager
from snapshots import SnapshotRecorder
from theme import GREEN, RED, RESET


class CommandContext:
    """命令执行时的上下文，持有所有可变状态。"""

    def __init__(self) -> None:
        self.messages: list[dict] = []
        self.should_exit = False
        self.cfg = None
        self.hook_runner: HookRunner | None = None
        self.mcp: MCPManager | None = None
        self.registry = None
        self.store: SnapshotRecorder | None = None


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
    if ctx.store:
        ctx.store.clear()
    print(f"{GREEN}⏺ Cleared conversation{RESET}")


@command("/skills")
def _skills_cmd(ctx: CommandContext, args: str):
    from skills import list_skills_text
    print(list_skills_text(ctx.cfg.skills))


@command("/hooks")
def _hooks_cmd(ctx: CommandContext, args: str):
    print(list_hooks_text(ctx.cfg.hooks))


@command("/skill")
def _skill_cmd(ctx: CommandContext, args: str):
    from skills import load_skill_body
    name = args.strip()
    if not name:
        print(f"{RED}⏺ Usage: /skill <name>{RESET}")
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
