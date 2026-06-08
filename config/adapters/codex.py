import os

from config.adapters.common import ConfigAdapter, expand_path


class CodexAdapter(ConfigAdapter):
    def __init__(self):
        super().__init__("codex")

    def skill_dirs(self, cwd: str) -> list[tuple[str, str]]:
        return [
            (self.source, expand_path("~/.agents/skills")),
            (self.source, os.path.join(cwd, ".agents/skills")),
        ]

    def hooks_config_paths(self, cwd: str) -> list[tuple[str, str]]:
        return [
            (expand_path("~/.codex/hooks.json"), cwd),
            (os.path.join(cwd, ".codex/hooks.json"), cwd),
            (os.path.join(cwd, "hooks/hooks.json"), cwd),
        ]

    def mcp_config_paths(self, cwd: str) -> list[str]:
        return [
            expand_path("~/.codex/mcp.json"),
            os.path.join(cwd, ".codex/mcp.json"),
        ]

    def hooks_flat(self) -> bool:
        return False


# 模块级实例，保持和 loader.py 的接口兼容
adapter = CodexAdapter()
discover_skills = adapter.discover_skills
load_hooks = adapter.load_hooks
load_mcp_servers = adapter.load_mcp_servers
