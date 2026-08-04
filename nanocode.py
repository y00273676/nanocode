#!/usr/bin/env python3
"""
nanocode - minimal coding agent CLI

Supports Skills / Hooks / MCP configs from Cursor, Claude Code, and Codex.
"""

from __future__ import annotations

import os
import sys

from agent_loop import prepare_and_append_user_message, run_agent_turn
from cli_ui import print_status, render_markdown, separator
from commands import CommandContext, handle_command
from config.loader import load_all
from hooks import HookRunner
from mcp_manager import MCPManager
from metrics import Metrics
from model_provider import make_default_provider
from nanocode_version import __version__
from registry import make_registry
from sandbox import SandboxPolicy
from session import SessionStore
from skills import build_system_prompt
from snapshots import SnapshotStore
from theme import BLUE, BOLD, RED, RESET
from trace_logger import TraceLogger


def main():
    """运行交互式 agent 循环。"""
    if sys.argv[1:] == ["--version"]:
        print(__version__)
        return

    cwd = os.getcwd()
    sandbox = SandboxPolicy.from_env(cwd)
    provider = make_default_provider()
    metrics = Metrics()
    session_store = SessionStore.from_env(cwd)
    trace = TraceLogger.from_env(cwd)
    trace.record("session_start", cwd=cwd, sandbox=sandbox.mode)
    saved_session = session_store.load()
    cfg = load_all(cwd)
    hook_runner = (
        HookRunner(cfg.hooks, project_cwd=cwd, sandbox=sandbox) if cfg.hooks else None
    )
    mcp_errors: list[str] = []
    mcp: MCPManager | None = None

    if cfg.mcp_servers:
        mcp = MCPManager(cfg.mcp_servers, sandbox=sandbox)
        mcp_errors = mcp.start_all()

    if hook_runner:
        hook_runner.session_start()

    store = SnapshotStore()
    registry = make_registry(mcp=mcp, skills=cfg.skills, store=store, sandbox=sandbox)
    tools_schema = registry.schema()

    system_prompt = build_system_prompt(cwd, cfg.skills)
    print_status(cfg, mcp, mcp_errors, sandbox, provider, metrics)

    ctx = CommandContext()
    if saved_session:
        ctx.messages = saved_session.messages
        ctx.plan_state = saved_session.plan_state
    ctx.cfg = cfg
    ctx.hook_runner = hook_runner
    ctx.mcp = mcp
    ctx.registry = registry
    ctx.store = store
    ctx.sandbox = sandbox
    ctx.provider = provider
    ctx.metrics = metrics
    ctx.session_store = session_store
    ctx.trace = trace

    task_active = False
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

                prepare_and_append_user_message(
                    ctx.messages,
                    user_input,
                    plan_state=ctx.plan_state,
                )
                task_active = True
                metrics.record_task_start()
                session_store.save(
                    ctx.messages, ctx.plan_state, metadata=metrics.to_dict()
                )

                completed = run_agent_turn(
                    registry=registry,
                    messages=ctx.messages,
                    system_prompt=system_prompt,
                    tools_schema=tools_schema,
                    hook_runner=hook_runner,
                    store=store,
                    model_provider=provider,
                    render_markdown=render_markdown,
                    plan_state=ctx.plan_state,
                    metrics=metrics,
                    trace=trace,
                    checkpoint=lambda: session_store.save(
                        ctx.messages,
                        ctx.plan_state,
                        metadata=metrics.to_dict(),
                    ),
                )
                if completed:
                    metrics.record_task_completed()
                else:
                    metrics.record_task_abandoned()
                task_active = False
                session_store.save(
                    ctx.messages, ctx.plan_state, metadata=metrics.to_dict()
                )

                print()

            except (KeyboardInterrupt, EOFError):
                if task_active:
                    metrics.record_task_abandoned()
                break
            except Exception as err:
                if task_active:
                    metrics.record_task_abandoned()
                    task_active = False
                trace.record("session_error", error=str(err))
                print(f"{RED}⏺ Error: {err}{RESET}")
    finally:
        session_store.save(ctx.messages, ctx.plan_state, metadata=metrics.to_dict())
        trace.record("session_end", metrics=metrics.to_dict())
        trace.close()
        if hook_runner:
            hook_runner.session_end()
        if mcp:
            mcp.shutdown()


if __name__ == "__main__":
    main()
