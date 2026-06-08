import os

from config.adapters.common import ConfigAdapter, expand_path


class ClaudeAdapter(ConfigAdapter):
    def __init__(self):
        super().__init__("claude")

    def skill_dirs(self, cwd: str) -> list[tuple[str, str]]:
        return [
            (self.source, expand_path("~/.claude/skills")),
            (self.source, os.path.join(cwd, ".claude/skills")),
        ]

    def hooks_config_paths(self, cwd: str) -> list[tuple[str, str]]:
        # Claude 的 hooks 分布在 settings.json 和 hooks/hooks.json 两种文件里
        return [
            (expand_path("~/.claude/settings.json"), cwd),
            (os.path.join(cwd, ".claude/settings.json"), cwd),
            (os.path.join(cwd, "hooks/hooks.json"), cwd),
        ]

    def mcp_config_paths(self, cwd: str) -> list[str]:
        return [
            expand_path("~/.claude/.mcp.json"),
            expand_path("~/.claude/mcp.json"),
            os.path.join(cwd, ".mcp.json"),
        ]

    def hooks_flat(self) -> bool:
        return False


# 模块级实例，保持和 loader.py 的接口兼容
adapter = ClaudeAdapter()
discover_skills = adapter.discover_skills
load_hooks = adapter.load_hooks
load_mcp_servers = adapter.load_mcp_servers
