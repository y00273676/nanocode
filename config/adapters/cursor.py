import os

from config.adapters.common import ConfigAdapter, expand_path


class CursorAdapter(ConfigAdapter):
    def __init__(self):
        super().__init__("cursor")

    def skill_dirs(self, cwd: str) -> list[tuple[str, str]]:
        return [
            (self.source, expand_path("~/.cursor/skills")),
            (self.source, os.path.join(cwd, ".cursor/skills")),
        ]

    def hooks_config_paths(self, cwd: str) -> list[tuple[str, str]]:
        return [
            (expand_path("~/.cursor/hooks.json"), cwd),
            (os.path.join(cwd, ".cursor/hooks.json"), cwd),
        ]

    def mcp_config_paths(self, cwd: str) -> list[str]:
        return [
            expand_path("~/.cursor/mcp.json"),
            os.path.join(cwd, ".cursor/mcp.json"),
        ]

    def skill_skip_substrings(self) -> list[str]:
        return ["skills-cursor"]

    def hooks_flat(self) -> bool:
        return True


# 模块级实例，保持和 loader.py 的接口兼容
adapter = CursorAdapter()
discover_skills = adapter.discover_skills
load_hooks = adapter.load_hooks
load_mcp_servers = adapter.load_mcp_servers
