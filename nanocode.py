#!/usr/bin/env python3
from __future__ import annotations

"""
nanocode - minimal coding agent CLI

Supports Skills / Hooks / MCP configs from Cursor, Claude Code, and Codex.
"""

import json
import os
import re
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from typing import Callable

from config.loader import load_all
from hooks import HookRunner, list_hooks_text
from memory import maybe_compress
from planning import after_tool_nudge, prepare_user_turn
from mcp_manager import MCPManager
from registry import make_registry
from retry import MAX_RETRIES, retry_with_backoff
from skills import build_system_prompt
from snapshots import get_store
from theme import BLUE, BOLD, CYAN, DIM, GREEN, RED, RESET
from tool_types import RetryableError

OPENROUTER_KEY = os.environ.get("OPENROUTER_API_KEY")
API_URL = (
    "https://openrouter.ai/api/v1/messages"
    if OPENROUTER_KEY
    else "https://api.anthropic.com/v1/messages"
)
MODEL = os.environ.get(
    "MODEL",
    "anthropic/claude-opus-4.5" if OPENROUTER_KEY else "claude-opus-4-5",
)


def _call_api_once(messages, system_prompt, tools_schema):
    """单次 API 请求，网络/5xx 错误抛出 RetryableError。"""
    payload = {
        "model": MODEL,
        "max_tokens": 8192,
        "system": system_prompt,
        "messages": messages,
        "tools": tools_schema,
    }
    if not OPENROUTER_KEY:
        payload["tool_choice"] = {"type": "auto", "disable_parallel_tool_use": False}
    request = urllib.request.Request(
        API_URL,
        data=json.dumps(payload).encode(),
        headers={
            "Content-Type": "application/json",
            "anthropic-version": "2023-06-01",
            **(
                {"Authorization": f"Bearer {OPENROUTER_KEY}"}
                if OPENROUTER_KEY
                else {"x-api-key": os.environ.get("ANTHROPIC_API_KEY", "")}
            ),
        },
    )
    try:
        response = urllib.request.urlopen(request, timeout=120)
    except urllib.error.HTTPError as err:
        if err.code in (429, 500, 502, 503, 504):
            raise RetryableError(f"HTTP {err.code}: {err.reason}") from err
        body = err.read().decode(errors="replace")
        raise RuntimeError(f"HTTP {err.code}: {body}") from err
    except (urllib.error.URLError, TimeoutError, OSError) as err:
        raise RetryableError(str(err)) from err
    return json.loads(response.read())


def call_api(messages, system_prompt, tools_schema):
    """把当前对话和工具清单一起发给模型，可重试错误自动退避重试。"""
    return retry_with_backoff(
        lambda: _call_api_once(messages, system_prompt, tools_schema)
    )


def separator():
    return f"{DIM}{'─' * min(os.get_terminal_size().columns, 80)}{RESET}"


def render_markdown(text):
    return re.sub(r"\*\*(.+?)\*\*", f"{BOLD}\\1{RESET}", text)


def _print_tool_result(tool_name: str, tool_args: dict, result: str) -> None:
    preview_val = str(list(tool_args.values())[0])[:50] if tool_args else ""
    print(f"\n{GREEN}⏺ {tool_name.capitalize()}{RESET}({DIM}{preview_val}{RESET})")
    result_lines = result.split("\n")
    preview = result_lines[0][:60]
    if len(result_lines) > 1:
        preview += f" ... +{len(result_lines) - 1} lines"
    elif result_lines and len(result_lines[0]) > 60:
        preview += "..."
    print(f"  {DIM}⎿  {preview}{RESET}")


def run_tool_batch(
    registry,
    tool_blocks: list[dict],
    *,
    hooks: HookRunner | None,
) -> list[dict]:
    """并行执行同一轮的所有 tool_use，并按原始顺序返回 tool_result。"""
    if not tool_blocks:
        return []

    store = get_store()
    store.begin_batch()

    def execute(block: dict) -> tuple[str, str]:
        result = registry.run(block["name"], block["input"], hooks=hooks)
        return block["id"], result

    try:
        if len(tool_blocks) == 1:
            pairs = [execute(tool_blocks[0])]
        else:
            with ThreadPoolExecutor(max_workers=min(len(tool_blocks), 8)) as pool:
                pairs = list(pool.map(execute, tool_blocks))
        store.commit_batch()
    except Exception:
        store.discard_batch()
        raise

    results_by_id = dict(pairs)
    tool_results = []
    for block in tool_blocks:
        result = results_by_id[block["id"]]
        _print_tool_result(block["name"], block["input"], result)
        tool_results.append(
            {
                "type": "tool_result",
                "tool_use_id": block["id"],
                "content": result,
            }
        )
    return tool_results


