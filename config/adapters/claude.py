import json
import os

from config.normalize import NormalizedHook, NormalizedMCPServer, NormalizedSkill
from config.adapters.common import (
    expand_path,
    normalize_hook_entries,
    parse_mcp_servers_json,
    scan_skill_dirs,
)

SOURCE = "claude"


def skill_paths(cwd: str) -> list[tuple[str, str]]:
    return [
        (SOURCE, expand_path("~/.claude/skills")),
        (SOURCE, os.path.join(cwd, ".claude/skills")),
    ]


def discover_skills(cwd: str) -> list[NormalizedSkill]:
    return scan_skill_dirs(skill_paths(cwd))


def _load_settings_hooks(path: str, hook_cwd: str) -> list[NormalizedHook]:
    if not os.path.isfile(path):
        return []
    try:
        with open(path) as f:
            data = json.load(f)
    except (OSError, json.JSONDecodeError):
        return []
    return normalize_hook_entries(data.get("hooks", {}), SOURCE, hook_cwd, flat=False)


def load_hooks(cwd: str) -> list[NormalizedHook]:
    paths = [
        expand_path("~/.claude/settings.json"),
        os.path.join(cwd, ".claude/settings.json"),
        os.path.join(cwd, "hooks/hooks.json"),
    ]
    hooks: list[NormalizedHook] = []
    for path in paths:
        if path.endswith("hooks.json"):
            if not os.path.isfile(path):
                continue
            try:
                with open(path) as f:
                    data = json.load(f)
            except (OSError, json.JSONDecodeError):
                continue
            hooks.extend(normalize_hook_entries(data.get("hooks", {}), SOURCE, cwd, flat=False))
        else:
            hooks.extend(_load_settings_hooks(path, cwd))
    return hooks


def load_mcp_servers(cwd: str) -> list[NormalizedMCPServer]:
    paths = [
        expand_path("~/.claude/.mcp.json"),
        expand_path("~/.claude/mcp.json"),
        os.path.join(cwd, ".mcp.json"),
    ]
    servers: list[NormalizedMCPServer] = []
    for path in paths:
        if not os.path.isfile(path):
            continue
        try:
            with open(path) as f:
                data = json.load(f)
        except (OSError, json.JSONDecodeError):
            continue
        servers.extend(parse_mcp_servers_json(data, SOURCE))
    return servers
