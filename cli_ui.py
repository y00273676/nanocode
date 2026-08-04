"""终端 UI 输出。"""

from __future__ import annotations

import os
import re
import shutil

from mcp_manager import MCPManager
from model_provider import ModelProvider
from sandbox import SandboxPolicy
from theme import BOLD, DIM, GREEN, RED, RESET


def separator() -> str:
    columns = shutil.get_terminal_size(fallback=(80, 24)).columns
    return f"{DIM}{'─' * min(columns, 80)}{RESET}"


def render_markdown(text: str) -> str:
    return re.sub(r"\*\*(.+?)\*\*", f"{BOLD}\\1{RESET}", text)


def print_tool_result(tool_name: str, tool_args: dict, result: str) -> None:
    preview_val = str(list(tool_args.values())[0])[:50] if tool_args else ""
    print(f"\n{GREEN}⏺ {tool_name.capitalize()}{RESET}({DIM}{preview_val}{RESET})")
    result_lines = result.split("\n")
    preview = result_lines[0][:60]
    if len(result_lines) > 1:
        preview += f" ... +{len(result_lines) - 1} lines"
    elif result_lines and len(result_lines[0]) > 60:
        preview += "..."
    print(f"  {DIM}⎿  {preview}{RESET}")


def print_status(
    cfg,
    mcp: MCPManager | None,
    mcp_errors: list[str],
    sandbox: SandboxPolicy | None = None,
    provider: ModelProvider | None = None,
    metrics=None,
) -> None:
    providers = ", ".join(cfg.providers)
    mcp_count = len(mcp.server_names) if mcp else 0
    model = provider.model if provider else os.environ.get("MODEL", "default")
    provider_name = (
        "OpenRouter"
        if provider and getattr(provider, "openrouter", False)
        else "Anthropic"
    )
    print(
        f"{BOLD}nanocode{RESET} | {DIM}{model} ({provider_name}) | {os.getcwd()}{RESET}"
    )
    print(
        f"{DIM}providers: {providers} | skills: {len(cfg.skills)} | "
        f"hooks: {len(cfg.hooks)} | mcp: {mcp_count} | "
        f"sandbox: {(sandbox.mode if sandbox else 'off')} | "
        f"os-isolation: {(sandbox.os_isolation_status if sandbox else 'none (disabled)')}{RESET}\n"
    )
    if provider:
        usage = provider.usage
        print(
            f"{DIM}usage: requests={usage.requests} input={usage.input_tokens} "
            f"output={usage.output_tokens}{RESET}"
        )
    if metrics:
        print(f"{DIM}metrics: {metrics.summary()}{RESET}")
    for err in mcp_errors:
        print(f"{RED}⏺ MCP {err}{RESET}")