def print_status(cfg, mcp: MCPManager | None, mcp_errors: list[str]):
    """启动时打印一个简洁摘要，方便确认加载了什么。"""
    providers = ", ".join(cfg.providers)
    mcp_count = len(mcp.server_names) if mcp else 0
    print(
        f"{BOLD}nanocode{RESET} | {DIM}{MODEL} ({'OpenRouter' if OPENROUTER_KEY else 'Anthropic'}) | "
        f"{os.getcwd()}{RESET}"
    )
    print(
        f"{DIM}providers: {providers} | skills: {len(cfg.skills)} | "
        f"hooks: {len(cfg.hooks)} | mcp: {mcp_count}{RESET}\n"
    )
    for err in mcp_errors:
        print(f"{RED}⏺ MCP {err}{RESET}")


# ---- 命令注册系统 ----
# 替代之前主循环里的 if-elif 链，让新增命令只需加一个函数。

class CommandContext:
    """命令执行时的上下文，持有所有可变状态。

    之前这些变量散落在 main() 的局部作用域里，
    现在集中到一个对象里，命令函数通过它访问和修改状态。
    """
    def __init__(self):
        self.messages: list[dict] = []
        self.should_exit = False
        self.cfg = None
        self.hook_runner: HookRunner | None = None
        self.mcp: MCPManager | None = None
        self.registry = None


COMMANDS: dict[str, Callable[[CommandContext, str], None]] = {}


def command(name: str):
    """命令注册装饰器。

    用法：
        @command("/q")
        def quit_cmd(ctx, args):
            ctx.should_exit = True
    """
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
    get_store().clear()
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
    """手动加载某个 skill 到上下文。

    适合用户已经知道接下来应该用哪个技能的场景。
    """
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
    """尝试把用户输入当命令处理，返回是否被处理了。"""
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


def main():
    """运行交互式 agent 循环。

    外层循环负责读取用户输入；内层循环会一直和模型对话，
    直到模型不再请求工具，这就是它像 agent 而不是一次性问答的原因。
    """
    cwd = os.getcwd()
    cfg = load_all(cwd)
    hook_runner = HookRunner(cfg.hooks, project_cwd=cwd) if cfg.hooks else None
    mcp_errors: list[str] = []
    mcp: MCPManager | None = None

    if cfg.mcp_servers:
        # MCP 服务会在启动时先拉起来，这样第一次请求模型之前，
        # 工具发现就已经准备好了。
        mcp = MCPManager(cfg.mcp_servers)
        mcp_errors = mcp.start_all()

    hook_runner and hook_runner.session_start()

    # 构建工具注册表，一次性注册所有工具
    registry = make_registry(mcp=mcp, skills=cfg.skills)
    tools_schema = registry.schema()

    system_prompt = build_system_prompt(cwd, cfg.skills)
    print_status(cfg, mcp, mcp_errors)

    ctx = CommandContext()
    ctx.cfg = cfg
    ctx.hook_runner = hook_runner
    ctx.mcp = mcp
    ctx.registry = registry

    try:
        while True:
            try:
                print(separator())
                user_input = input(f"{BOLD}{BLUE}❯{RESET} ").strip()
                print(separator())
                if not user_input:
                    continue

                # 命令处理
                if handle_command(ctx, user_input):
                    if ctx.should_exit:
                        break
                    continue

                if hook_runner:
                    # 在用户消息真正进入对话前，hooks 可以改写它或直接拦下。
                    user_input, deny_reason = hook_runner.before_prompt(user_input)
                    if deny_reason:
                        print(f"{RED}⏺ {deny_reason}{RESET}")
                        continue

                ctx.messages.append({
                    "role": "user",
                    "content": prepare_user_turn(user_input, ctx.messages),
                })

                while True:
                    # 接近 token 上限时压缩早期对话，避免长会话爆上下文
                    ctx.messages = maybe_compress(ctx.messages)

                    # 只要模型还在要工具，我们就继续循环；
                    # 一旦它开始正常输出文本，就说明这一轮可以结束了。
                    try:
                        response = call_api(ctx.messages, system_prompt, tools_schema)
                    except RetryableError as err:
                        print(
                            f"{RED}⏺ API failed after {MAX_RETRIES} retries: {err}{RESET}"
                        )
                        break
                    content_blocks = response.get("content", [])
                    tool_blocks = [b for b in content_blocks if b["type"] == "tool_use"]

                    for block in content_blocks:
                        if block["type"] == "text":
                            print(f"\n{CYAN}⏺{RESET} {render_markdown(block['text'])}")

                    tool_results = run_tool_batch(
                        registry,
                        tool_blocks,
                        hooks=hook_runner,
                    )

                    ctx.messages.append({"role": "assistant", "content": content_blocks})
                    if not tool_results:
                        break
                    ctx.messages.append({"role": "user", "content": tool_results})
                    nudge = after_tool_nudge(tool_results, ctx.messages)
                    if nudge:
                        ctx.messages.append({"role": "user", "content": nudge})

                print()

            except (KeyboardInterrupt, EOFError):
                break
            except Exception as err:
                print(f"{RED}⏺ Error: {err}{RESET}")
    finally:
        hook_runner and hook_runner.session_end()
        mcp and mcp.shutdown()


if __name__ == "__main__":
    main()
