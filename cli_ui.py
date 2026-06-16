from __future__ import annotations

"""终端 UI 输出。"""

import os
import re

from api_client import MODEL, OPENROUTER_KEY
from mcp_manager import MCPManager
from theme import BOLD, DIM, GREEN, RED, RESET


def separator() -> str:
    return f"{DIM}{'─' * min(os.get_terminal_size().columns, 80)}{RESET}"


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


def print_status(cfg, mcp: MCPManager | None, mcp_errors: list[str]) -> None:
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
