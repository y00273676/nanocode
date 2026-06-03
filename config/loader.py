from __future__ import annotations

"""从 Cursor、Claude Code 和 Codex 加载并合并 Skills / Hooks / MCP。"""

import os
from dataclasses import dataclass

from config.adapters import claude, codex, cursor
from config.normalize import NormalizedHook, NormalizedMCPServer, NormalizedSkill


@dataclass
class NanocodeConfig:
    skills: list[NormalizedSkill]
    hooks: list[NormalizedHook]
    mcp_servers: list[NormalizedMCPServer]
    providers: list[str]


def enabled_providers() -> list[str]:
    """从环境变量里读取 provider 顺序。

    provider 是按顺序合并的，所以这个顺序也会影响多个来源冲突时，
    最终到底谁覆盖谁。
    """
    raw = os.environ.get("NANOCODE_PROVIDERS", "cursor,claude,codex")
    return [p.strip() for p in raw.split(",") if p.strip()]


ADAPTERS = {
    "cursor": cursor,
    "claude": claude,
    "codex": codex,
}


def _merge_skills(items: list[NormalizedSkill]) -> list[NormalizedSkill]:
    """按 source + id 去重，保留最后看到的那个。

    这样项目本地的 skill 就能覆盖用户级 skill，而不用再做更复杂的
    优先级系统。
    """
    by_key: dict[str, NormalizedSkill] = {}
    for skill in items:
        by_key[f"{skill.source}:{skill.id}"] = skill
    return list(by_key.values())


def _merge_hooks(items: list[NormalizedHook]) -> list[NormalizedHook]:
    """保持 hook 顺序稳定，让执行顺序跟发现顺序一致。"""
    return items


def _merge_mcp(items: list[NormalizedMCPServer]) -> list[NormalizedMCPServer]:
    """按名称去重 MCP server，后读到的配置优先生效。"""
    by_name: dict[str, NormalizedMCPServer] = {}
    for server in items:
        by_name[server.name] = server
    return list(by_name.values())


def load_all(cwd: str | None = None) -> NanocodeConfig:
    """加载所有支持的 provider，并合并它们的 skills、hooks 和 MCP。

    这是启动时最主要的配置入口。它会把用户级和项目级、不同生态里的
    配置统一成一份归一化视图。
    """
    cwd = cwd or os.getcwd()
    providers = enabled_providers()
    skills: list[NormalizedSkill] = []
    hooks: list[NormalizedHook] = []
    mcp_servers: list[NormalizedMCPServer] = []

    for name in providers:
        adapter = ADAPTERS.get(name)
        if not adapter:
            continue
        skills.extend(adapter.discover_skills(cwd))
        hooks.extend(adapter.load_hooks(cwd))
        mcp_servers.extend(adapter.load_mcp_servers(cwd))

    return NanocodeConfig(
        skills=_merge_skills(skills),
        hooks=_merge_hooks(hooks),
        mcp_servers=_merge_mcp(mcp_servers),
        providers=providers,
    )
