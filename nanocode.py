#!/usr/bin/env python3
"""
nanocode - minimal coding agent CLI

Supports Skills / Hooks / MCP configs from Cursor, Claude Code, and Codex.
"""

from __future__ import annotations

import argparse
import contextlib
import io
import json
import os
import sys
from dataclasses import asdict
from typing import cast

from agent_loop import prepare_and_append_user_message, run_agent_turn
from approval import (
    ApprovalAuditor,
    ApprovalDecision,
    ApprovalPolicy,
    ApprovalRequest,
    Decision,
)
from cli_ui import print_status, render_markdown, separator
from commands import CommandContext, handle_command
from config.loader import load_all
from errors import ToolError
from fs_utils import safe_read
from hooks import HookRunner
from mcp_manager import MCPManager
from metrics import Metrics
from model_provider import make_default_provider
from nanocode_version import __version__
from registry import make_registry
from runtime_control import CancellationToken, RuntimeBudget
from sandbox import SandboxPolicy
from session import SessionStore
from skills import build_system_prompt
from snapshots import SnapshotStore
from theme import BLUE, BOLD, RED, RESET
from trace_logger import TraceLogger, payload_summary

EXIT_OK = 0
EXIT_INTERNAL_ERROR = 1
EXIT_USAGE_ERROR = 2
EXIT_CONFIGURATION_ERROR = 3
EXIT_TASK_FAILED = 4


def _env_flag(name: str, default: bool) -> bool:
    """读取布尔环境变量，非法值保留默认值。"""
    value = os.environ.get(name)
    if value is None:
        return default
    return value.strip().lower() in {"1", "true", "yes", "on"}


def _approval_auditor(trace: object) -> ApprovalAuditor | None:
    """兼容测试替身，并把 trace 审计方法收窄为审批回调。"""
    callback = getattr(trace, "record_approval_event", None)
    return cast(ApprovalAuditor, callback) if callable(callback) else None


def _prompt_approval(request: ApprovalRequest) -> ApprovalDecision:
    """在终端中收集一次副作用审批。"""
    effects = request.side_effects
    kinds = []
    if effects.write_args or effects.mutating:
        kinds.append("modify local files")
    if effects.external:
        kinds.append("run an external action")
    if effects.network:
        kinds.append("use the network")
    target = f" targets: {', '.join(request.targets)}" if request.targets else ""
    print(
        f"{BOLD}{RED}⏺ Approval required:{RESET} "
        f"{request.tool_name} will {'; '.join(kinds)}.{target}"
    )
    while True:
        answer = input("Approve [o]nce, [s]ession, or [d]eny? ").strip().lower()
        if answer in {"o", "once"}:
            return ApprovalDecision(Decision.ONCE)
        if answer in {"s", "session"}:
            return ApprovalDecision(Decision.SESSION)
        if answer in {"d", "deny", ""}:
            return ApprovalDecision(Decision.DENY, "denied by user")
        print("Please enter once, session, or deny.")


def _parse_args(argv: list[str]) -> argparse.Namespace:
    """解析 CLI 参数，并保留无参数时的交互入口。"""
    parser = argparse.ArgumentParser(prog="nanocode")
    parser.add_argument("--version", action="store_true")
    parser.add_argument("--diagnose", action="store_true")
    parser.add_argument("--prompt", metavar="TEXT")
    parser.add_argument("--json", action="store_true", dest="json_output")
    args = parser.parse_args(argv)
    if args.json_output and args.prompt is None:
        parser.error("--json requires --prompt")
    if args.prompt is not None and not args.json_output:
        parser.error("--prompt requires --json")
    if args.diagnose and (args.prompt is not None or args.json_output):
        parser.error("--diagnose cannot be combined with --prompt or --json")
    return args


def _budget_dict(budget: RuntimeBudget) -> dict[str, object]:
    """返回不含运行态的预算配置。"""
    return asdict(budget)


