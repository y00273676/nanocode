"""规划能力：复杂任务先出计划，执行中对照计划推进。

不做独立规划模块——只是 prompt 注入 + agent 循环里少量状态追踪。
计划本身存在于 messages 里，由模型读写。
"""

from __future__ import annotations

import re
from dataclasses import dataclass, field

from result_types import tool_result_is_failure

PLAN_OPEN = "[PLAN]"
PLAN_CLOSE = "[/PLAN]"


@dataclass
class PlanStep:
    """计划中的一个可追踪步骤。"""

    text: str
    status: str = "pending"


@dataclass
class PlanState:
    """会话级计划状态。"""

    status: str = "abandoned"
    steps: list[PlanStep] = field(default_factory=list)
    reason: str = ""

    def is_active(self) -> bool:
        return self.status == "active"

    def is_completed(self) -> bool:
        return self.status == "completed"

    def to_dict(self) -> dict:
        return {
            "status": self.status,
            "steps": [
                {"text": step.text, "status": step.status} for step in self.steps
            ],
            "reason": self.reason,
        }

    @classmethod
    def from_dict(cls, data: dict | None) -> PlanState:
        data = data or {}
        steps = [
            PlanStep(str(item.get("text", "")), str(item.get("status", "pending")))
            for item in data.get("steps", [])
            if isinstance(item, dict) and item.get("text")
        ]
        status = str(data.get("status", "abandoned"))
        if status not in {"active", "completed", "abandoned"}:
            status = "abandoned"
        return cls(status=status, steps=steps, reason=str(data.get("reason", "")))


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

CONTINUE_NUDGE = "[Plan check] Step completed. Update your plan if needed, then proceed to the next step."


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
    if re.search(
        r"\b(?:then|after|first|second|third|finally|next|also)\b", text, re.I
    ):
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


def _latest_plan_in_content(content: object) -> PlanState | None:
    """从一条 assistant 响应中提取最新计划。"""
    texts: list[str] = []
    if isinstance(content, str):
        texts.append(content)
    elif isinstance(content, list):
        texts.extend(
            block.get("text", "")
            for block in content
            if isinstance(block, dict) and block.get("type") == "text"
        )

    plans: list[PlanState] = []
    for text in texts:
        if PLAN_OPEN in text:
            plan = parse_plan(text)
            plans.append(plan)
    return plans[-1] if plans else None


def _latest_plan(messages: list[dict]) -> PlanState | None:
    """从历史消息中取得最后一条 assistant 计划。"""
    for message in reversed(messages):
        if message.get("role") != "assistant":
            continue
        plan = _latest_plan_in_content(message.get("content", ""))
        if plan is not None:
            return plan
    return None


def has_active_plan(messages: list[dict], plan_state: PlanState | None = None) -> bool:
    """按当前状态或最新计划判断是否存在活动计划。"""
    if plan_state is not None:
        return plan_state.is_active()
    latest = _latest_plan(messages)
    return latest is not None and latest.is_active()


def parse_plan(text: str) -> PlanState:
    """从模型文本解析最新计划和步骤状态。"""
    match = re.search(r"\[PLAN\](.*?)\[/PLAN\]", text, re.IGNORECASE | re.DOTALL)
    if not match:
        return PlanState()
    steps: list[PlanStep] = []
    for line in match.group(1).splitlines():
        line = line.strip()
        item = re.match(r"(?:[-*]|\d+[.)])\s*(?:\[([ x→~])\]\s*)?(.*)", line)
        if not item:
            continue
        text_value = item.group(2).strip()
        if not text_value:
            continue
        marker = item.group(1) or " "
        status = (
            "completed"
            if marker.lower() == "x"
            else "active"
            if marker == "→"
            else "pending"
        )
        steps.append(PlanStep(text_value, status))
    if not steps:
        return PlanState(status="active")
    status = (
        "completed" if all(step.status == "completed" for step in steps) else "active"
    )
    return PlanState(status=status, steps=steps)


def update_plan_state(state: PlanState, messages: list[dict]) -> PlanState:
    """只用当前 assistant 响应中的新计划更新状态。"""
    if not messages or messages[-1].get("role") != "assistant":
        return state
    latest = _latest_plan_in_content(messages[-1].get("content", ""))
    if latest is not None:
        state.status = latest.status
        state.steps = latest.steps
        state.reason = latest.reason
    return state


def format_plan(state: PlanState) -> str:
    """把计划状态格式化为终端可读文本。"""
    if not state.steps:
        return f"Plan: {state.status}"
    lines = [f"Plan: {state.status}"]
    for index, step in enumerate(state.steps, 1):
        marker = (
            "x"
            if step.status == "completed"
            else "→"
            if step.status == "active"
            else " "
        )
        lines.append(f"{index}. [{marker}] {step.text}")
    return "\n".join(lines)


def prepare_user_turn(
    user_input: str,
    messages: list[dict],
    plan_state: PlanState | None = None,
) -> str:
    """复杂任务且尚无计划时，注入 plan-first 提示。"""
    if is_complex_task(user_input) and not has_active_plan(messages, plan_state):
        return f"{user_input}\n\n{PLAN_FIRST_SUFFIX}"
    return user_input


def tool_result_failed(content: object) -> bool:
    """判断 tool_result 是否表示步骤失败。"""
    return tool_result_is_failure(content)


def after_tool_nudge(
    tool_results: list[dict],
    messages: list[dict],
    plan_state: PlanState | None = None,
) -> str | None:
    """工具执行后根据成败生成计划追踪提示，无则返回 None。"""
    if not has_active_plan(messages, plan_state):
        return None
    if any(tool_result_failed(tr) for tr in tool_results):
        return FAILURE_NUDGE
    return CONTINUE_NUDGE
