"""skills 的发现、加载，以及系统提示词组装。"""

import glob as globlib
import os

from config.adapters.common import expand_path
from config.normalize import NormalizedSkill
from errors import ToolError
from fs_utils import safe_read


def load_instructions(cwd: str) -> str:
    """加载会长期影响 agent 行为的仓库说明。

    这些文件会被当成更高优先级的本地约束，通常会写项目规范、
    安全规则，或者工作区里的额外说明。
    """
    parts: list[str] = []

    instruction_files = [
        expand_path("~/.codex/AGENTS.md"),
        os.path.join(cwd, "AGENTS.md"),
        os.path.join(cwd, "CLAUDE.md"),
    ]
    for path in instruction_files:
        if os.path.isfile(path):
            try:
                parts.append(
                    f"<!-- {os.path.basename(path)} -->\n{safe_read(path).strip()}"
                )
            except (OSError, ToolError):
                pass

    rule_globs = [
        os.path.join(cwd, ".cursor/rules/*.mdc"),
        os.path.join(cwd, ".claude/rules/*.md"),
    ]
    for pattern in rule_globs:
        for path in sorted(globlib.glob(pattern)):
            try:
                parts.append(f"<!-- {path} -->\n{safe_read(path).strip()}")
            except (OSError, ToolError):
                pass

    return "\n\n".join(parts)


def format_skills_catalog(skills: list[NormalizedSkill]) -> str:
    """
    把 skills 列表整理成适合放进系统提示词的简短目录。

    系统提示词里会告诉模型有哪些 skill、它们放在哪儿，
    这样模型后面才知道自己能加载什么。
    """
    if not skills:
        return ""
    lines = [
        "下面这些是可用的 skills。相关时请用 Read 工具读取对应的 skill 文件。",
        "",
        "<available_skills>",
    ]
    for skill in skills:
        lines.append("  <skill>")
        lines.append(f"    <name>{skill.name}</name>")
        lines.append(f"    <description>{skill.description}</description>")
        lines.append(f"    <location>{skill.path}</location>")
        lines.append(f"    <source>{skill.source}</source>")
        lines.append("  </skill>")
    lines.append("</available_skills>")
    return "\n".join(lines)


def load_skill_body(path: str) -> str:
    """读取完整的 SKILL.md 内容，方便注入对话上下文。"""
    return open(path).read()


def find_skill_matches(
    skills: list[NormalizedSkill], query: str
) -> list[NormalizedSkill]:
    """按 id、名称、描述或路径，找到最可能的 skill。

    这里支持模糊匹配，因为大家通常更记得 skill 大概是做什么，
    而不是它精确的目录名。
    """
    needle = query.strip().lower()
    if not needle:
        return []

    exact = [
        skill
        for skill in skills
        if skill.id.lower() == needle
        or skill.name.lower() == needle
        or skill.path.lower() == needle
    ]
    if exact:
        return exact

    partial = [
        skill
        for skill in skills
        if needle in skill.id.lower()
        or needle in skill.name.lower()
        or needle in skill.description.lower()
        or needle in skill.path.lower()
    ]
    return partial


def build_system_prompt(cwd: str, skills: list[NormalizedSkill]) -> str:
    """构建基础系统提示词，并附上本地说明和 skills 上下文。"""
    parts = [
        f"Concise coding assistant. cwd: {cwd}",
        (
            "For multi-step work, keep a numbered plan in [PLAN]...[/PLAN] tags, "
            "execute one step at a time, and revise the plan when steps fail."
        ),
    ]
    instructions = load_instructions(cwd)
    if instructions:
        parts.append("\n## Project instructions\n" + instructions)
    catalog = format_skills_catalog(skills)
    if catalog:
        parts.append(
            "\n## Skills\n"
            "Use the `list_skills` tool to inspect available skills, and `load_skill` to load a relevant one before acting.\n"
            + catalog
        )
    return "\n".join(parts)


def list_skills_text(skills: list[NormalizedSkill]) -> str:
    """给 `/skills` 命令输出 skills 列表。"""
    if not skills:
        return "No skills found."
    lines = []
    for skill in skills:
        lines.append(
            f"  {skill.id} | {skill.name} [{skill.source}] — {skill.description}"
        )
        lines.append(f"    {skill.path}")
    return "\n".join(lines)
