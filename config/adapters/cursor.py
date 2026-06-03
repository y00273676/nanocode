import json
import os

from config.normalize import NormalizedHook, NormalizedMCPServer, NormalizedSkill
from config.adapters.common import (
    expand_path,
    normalize_hook_entries,
    parse_mcp_servers_json,
    scan_skill_dirs,
)

SOURCE = "cursor"


def skill_paths(cwd: str) -> list[tuple[str, str]]:
    return [
        (SOURCE, expand_path("~/.cursor/skills")),
        (SOURCE, os.path.join(cwd, ".cursor/skills")),
    ]


def discover_skills(cwd: str) -> list[NormalizedSkill]:
    return scan_skill_dirs(skill_paths(cwd), skip_substrings=["skills-cursor"])


def load_hooks(cwd: str) -> list[NormalizedHook]:
    paths = [
        (expand_path("~/.cursor/hooks.json"), cwd),
        (os.path.join(cwd, ".cursor/hooks.json"), cwd),
    ]
    hooks: list[NormalizedHook] = []
    for path, hook_cwd in paths:
        if not os.path.isfile(path):
            continue
        try:
            with open(path) as f:
                data = json.load(f)
        except (OSError, json.JSONDecodeError):
            continue
        hooks.extend(normalize_hook_entries(data.get("hooks", {}), SOURCE, hook_cwd, flat=True))
    return hooks


def load_mcp_servers(cwd: str) -> list[NormalizedMCPServer]:
    paths = [
        expand_path("~/.cursor/mcp.json"),
        os.path.join(cwd, ".cursor/mcp.json"),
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
