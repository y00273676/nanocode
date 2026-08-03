from __future__ import annotations

"""给 Cursor / Claude Code / Codex 适配器共用的解析辅助函数和基类。"""

import glob as globlib
import json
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


def _hook_from_entry(
    entry: dict, event: str, source: str, cwd: str
) -> NormalizedHook | None:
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
                headers={k: str(v) for k, v in (cfg.get("headers") or {}).items()},
                timeout=float(cfg.get("timeout") or 30),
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


def _read_json(path: str) -> dict | None:
    """安全读取 JSON 文件，失败返回 None。"""
    if not os.path.isfile(path):
        return None
    try:
        with open(path) as f:
            return json.load(f)
    except (OSError, json.JSONDecodeError):
        return None


class ConfigAdapter:
    """配置适配器的基类。

    三个 provider（Cursor/Claude/Codex）的配置结构大同小异，
    基类定义了模板方法，子类只需要覆盖差异部分（目录名、路径、格式）。
    """

    def __init__(self, source: str):
        self.source = source

    # ---- 子类需要覆盖的方法 ----

    def skill_dirs(self, cwd: str) -> list[tuple[str, str]]:
        """返回 skill 扫描目录列表。"""
        raise NotImplementedError

    def hooks_config_paths(self, cwd: str) -> list[tuple[str, str]]:
        """返回 hooks 配置文件路径列表，每项是 (config_path, hook_cwd)。"""
        raise NotImplementedError

    def mcp_config_paths(self, cwd: str) -> list[str]:
        """返回 MCP 配置文件路径列表。"""
        raise NotImplementedError

    def skill_skip_substrings(self) -> list[str]:
        """skill 扫描时需要跳过的路径子串。"""
        return []

    def hooks_flat(self) -> bool:
        """hooks 配置是否是 flat 格式（Cursor 是，Claude/Codex 不是）。"""
        return False

    # ---- 模板方法，子类通常不需要覆盖 ----

    def discover_skills(self, cwd: str) -> list[NormalizedSkill]:
        """扫描所有 skill 目录，返回归一化后的 skill 列表。"""
        return scan_skill_dirs(
            self.skill_dirs(cwd),
            skip_substrings=self.skill_skip_substrings(),
        )

    def load_hooks(self, cwd: str) -> list[NormalizedHook]:
        """从所有配置文件加载 hooks。"""
        hooks: list[NormalizedHook] = []
        for path, hook_cwd in self.hooks_config_paths(cwd):
            data = _read_json(path)
            if not data:
                continue
            hooks.extend(
                normalize_hook_entries(
                    data.get("hooks", {}),
                    self.source,
                    hook_cwd,
                    flat=self.hooks_flat(),
                )
            )
        return hooks

    def load_mcp_servers(self, cwd: str) -> list[NormalizedMCPServer]:
        """从所有配置文件加载 MCP server。"""
        servers: list[NormalizedMCPServer] = []
        for path in self.mcp_config_paths(cwd):
            data = _read_json(path)
            if not data:
                continue
            servers.extend(parse_mcp_servers_json(data, self.source))
        return servers