def _configuration_errors(cwd: str, providers: list[str]) -> list[dict[str, str]]:
    """检查已发现配置文件的 JSON 和 MCP 基本结构。"""
    from config.loader import ADAPTERS

    errors: list[dict[str, str]] = []
    for name in providers:
        adapter_module = ADAPTERS.get(name)
        if adapter_module is None:
            errors.append(
                {"provider": name, "kind": "provider", "error": "unknown_provider"}
            )
            continue
        adapter = adapter_module.adapter
        paths = [
            *(path for path, _ in adapter.hooks_config_paths(cwd)),
            *adapter.mcp_config_paths(cwd),
        ]
        mcp_paths = set(adapter.mcp_config_paths(cwd))
        for path in paths:
            if not os.path.isfile(path):
                continue
            try:
                data = json.loads(safe_read(path))
            except (OSError, ToolError, json.JSONDecodeError):
                errors.append(
                    {
                        "provider": name,
                        "path": path,
                        "kind": "json",
                        "error": "invalid_json",
                    }
                )
                continue
            if not isinstance(data, dict):
                errors.append(
                    {
                        "provider": name,
                        "path": path,
                        "kind": "json",
                        "error": "expected_object",
                    }
                )
                continue
            if path not in mcp_paths:
                continue
            servers = data.get("mcpServers", {})
            if not isinstance(servers, dict):
                errors.append(
                    {
                        "provider": name,
                        "path": path,
                        "kind": "mcp",
                        "error": "mcpServers_must_be_object",
                    }
                )
                continue
            for server_name, server in servers.items():
                if not isinstance(server, dict):
                    errors.append(
                        {
                            "provider": name,
                            "path": path,
                            "kind": "mcp",
                            "server": str(server_name),
                            "error": "server_must_be_object",
                        }
                    )
                    continue
                error = ""
                if not isinstance(server.get("command") or server.get("url"), str):
                    error = "missing_command_or_url"
                elif "args" in server and not isinstance(server["args"], list):
                    error = "args_must_be_array"
                elif "env" in server and not isinstance(server["env"], dict):
                    error = "env_must_be_object"
                elif "headers" in server and not isinstance(server["headers"], dict):
                    error = "headers_must_be_object"
                if error:
                    errors.append(
                        {
                            "provider": name,
                            "path": path,
                            "kind": "mcp",
                            "server": str(server_name),
                            "error": error,
                        }
                    )
    return errors


def configuration_diagnosis(cwd: str) -> tuple[dict[str, object], int]:
    """生成不泄漏密钥的机器可读启动诊断。"""
    sandbox = SandboxPolicy.from_env(cwd)
    budget = RuntimeBudget.from_env()
    cfg = load_all(cwd)
    config_errors = _configuration_errors(cwd, cfg.providers)
    key_status = {
        "openrouter": {"present": bool(os.environ.get("OPENROUTER_API_KEY"))},
        "anthropic": {"present": bool(os.environ.get("ANTHROPIC_API_KEY"))},
    }
    provider_errors: list[str] = []
    if not any(entry["present"] for entry in key_status.values()):
        provider_errors.append("no_api_key_configured")
    report: dict[str, object] = {
        "ok": not config_errors and not provider_errors,
        "api_keys": key_status,
        "providers": {
            "configured": cfg.providers,
            "available": [
                name for name, entry in key_status.items() if entry["present"]
            ],
            "errors": provider_errors,
        },
        "sandbox": {
            "mode": sandbox.mode,
            "workspace_root": sandbox.workspace_root,
            "allowed_paths": list(sandbox.allowed_paths),
            "network_mode": sandbox.network_mode,
        },
        "approval": {
            "interactive": sys.stdin.isatty(),
            "fail_closed": _env_flag("NANOCODE_APPROVAL_FAIL_CLOSED", True),
        },
        "budget": _budget_dict(budget),
        "configuration": {
            "skills": len(cfg.skills),
            "hooks": len(cfg.hooks),
            "mcp_servers": [server.name for server in cfg.mcp_servers],
            "mcp_errors": [error for error in config_errors if error["kind"] == "mcp"],
            "errors": config_errors,
        },
    }
    return report, EXIT_OK if report["ok"] else EXIT_CONFIGURATION_ERROR


def _last_assistant_text(messages: list[dict]) -> str:
    """提取本次任务最后一个 assistant 消息的文本结果。"""
    for message in reversed(messages):
        if message.get("role") != "assistant":
            continue
        content = message.get("content")
        if not isinstance(content, list):
            continue
        return "".join(
            block["text"]
            for block in content
            if isinstance(block, dict)
            and block.get("type") == "text"
            and isinstance(block.get("text"), str)
        )
    return ""


