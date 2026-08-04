"""Hook 运行器：统一 Cursor / Claude Code / Codex 的事件格式。"""

from __future__ import annotations

import json
import os
import subprocess
from typing import Any

from config.adapters.common import matcher_matches
from config.normalize import NormalizedHook
from result_types import tool_result_is_failure
from sandbox import OSIsolationUnavailable, SandboxPolicy, SandboxViolation
from tool_spec import HookBinding, Tool


def list_hooks_text(hooks: list[NormalizedHook]) -> str:
    """给 `/hooks` 命令输出已加载的 hooks。"""
    if not hooks:
        return "No hooks found."
    lines = []
    for hook in hooks:
        matcher = f" | matcher={hook.matcher}" if hook.matcher else ""
        scope = hook.cwd or "-"
        lines.append(f"  {hook.event} [{hook.source}] — {hook.command}{matcher}")
        lines.append(
            f"    cwd={scope} timeout={hook.timeout or 30} fail_closed={hook.fail_closed}"
        )
    return "\n".join(lines)


def _binding_match_value(binding: HookBinding, tool: Tool, args: dict) -> str:
    if binding.match_literal:
        return binding.match_literal
    if binding.match_arg:
        return str(args.get(binding.match_arg, ""))
    return tool.name


def _binding_payload(
    binding: HookBinding,
    tool: Tool,
    args: dict,
    *,
    project_cwd: str,
    result: str = "",
) -> dict:
    event = binding.event
    if event == "before_shell":
        return {"command": args.get("cmd", ""), "cwd": project_cwd}
    if event == "before_read":
        return {"path": args.get("path", ""), "tool": tool.name}
    if event == "before_mcp":
        return {"tool": tool.name, "input": args}
    if event == "after_shell":
        return {"command": args.get("cmd", ""), "output": result}
    if event == "after_edit":
        return {"path": args.get("path", ""), "tool": tool.name}
    if event == "after_mcp":
        return {"tool": tool.name, "input": args, "result": result}
    return {"tool": tool.name, "input": args, "result": result}


class HookRunner:
    def __init__(
        self,
        hooks: list[NormalizedHook],
        *,
        project_cwd: str,
        sandbox: SandboxPolicy | None = None,
    ):
        self.hooks = hooks
        self.project_cwd = project_cwd
        self.sandbox = sandbox
        self._warned = False

    def _matching(self, event: str, match_value: str) -> list[NormalizedHook]:
        return [
            h
            for h in self.hooks
            if h.event == event and matcher_matches(h.matcher, match_value)
        ]

    def _normalize_result(self, stdout: str, stderr: str) -> dict | None:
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
        if os.environ.get("NANOCODE_TRUST_HOOKS") != "1":
            if not self._warned:
                print(
                    "\033[33m⏺ hooks disabled; set NANOCODE_TRUST_HOOKS=1 to enable\033[0m"
                )
                self._warned = True
            return None

        cwd = hook.cwd or self.project_cwd
        try:
            if self.sandbox is not None:
                self.sandbox.check_command(hook.command)
                cwd = self.sandbox.resolve_path(cwd) if self.sandbox.enabled else cwd
                process_kwargs: dict[str, Any] = self.sandbox.child_process_kwargs(
                    cwd=cwd
                )
                command = None
                if self.sandbox.os_isolation.strip().lower() != "none":
                    command = self.sandbox.wrap_os_command(
                        ["/bin/sh", "-lc", hook.command],
                        cwd=process_kwargs.get("cwd", cwd),
                        env=process_kwargs.get("env", dict(os.environ)),
                    )
                if command:
                    process_kwargs["shell"] = False
                    process_kwargs.setdefault("cwd", cwd)
            else:
                process_kwargs = {"cwd": cwd}
                command = None
            proc = subprocess.run(
                command or hook.command,
                shell=not bool(command),
                input=json.dumps(payload),
                capture_output=True,
                text=True,
                timeout=hook.timeout or 30,
                **process_kwargs,
            )
        except OSIsolationUnavailable as err:
            return {"permission": "deny", "agent_message": str(err)}
        except SandboxViolation as err:
            if hook.fail_closed:
                return {"permission": "deny", "agent_message": str(err)}
            return None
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
        merged: dict = {}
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
        result = self.run(
            "user_prompt_submit",
            {"prompt": prompt, "cwd": self.project_cwd},
            match_value=prompt,
        )
        if result.get("permission") == "deny":
            reason = (
                result.get("agent_message")
                or result.get("user_message")
                or "denied by hook"
            )
            return prompt, reason
        updated = result.get("prompt") or result.get("updatedPrompt")
        return (updated if updated else prompt), None

    def _run_declared_hooks(
        self,
        bindings: list[HookBinding],
        tool: Tool,
        args: dict,
        *,
        result: str = "",
    ) -> tuple[dict | None, str | None]:
        for binding in bindings:
            payload = _binding_payload(
                binding,
                tool,
                args,
                project_cwd=self.project_cwd,
                result=result,
            )
            match_value = _binding_match_value(binding, tool, args)
            hook_result = self.run(binding.event, payload, match_value=match_value)
            if hook_result.get("permission") == "deny":
                return None, hook_result.get("agent_message", "denied by hook")
        return args, None

    def before_tool(self, tool: Tool, args: dict) -> tuple[dict | None, str | None]:
        updated_args, deny = self._run_declared_hooks(tool.before_hooks, tool, args)
        if deny:
            return None, deny
        if updated_args is None:
            return None, "denied by hook"
        args = updated_args

        result = self.run(
            "pre_tool_use",
            {"tool": tool.name, "input": args},
            match_value=tool.name,
        )
        if result.get("permission") == "deny":
            return None, result.get("agent_message", "denied by hook")
        updated = result.get("updatedInput") or result.get("input")
        if isinstance(updated, dict):
            return updated, None
        return args, None

    def after_tool(self, tool: Tool, args: dict, result: str) -> None:
        payload = {"tool": tool.name, "input": args, "result": result}
        self.run("post_tool_use", payload, match_value=tool.name)

        self._run_declared_hooks(tool.after_hooks, tool, args, result=result)

        if tool_result_is_failure(result):
            self.run(
                "post_tool_use_failure",
                {**payload, "error": result},
                match_value=tool.name,
            )
