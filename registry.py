from __future__ import annotations

"""统一工具注册表：内置工具 + MCP 工具。"""

from hooks import HookRunner
from mcp_manager import MCPManager
from config.normalize import NormalizedSkill
from skills import find_skill_matches, list_skills_text, load_skill_body
from tools_builtin import TOOLS


def _builtin_schema() -> list[dict]:
    """把内置 Python 工具签名转换成 Anthropic 兼容的 schema。

    模型并不会直接看到 Python 函数，它看到的是一份 JSON schema，
    里面会说明工具名、用途和参数格式。
    """
    result = []
    for name, (description, params, _fn) in TOOLS.items():
        properties = {}
        required = []
        for param_name, param_type in params.items():
            is_optional = param_type.endswith("?")
            base_type = param_type.rstrip("?")
            properties[param_name] = {
                "type": "integer" if base_type == "number" else base_type
            }
            if not is_optional:
                required.append(param_name)
        result.append(
            {
                "name": name,
                "description": description,
                "input_schema": {
                    "type": "object",
                    "properties": properties,
                    "required": required,
                },
            }
        )
    return result


def _skill_schemas(skills: list[NormalizedSkill] | None = None) -> list[dict]:
    """把 skills 暴露成模型可以直接调用的工具。

    skill 本身不是可执行代码，但把它做成工具后，模型就能在合适的
    时机主动发现并加载它，而不是只靠用户手动命令。
    """
    if skills is None:
        return []
    return [
        {
            "name": "list_skills",
            "description": "List available skills with ids, names, sources, and descriptions",
            "input_schema": {"type": "object", "properties": {}, "required": []},
        },
        {
            "name": "load_skill",
            "description": "Load the full body of a relevant skill by id, name, or path",
            "input_schema": {
                "type": "object",
                "properties": {
                    "skill": {"type": "string"},
                },
                "required": ["skill"],
            },
        },
    ]


def make_schema(
    mcp: MCPManager | None = None,
    skills: list[NormalizedSkill] | None = None,
) -> list[dict]:
    """按我们希望模型看到的顺序，组装完整的工具列表。"""
    schemas = _builtin_schema()
    schemas.extend(_skill_schemas(skills))
    if mcp:
        schemas.extend(mcp.tool_schemas())
    return schemas


def run_tool(
    name: str,
    args: dict,
    *,
    hooks: HookRunner | None = None,
    mcp: MCPManager | None = None,
    skills: list[NormalizedSkill] | None = None,
) -> str:
    """分发工具调用到内置工具、skills 或 MCP，并包一层 hooks。

    这是每个工具请求的执行闸门：先让 hooks 有机会改写或阻止调用，
    再把请求路由到正确的后端。
    """
    if hooks:
        args, deny = hooks.before_tool(name, args)
        if deny:
            return f"error: {deny}"
        if args is None:
            return "error: denied by hook"

    try:
        if name == "list_skills":
            return list_skills_text(skills or [])
        if name == "load_skill":
            if not skills:
                return "error: no skills available"
            query = args.get("skill", "")
            matches = find_skill_matches(skills, query)
            if not matches:
                return f"error: skill not found: {query}"
            if len(matches) > 1:
                options = "\n".join(
                    f"- {skill.id} | {skill.name} [{skill.source}] — {skill.path}" for skill in matches[:10]
                )
                return f"error: skill query matched multiple skills:\n{options}"
            skill = matches[0]
            return load_skill_body(skill.path)
        if name in TOOLS:
            result = TOOLS[name][2](args)
        elif mcp and name.startswith("mcp__"):
            result = mcp.call(name, args)
        else:
            return f"error: unknown tool {name}"
    except Exception as err:
        result = f"error: {err}"

    if hooks:
        hooks.after_tool(name, args, result)
    return result