def run_non_interactive(prompt: str, *, cwd: str) -> tuple[dict[str, object], int]:
    """执行一次无 TTY 依赖的任务，返回 JSON 可序列化结果。"""
    sandbox = SandboxPolicy.from_env(cwd)
    provider = make_default_provider()
    metrics = Metrics()
    trace = TraceLogger.from_env(cwd)
    cfg = load_all(cwd)
    hook_runner = (
        HookRunner(cfg.hooks, project_cwd=cwd, sandbox=sandbox) if cfg.hooks else None
    )
    mcp: MCPManager | None = None
    mcp_errors: list[str] = []
    cancellation = CancellationToken()
    runtime_budget = RuntimeBudget.from_env()
    runtime = runtime_budget.controller()
    task_id: str | None = None
    completed = False
    messages: list[dict] = []
    error: dict[str, str] | None = None
    try:
        trace.record(
            "session_start", cwd=cwd, sandbox=sandbox.mode, non_interactive=True
        )
        # 非交互执行永远不读取 stdin；没有 responder 时由 fail-closed 策略拒绝副作用。
        approval_policy = ApprovalPolicy(
            interactive=False,
            fail_closed=_env_flag("NANOCODE_APPROVAL_FAIL_CLOSED", True),
            audit=_approval_auditor(trace),
        )
        if cfg.mcp_servers:
            mcp = MCPManager(
                cfg.mcp_servers,
                sandbox=sandbox,
                authorizer=approval_policy.decide_request,
            )
            mcp_errors = mcp.start_all()
        if hook_runner:
            hook_runner.session_start()

        store = SnapshotStore()
        registry = make_registry(
            mcp=mcp,
            skills=cfg.skills,
            store=store,
            sandbox=sandbox,
            approval_policy=approval_policy,
            cancellation=cancellation,
        )
        prepare_and_append_user_message(messages, prompt)
        task_id = trace.task_start(prompt)
        metrics.record_task_start()
        completed = run_agent_turn(
            registry=registry,
            messages=messages,
            system_prompt=build_system_prompt(cwd, cfg.skills),
            tools_schema=registry.schema(),
            hook_runner=hook_runner,
            store=store,
            model_provider=provider,
            render_markdown=lambda text: text,
            metrics=metrics,
            trace=trace,
            runtime=runtime,
            cancellation=cancellation,
            task_id=task_id,
        )
        if completed:
            metrics.record_task_completed()
        else:
            metrics.record_task_abandoned()
    except KeyboardInterrupt:
        cancellation.cancel()
        error = {"type": "cancelled", "message": "Task cancelled"}
    except Exception as err:
        trace.record("session_error", error_summary=payload_summary(str(err)))
        error = {"type": type(err).__name__, "message": str(err)}
    finally:
        if task_id:
            try:
                trace.task_end(task_id, completed=completed)
            except Exception:
                pass
        try:
            trace.record("session_end", metrics=metrics.to_dict())
        except Exception:
            pass
        try:
            trace.close()
        except Exception:
            pass
        if hook_runner:
            try:
                hook_runner.session_end()
            except Exception:
                pass
        if mcp:
            try:
                mcp.shutdown()
            except Exception:
                pass

    result: dict[str, object] = {
        "ok": completed and error is None,
        "result": _last_assistant_text(messages),
        "task_id": task_id,
        "metrics": metrics.to_dict(),
        "mcp_errors": mcp_errors,
        "termination": runtime.termination.to_dict() if runtime.termination else None,
        "error": error,
    }
    exit_code = EXIT_OK if result["ok"] else EXIT_TASK_FAILED
    if error and error["type"] not in {"cancelled"}:
        exit_code = EXIT_INTERNAL_ERROR
    return result, exit_code


