from __future__ import annotations

"""给 Cursor / Claude Code / Codex 适配器共用的解析辅助函数。"""

import glob as globlib
import os
import re

from config.normalize import NormalizedHook, NormalizedMCPServer, NormalizedSkill

# 外部事件名 -> 内部事件名
EVENT_MAP = {
    "sessionstart": "session_start",
    "sessionend": "session_end",
    "beforesubmitprompt": "user_prompt_submit",
    "beforepromptsubmit": "user_prompt_submit",
    "beforeprompt": "user_prompt_submit",
    "userpromptsubmit": "user_prompt_submit",
    "pretooluse": "pre_tool_use",
    "posttooluse": "post_tool_use",
    "posttoolusefailure": "post_tool_use_failure",
    "beforeshellexecution": "before_shell",
    "beforeshellexec": "before_shell",
    "aftershellexecution": "after_shell",
    "aftershellexec": "after_shell",
    "beforereadfile": "before_read",
    "beforeread": "before_read",
    "afterfileedit": "after_edit",
    "afteredit": "after_edit",
    "beforemcpexecution": "before_mcp",
    "aftermcpexecution": "after_mcp",
    "permissionrequest": "before_mcp",
}


def expand_path(path: str) -> str:
    return os.path.abspath(os.path.expanduser(path))


def parse_frontmatter(content: str) -> tuple[dict[str, str], str]:
    """把 SKILL.md 拆成元数据和正文。"""
    if not content.startswith("---"):
        return {}, content
    end = content.find("\n---", 3)
    if end == -1:
        return {}, content
    meta: dict[str, str] = {}
    for line in content[3:end].strip().splitlines():
        if ":" not in line:
            continue
        key, val = line.split(":", 1)
        meta[key.strip()] = val.strip().strip("\"'")
    body = content[end + 4 :].lstrip("\n")
    return meta, body


def scan_skill_dirs(
    paths: list[tuple[str, str]],
    *,
    skip_substrings: list[str] | None = None,
) -> list[NormalizedSkill]:
    """在一组目录里寻找 skills，并把它们归一化成统一结构。"""
    skills: list[NormalizedSkill] = []
    seen: set[str] = set()
    skip_substrings = skip_substrings or []

    for source, base in paths:
        if not os.path.isdir(base):
            continue
        if any(part in base for part in skip_substrings):
            continue
        for skill_md in globlib.glob(os.path.join(base, "*", "SKILL.md")):
            skill_dir = os.path.dirname(skill_md)
            skill_id = os.path.basename(skill_dir)
            dedupe_key = f"{source}:{skill_id}"
            if dedupe_key in seen:
                continue
            try:
                content = open(skill_md).read()
            except OSError:
                continue
            meta, _body = parse_frontmatter(content)
            body = _body.strip()
            name = meta.get("name", skill_id)
            description = meta.get("description") or ""
            if not description:
                for line in body.splitlines():
                    candidate = line.strip().lstrip("#").strip()
                    if candidate:
                        description = candidate[:140]
                        break
            if not description:
                description = "No description"
            seen.add(dedupe_key)
            skills.append(
                NormalizedSkill(
                    id=skill_id,
                    name=name,
                    description=description,
                    path=os.path.abspath(skill_md),
                    source=source,
                )
            )
    return skills


def normalize_event_name(external: str) -> str:
    """把 provider 自己的 hook 名称映射成我们内部使用的事件名。"""
    return EVENT_MAP.get(external.lower().replace("_", ""), external.lower())


def _hook_from_entry(entry: dict, event: str, source: str, cwd: str) -> NormalizedHook | None:
    """把一条原始 hook 配置转换成我们统一的 dataclass。"""
    command = entry.get("command")
    if not command:
        return None
    return NormalizedHook(
        event=event,
        command=command,
        matcher=entry.get("matcher"),
        timeout=entry.get("timeout"),
        fail_closed=bool(entry.get("failClosed") or entry.get("fail_closed")),
        source=source,
        cwd=cwd,
    )


def normalize_hook_entries(
    hooks_obj: dict,
    source: str,
    cwd: str,
    *,
    flat: bool,
) -> list[NormalizedHook]:
    """flat=True 表示 Cursor（hook 定义直接放顶层）；flat=False 表示 Claude/Codex 的嵌套 hooks。"""
    result: list[NormalizedHook] = []
    for external_event, definitions in hooks_obj.items():
        event = normalize_event_name(external_event)
        if isinstance(definitions, dict):
            definitions = [definitions]
        if not isinstance(definitions, list):
            continue
        for definition in definitions:
            if not isinstance(definition, dict):
                continue
            if definition.get("enabled") is False:
                continue
            if flat:
                hook = _hook_from_entry(definition, event, source, cwd)
                if hook:
                    result.append(hook)
                continue
            nested = definition.get("hooks", [definition])
            matcher = definition.get("matcher")
            if not isinstance(nested, list):
                continue
            for entry in nested:
                if not isinstance(entry, dict):
                    continue
                if entry.get("type") == "prompt":
                    continue
                if entry.get("enabled") is False:
                    continue
                hook = _hook_from_entry(entry, event, source, cwd)
                if hook:
                    if matcher and not hook.matcher:
                        hook.matcher = matcher
                    result.append(hook)
    return result


def parse_mcp_servers_json(data: dict, source: str) -> list[NormalizedMCPServer]:
    """把 provider 特定的 JSON 文件里的 MCP 定义归一化。"""
    servers: list[NormalizedMCPServer] = []
    for name, cfg in data.get("mcpServers", {}).items():
        if not isinstance(cfg, dict):
            continue
        servers.append(
            NormalizedMCPServer(
                name=name,
                command=cfg.get("command"),
                args=list(cfg.get("args") or []),
                env={k: str(v) for k, v in (cfg.get("env") or {}).items()},
                url=cfg.get("url"),
                source=source,
            )
        )
    return servers


def matcher_matches(matcher: str | None, value: str) -> bool:
    """判断 hook 的 matcher 是否匹配当前工具或 prompt。"""
    if not matcher:
        return True
    try:
        return bool(re.search(matcher, value, re.IGNORECASE))
    except re.error:
        return matcher.lower() in value.lower()
