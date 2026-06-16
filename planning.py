from __future__ import annotations

"""规划能力：复杂任务先出计划，执行中对照计划推进。

不做独立规划模块——只是 prompt 注入 + agent 循环里少量状态追踪。
计划本身存在于 messages 里，由模型读写。
"""

import json
import re

PLAN_OPEN = "[PLAN]"
PLAN_CLOSE = "[/PLAN]"

PLAN_FIRST_SUFFIX = f"""
This looks like a multi-step task. Before calling any tools:
1. Reply with a numbered plan (3–7 steps) wrapped in {PLAN_OPEN} ... {PLAN_CLOSE}.
2. Execute one step at a time; mark done steps [x] and the current step [→] when you update the plan.
3. If a step fails, revise the plan in place — do not restart from scratch.
""".strip()

FAILURE_NUDGE = (
    "[Plan check] A tool step failed. Review your plan, mark completed steps [x], "
    "adjust the failed step, then continue with the next action."
)

CONTINUE_NUDGE = (
    "[Plan check] Step completed. Update your plan if needed, then proceed to the next step."
)


def is_complex_task(text: str) -> bool:
    """启发式判断用户输入是否为多步骤复杂任务。"""
    text = text.strip()
    if len(text) < 25:
        return False

    if re.search(r"步骤|multi[- ]step|\bstep\s*\d", text, re.I):
        return True

    indicators = 0
    if re.search(r"(?:然后|接着|首先|其次|最后|并且|之后|再)", text):
        indicators += 1
    if re.search(r"\b(?:then|after|first|second|third|finally|next|also)\b", text, re.I):
        indicators += 1
    if re.search(r"\d+[.)]\s", text):
        indicators += 1

    actions = re.findall(
        r"(?:创建|写|运行|测试|修复|提交|配置|添加|实现|"
        r"create|write|run|test|fix|commit|add|setup|build|install)",
        text,
        re.I,
    )
    if len(actions) >= 2:
        indicators += 1
    if len(actions) >= 3:
        return True

    return indicators >= 2


def has_active_plan(messages: list[dict]) -> bool:
    """对话里是否已有带 [PLAN] 标记的计划。"""
    for msg in messages:
        if msg.get("role") != "assistant":
            continue
        content = msg.get("content", "")
        if isinstance(content, str) and PLAN_OPEN in content:
            return True
        if isinstance(content, list):
            for block in content:
                if block.get("type") == "text" and PLAN_OPEN in block.get("text", ""):
                    return True
    return False


def prepare_user_turn(user_input: str, messages: list[dict]) -> str:
    """复杂任务且尚无计划时，注入 plan-first 提示。"""
    if is_complex_task(user_input) and not has_active_plan(messages):
        return f"{user_input}\n\n{PLAN_FIRST_SUFFIX}"
    return user_input


def tool_result_failed(content: str) -> bool:
    """判断 tool_result 是否表示步骤失败。"""
    content = content.strip()
    if not content:
        return False
    if content.startswith("error:"):
        return True
    if content.startswith("{"):
        try:
            data = json.loads(content)
            return bool(data.get("error"))
        except json.JSONDecodeError:
            pass
    return False


def after_tool_nudge(tool_results: list[dict], messages: list[dict]) -> str | None:
    """工具执行后根据成败生成计划追踪提示，无则返回 None。"""
    if not has_active_plan(messages):
        return None
    if any(tool_result_failed(tr.get("content", "")) for tr in tool_results):
        return FAILURE_NUDGE
    return CONTINUE_NUDGE
