import json
import os

from config.normalize import NormalizedHook, NormalizedMCPServer, NormalizedSkill
from config.adapters.common import (
    expand_path,
    normalize_hook_entries,
    scan_skill_dirs,
)

SOURCE = "codex"


def skill_paths(cwd: str) -> list[tuple[str, str]]:
    return [
        (SOURCE, expand_path("~/.agents/skills")),
        (SOURCE, os.path.join(cwd, ".agents/skills")),
    ]


def discover_skills(cwd: str) -> list[NormalizedSkill]:
    return scan_skill_dirs(skill_paths(cwd))


def load_hooks(cwd: str) -> list[NormalizedHook]:
    paths = [
        expand_path("~/.codex/hooks.json"),
        os.path.join(cwd, ".codex/hooks.json"),
        os.path.join(cwd, "hooks/hooks.json"),
    ]
    hooks: list[NormalizedHook] = []
    for path in paths:
        if not os.path.isfile(path):
            continue
        try:
            with open(path) as f:
                data = json.load(f)
        except (OSError, json.JSONDecodeError):
            continue
        hooks.extend(normalize_hook_entries(data.get("hooks", {}), SOURCE, cwd, flat=False))
    return hooks


def load_mcp_servers(cwd: str) -> list[NormalizedMCPServer]:
    """Codex uses TOML in config.toml; JSON MCP loading handled in loader if present."""
    paths = [
        expand_path("~/.codex/mcp.json"),
        os.path.join(cwd, ".codex/mcp.json"),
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
        from config.adapters.common import parse_mcp_servers_json

        servers.extend(parse_mcp_servers_json(data, SOURCE))
    return servers
