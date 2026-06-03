#!/usr/bin/env python3
from __future__ import annotations

"""
nanocode - minimal coding agent CLI

Supports Skills / Hooks / MCP configs from Cursor, Claude Code, and Codex.
"""

import json
import os
import re
import urllib.request

from config.loader import load_all
from hooks import HookRunner, list_hooks_text
from mcp_manager import MCPManager
from registry import make_schema, run_tool
from skills import build_system_prompt, list_skills_text, load_skill_body
from theme import BLUE, BOLD, CYAN, DIM, GREEN, RED, RESET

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


def call_api(messages, system_prompt, mcp: MCPManager | None, skills):
    """把当前对话和工具清单一起发给模型。

    模型只有在请求里看见工具定义，才知道自己能用哪些工具，
    所以这个函数就是聊天循环和工具执行之间的桥梁。
    """
    request = urllib.request.Request(
        API_URL,
        data=json.dumps(
            {
                "model": MODEL,
                "max_tokens": 8192,
                "system": system_prompt,
                "messages": messages,
                "tools": make_schema(mcp, skills),
            }
        ).encode(),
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
    response = urllib.request.urlopen(request)
    return json.loads(response.read())


def separator():
    return f"{DIM}{'─' * min(os.get_terminal_size().columns, 80)}{RESET}"


def render_markdown(text):
    return re.sub(r"\*\*(.+?)\*\*", f"{BOLD}\\1{RESET}", text)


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
    system_prompt = build_system_prompt(cwd, cfg.skills)
    print_status(cfg, mcp, mcp_errors)

    messages = []
    try:
        while True:
            try:
                print(separator())
                user_input = input(f"{BOLD}{BLUE}❯{RESET} ").strip()
                print(separator())
                if not user_input:
                    continue
                if user_input in ("/q", "exit"):
                    break
                if user_input == "/c":
                    # 清空对话只会丢掉历史消息，不会改变当前的 agent 配置。
                    messages = []
                    print(f"{GREEN}⏺ Cleared conversation{RESET}")
                    continue
                if user_input == "/skills":
                    print(list_skills_text(cfg.skills))
                    continue
                if user_input == "/hooks":
                    print(list_hooks_text(cfg.hooks))
                    continue
                if user_input.startswith("/skill "):
                    # 手动加载 skill 适合用户已经知道接下来应该用哪个技能。
                    name = user_input.split(maxsplit=1)[1]
                    match = next((s for s in cfg.skills if s.name == name or s.id == name), None)
                    if not match:
                        print(f"{RED}⏺ Skill not found: {name}{RESET}")
                        continue
                    body = load_skill_body(match.path)
                    messages.append({"role": "user", "content": f"Use this skill:\n\n{body}"})
                    print(f"{GREEN}⏺ Loaded skill: {match.name}{RESET}")
                    continue

                if hook_runner:
                    # 在用户消息真正进入对话前，hooks 可以改写它或直接拦下。
                    user_input, deny_reason = hook_runner.before_prompt(user_input)
                    if deny_reason:
                        print(f"{RED}⏺ {deny_reason}{RESET}")
                        continue

                messages.append({"role": "user", "content": user_input})

                while True:
                    # 只要模型还在要工具，我们就继续循环；
                    # 一旦它开始正常输出文本，就说明这一轮可以结束了。
                    response = call_api(messages, system_prompt, mcp, cfg.skills)
                    content_blocks = response.get("content", [])
                    tool_results = []

                    for block in content_blocks:
                        if block["type"] == "text":
                            print(f"\n{CYAN}⏺{RESET} {render_markdown(block['text'])}")

                        if block["type"] == "tool_use":
                            # 模型选中了某个工具，并给出了参数。
                            # 我们在本地执行，再把结果回灌给模型继续推理。
                            tool_name = block["name"]
                            tool_args = block["input"]
                            preview_val = str(list(tool_args.values())[0])[:50] if tool_args else ""
                            print(
                                f"\n{GREEN}⏺ {tool_name.capitalize()}{RESET}({DIM}{preview_val}{RESET})"
                            )

                            result = run_tool(
                                tool_name,
                                tool_args,
                                hooks=hook_runner,
                                mcp=mcp,
                                skills=cfg.skills,
                            )
                            result_lines = result.split("\n")
                            preview = result_lines[0][:60]
                            if len(result_lines) > 1:
                                preview += f" ... +{len(result_lines) - 1} lines"
                            elif result_lines and len(result_lines[0]) > 60:
                                preview += "..."
                            print(f"  {DIM}⎿  {preview}{RESET}")

                            tool_results.append(
                                {
                                    "type": "tool_result",
                                    "tool_use_id": block["id"],
                                    "content": result,
                                }
                            )

                    messages.append({"role": "assistant", "content": content_blocks})
                    if not tool_results:
                        break
                    messages.append({"role": "user", "content": tool_results})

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
