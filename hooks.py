from __future__ import annotations

"""Hook 运行器：统一 Cursor / Claude Code / Codex 的事件格式。"""

import json
import os
import subprocess

from config.adapters.common import matcher_matches
from config.normalize import NormalizedHook
from tool_types import Tool


def list_hooks_text(hooks: list[NormalizedHook]) -> str:
    """给 `/hooks` 命令输出已加载的 hooks。

    这主要是一个排查工具，方便确认当前到底发现了哪些 hooks，
    以及它们的作用范围是不是符合预期。
    """
    if not hooks:
        return "No hooks found."
    lines = []
    for hook in hooks:
        matcher = f" | matcher={hook.matcher}" if hook.matcher else ""
        scope = hook.cwd or "-"
        lines.append(
            f"  {hook.event} [{hook.source}] — {hook.command}{matcher}"
        )
        lines.append(f"    cwd={scope} timeout={hook.timeout or 30} fail_closed={hook.fail_closed}")
    return "\n".join(lines)


class HookRunner:
    def __init__(self, hooks: list[NormalizedHook], *, project_cwd: str):
        self.hooks = hooks
        self.project_cwd = project_cwd
        self._warned = False

    def _matching(self, event: str, match_value: str) -> list[NormalizedHook]:
        """只返回事件和 matcher 都匹配当前步骤的 hooks。"""
        return [
            h
            for h in self.hooks
            if h.event == event and matcher_matches(h.matcher, match_value)
        ]

    def _normalize_result(self, stdout: str, stderr: str) -> dict | None:
        """把 hook 输出整理成一个小而稳定的字典。

        hook 脚本不一定每次都完美输出 JSON；如果它只吐了纯文本，
        我们也会把它当成 agent 消息保留下来，让用户看得见。
        """
        text = stdout.strip()
        if not text:
            return None
        try:
            parsed = json.loads(text)
        except json.JSONDecodeError:
            return {"agent_message": text}
        if isinstance(parsed, dict):
            return parsed
        if isinstance(parsed, str):
            return {"agent_message": parsed}
        return {"agent_message": json.dumps(parsed)}

    def _run_one(self, hook: NormalizedHook, payload: dict) -> dict | None:
        # hooks 是用户可控命令，所以第一次执行前要先做一次信任确认。
        if not os.environ.get("NANOCODE_TRUST_HOOKS") and not self._warned:
            print(
                "\033[33m⏺ hooks loaded; set NANOCODE_TRUST_HOOKS=1 to acknowledge\033[0m"
            )
            self._warned = True

        cwd = hook.cwd or self.project_cwd
        try:
            proc = subprocess.run(
                hook.command,
                shell=True,
                input=json.dumps(payload),
                capture_output=True,
                text=True,
                timeout=hook.timeout or 30,
                cwd=cwd,
            )
        except subprocess.TimeoutExpired:
            if hook.fail_closed:
                return {"permission": "deny", "agent_message": "hook timed out"}
            return None
        except OSError as err:
            if hook.fail_closed:
                return {"permission": "deny", "agent_message": str(err)}
            return None

        if proc.returncode == 2:
            return {"permission": "deny", "agent_message": proc.stderr or "hook denied"}
        if proc.returncode != 0 and hook.fail_closed:
            return {
                "permission": "deny",
                "agent_message": proc.stderr or f"hook exit {proc.returncode}",
            }

        return self._normalize_result(proc.stdout or "", proc.stderr or "")

    def run(self, event: str, payload: dict, *, match_value: str = "") -> dict:
        """执行某个事件对应的 hooks，并合并它们的副作用。

        同一个事件可能会触发多个 hook。我们会按顺序合并它们的 JSON 输出，
        如果某个 hook 明确拒绝执行，就会立刻停止。
        """
        merged: dict = {}
        # 把内部事件名放进 payload，方便 hook 脚本自己判断当前是哪个回调。
        payload = {**payload, "event": event, "cwd": self.project_cwd}
        for hook in self._matching(event, match_value):
            result = self._run_one(hook, payload)
            if not result:
                continue
            merged.update(result)
            if result.get("permission") == "deny":
                break
        return merged

    def session_start(self) -> None:
        self.run("session_start", {"cwd": self.project_cwd}, match_value="")

    def session_end(self) -> None:
        self.run("session_end", {"cwd": self.project_cwd}, match_value="")

    def before_prompt(self, prompt: str) -> tuple[str, str | None]:
        """在用户文本进入对话前，先跑 prompt 提交 hooks。

        hook 可以：
        - 原样放行
        - 改写 prompt
        - 直接拒绝，并给出可读原因
        """
        result = self.run(
            "user_prompt_submit",
            {"prompt": prompt, "cwd": self.project_cwd},
            match_value=prompt,
        )
        if result.get("permission") == "deny":
            reason = result.get("agent_message") or result.get("user_message") or "denied by hook"
            return prompt, reason
        updated = result.get("prompt") or result.get("updatedPrompt")
        return (updated if updated else prompt), None

    def before_tool(self, tool: Tool, args: dict) -> tuple[dict | None, str | None]:
        """工具执行前的 hook 路由。

        根据 tool.category 决定触发哪些专用回调，同时总会触发通用的 pre_tool_use。
        这样不用再用字符串匹配判断工具类型。
        """
        match_value = tool.name

        # 根据工具类别触发专用回调
        if tool.category == "shell":
            shell_result = self.run(
                "before_shell",
                {"command": args.get("cmd", ""), "cwd": self.project_cwd},
                match_value=args.get("cmd", ""),
            )
            if shell_result.get("permission") == "deny":
                return None, shell_result.get("agent_message", "denied by hook")

        if tool.category in ("file", "read"):
            read_result = self.run(
                "before_read",
                {"path": args.get("path", ""), "tool": tool.name},
                match_value="Read",
            )
            if read_result.get("permission") == "deny":
                return None, read_result.get("agent_message", "denied by hook")

        if tool.category == "mcp":
            mcp_result = self.run(
                "before_mcp",
                {"tool": tool.name, "input": args},
                match_value=tool.name,
            )
            if mcp_result.get("permission") == "deny":
                return None, mcp_result.get("agent_message", "denied by hook")

        # 通用的 pre_tool_use 总会触发
        result = self.run(
            "pre_tool_use",
            {"tool": tool.name, "input": args},
            match_value=match_value,
        )
        if result.get("permission") == "deny":
            return None, result.get("agent_message", "denied by hook")
        updated = result.get("updatedInput") or result.get("input")
        if isinstance(updated, dict):
            return updated, None
        return args, None

    def after_tool(self, tool: Tool, args: dict, result: str) -> None:
        """工具执行后的 hook 路由。

        都是尽力而为，主要用于审计、轻量防护，或者做一些后续联动。
        """
        payload = {"tool": tool.name, "input": args, "result": result}
        self.run("post_tool_use", payload, match_value=tool.name)

        # 根据工具类别触发专用回调
        if tool.category == "shell":
            self.run(
                "after_shell",
                {"command": args.get("cmd", ""), "output": result},
                match_value=args.get("cmd", ""),
            )
        if tool.category in ("file", "read") and tool.name in ("write", "edit"):
            self.run(
                "after_edit",
                {"path": args.get("path", ""), "tool": tool.name},
                match_value=tool.name,
            )
        if tool.category == "mcp":
            self.run("after_mcp", payload, match_value=tool.name)
        if isinstance(result, str) and result.startswith("error:"):
            self.run(
                "post_tool_use_failure",
                {**payload, "error": result},
                match_value=tool.name,
            )