def main(argv: list[str] | None = None) -> int:
    """运行交互式 agent 循环。"""
    args = _parse_args(sys.argv[1:] if argv is None else argv)
    if args.version:
        print(__version__)
        return EXIT_OK

    cwd = os.getcwd()
    if args.diagnose:
        try:
            report, exit_code = configuration_diagnosis(cwd)
        except Exception as err:
            report = {
                "ok": False,
                "error": {"type": type(err).__name__, "message": str(err)},
            }
            exit_code = EXIT_CONFIGURATION_ERROR
        print(json.dumps(report, ensure_ascii=False, sort_keys=True))
        return exit_code
    if args.prompt is not None:
        # 工具和 provider 的常规输出只能进入缓冲区，stdout 保留给这一条 JSON。
        try:
            with contextlib.redirect_stdout(io.StringIO()):
                result, exit_code = run_non_interactive(args.prompt, cwd=cwd)
        except Exception as err:
            result = {
                "ok": False,
                "result": "",
                "task_id": None,
                "metrics": {},
                "mcp_errors": [],
                "termination": None,
                "error": {"type": type(err).__name__, "message": str(err)},
            }
            exit_code = EXIT_INTERNAL_ERROR
        result["exit_code"] = exit_code
        print(json.dumps(result, ensure_ascii=False, sort_keys=True, default=str))
        return exit_code

    sandbox = SandboxPolicy.from_env(cwd)
    provider = make_default_provider()
    metrics = Metrics()
    session_store = SessionStore.from_env(cwd)
    saved_session = session_store.load()
    saved_trace_id = (
        saved_session.metadata.get("trace_session_id") if saved_session else None
    )
    trace = TraceLogger.from_env(
        cwd,
        session_id=saved_trace_id if isinstance(saved_trace_id, str) else None,
    )
    trace.record("session_start", cwd=cwd, sandbox=sandbox.mode)
    cfg = load_all(cwd)
    hook_runner = (
        HookRunner(cfg.hooks, project_cwd=cwd, sandbox=sandbox) if cfg.hooks else None
    )
    mcp_errors: list[str] = []
    mcp: MCPManager | None = None

    interactive_approval = _env_flag(
        "NANOCODE_APPROVAL_INTERACTIVE", sys.stdin.isatty()
    )
    approval_policy = ApprovalPolicy(
        responder=_prompt_approval if interactive_approval else None,
        interactive=interactive_approval,
        fail_closed=_env_flag("NANOCODE_APPROVAL_FAIL_CLOSED", True),
        audit=_approval_auditor(trace),
    )
    if cfg.mcp_servers:
        mcp = MCPManager(
            cfg.mcp_servers,
            sandbox=sandbox,
            authorizer=approval_policy.decide_request,
        )
        mcp_errors = mcp.start_all()

    if hook_runner:
        hook_runner.session_start()

    store = SnapshotStore()
    cancellation = CancellationToken()
    runtime_budget = RuntimeBudget.from_env()
    registry = make_registry(
        mcp=mcp,
        skills=cfg.skills,
        store=store,
        sandbox=sandbox,
        approval_policy=approval_policy,
        cancellation=cancellation,
    )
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
    current_task_id: str | None = None

    def checkpoint_session() -> None:
        session_store.save(
            ctx.messages,
            ctx.plan_state,
            metadata={**metrics.to_dict(), "trace_session_id": trace.session_id},
        )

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
                cancellation.reset()
                runtime = runtime_budget.controller()
                task_active = True
                current_task_id = trace.task_start(user_input)
                metrics.record_task_start()
                checkpoint_session()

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
                    runtime=runtime,
                    cancellation=cancellation,
                    task_id=current_task_id,
                    checkpoint=checkpoint_session,
                )
                if completed:
                    metrics.record_task_completed()
                else:
                    metrics.record_task_abandoned()
                trace.task_end(current_task_id, completed=completed)
                task_active = False
                current_task_id = None
                checkpoint_session()

                print()

            except KeyboardInterrupt:
                cancellation.cancel()
                if task_active:
                    metrics.record_task_abandoned()
                    if current_task_id:
                        trace.task_end(current_task_id, completed=False)
                task_active = False
                current_task_id = None
                checkpoint_session()
                break
            except EOFError:
                if task_active:
                    metrics.record_task_abandoned()
                    if current_task_id:
                        trace.task_end(current_task_id, completed=False)
                break
            except Exception as err:
                if task_active:
                    metrics.record_task_abandoned()
                    task_active = False
                    if current_task_id:
                        trace.task_end(current_task_id, completed=False)
                        current_task_id = None
                trace.record("session_error", error_summary=payload_summary(str(err)))
                print(f"{RED}⏺ Error: {err}{RESET}")
    finally:
        # checkpoint 失败不能妨碍审计与外部资源的清理。
        try:
            checkpoint_session()
        except Exception as err:
            try:
                trace.record(
                    "session_checkpoint_error", error_summary=payload_summary(str(err))
                )
            except Exception:
                pass
            print(f"{RED}⏺ Session checkpoint failed: {err}{RESET}")
        try:
            trace.record("session_end", metrics=metrics.to_dict())
        except Exception:
            pass
        try:
            trace.close()
        except Exception:
            pass
        if hook_runner:
            try:
                hook_runner.session_end()
            except Exception:
                pass
        if mcp:
            try:
                mcp.shutdown()
            except Exception:
                pass
    return EXIT_OK


if __name__ == "__main__":
    raise SystemExit(main())
