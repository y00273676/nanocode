#!/usr/bin/env python3
from __future__ import annotations

"""
nanocode - minimal coding agent CLI

Supports Skills / Hooks / MCP configs from Cursor, Claude Code, and Codex.
"""

import os

from agent_loop import prepare_and_append_user_message, run_agent_turn
from api_client import call_api
from cli_ui import print_status, render_markdown, separator
from commands import CommandContext, handle_command
from config.loader import load_all
from hooks import HookRunner
from mcp_manager import MCPManager
from registry import make_registry
from skills import build_system_prompt
from snapshots import SnapshotStore
from theme import BLUE, BOLD, RED, RESET


def main():
    """运行交互式 agent 循环。"""
    cwd = os.getcwd()
    cfg = load_all(cwd)
    hook_runner = HookRunner(cfg.hooks, project_cwd=cwd) if cfg.hooks else None
    mcp_errors: list[str] = []
    mcp: MCPManager | None = None

    if cfg.mcp_servers:
        mcp = MCPManager(cfg.mcp_servers)
        mcp_errors = mcp.start_all()

    hook_runner and hook_runner.session_start()

    store = SnapshotStore()
    registry = make_registry(mcp=mcp, skills=cfg.skills, store=store)
    tools_schema = registry.schema()

    system_prompt = build_system_prompt(cwd, cfg.skills)
    print_status(cfg, mcp, mcp_errors)

    ctx = CommandContext()
    ctx.cfg = cfg
    ctx.hook_runner = hook_runner
    ctx.mcp = mcp
    ctx.registry = registry
    ctx.store = store

    try:
        while True:
            try:
                print(separator())
                user_input = input(f"{BOLD}{BLUE}❯{RESET} ").strip()
                print(separator())
                if not user_input:
                    continue

                if handle_command(ctx, user_input):
                    if ctx.should_exit:
                        break
                    continue

                if hook_runner:
                    user_input, deny_reason = hook_runner.before_prompt(user_input)
                    if deny_reason:
                        print(f"{RED}⏺ {deny_reason}{RESET}")
                        continue

                prepare_and_append_user_message(ctx.messages, user_input)

                run_agent_turn(
                    registry=registry,
                    messages=ctx.messages,
                    system_prompt=system_prompt,
                    tools_schema=tools_schema,
                    hook_runner=hook_runner,
                    store=store,
                    call_api=call_api,
                    render_markdown=render_markdown,
                )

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
