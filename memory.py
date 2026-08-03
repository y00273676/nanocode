"""上下文记忆管理：sliding window + token budget 感知压缩。"""

from __future__ import annotations

import json

from planning import parse_plan

# 保守估计，为 system prompt、tools schema 和模型回复留出余量
DEFAULT_TOKEN_BUDGET = 90_000
KEEP_RECENT_TURNS = 6
TOKEN_THRESHOLD_RATIO = 0.85
SUMMARY_HEADER = "[Earlier conversation summary"
SUMMARY_SECTIONS = (
    "[User constraints]",
    "[Modified files]",
    "[Test results]",
    "[Key decisions]",
    "[Remaining steps]",
)


def estimate_tokens(messages: list[dict]) -> int:
    """粗略估算 messages 的 token 数（字符数 / 4）。"""
    return sum(_message_chars(msg) for msg in messages) // 4


def maybe_compress(
    messages: list[dict],
    *,
    token_budget: int = DEFAULT_TOKEN_BUDGET,
    keep_recent_turns: int = KEEP_RECENT_TURNS,
    threshold_ratio: float = TOKEN_THRESHOLD_RATIO,
    reserved_tokens: int = 0,
    force: bool = False,
) -> list[dict]:
    """接近 token 上限或轮次过多时，压缩早期对话为一条摘要消息。"""
    if not messages:
        return messages

    tokens = estimate_tokens(messages) + reserved_tokens
    threshold = int(token_budget * threshold_ratio)
    user_turns = _count_user_turns(messages)
    if not force and tokens < threshold and user_turns <= keep_recent_turns:
        return messages

    target_tokens = 1 if force else max(1, token_budget - reserved_tokens)
    split_idx = _split_index(messages, keep_recent_turns, target_tokens=target_tokens)
    if split_idx <= 0:
        return messages

    summary = _summarize_messages(messages[:split_idx])
    return [{"role": "user", "content": summary}, *messages[split_idx:]]


def _message_chars(msg: dict) -> int:
    content = msg.get("content", "")
    if isinstance(content, str):
        return len(content)
    if isinstance(content, list):
        return len(json.dumps(content, ensure_ascii=False))
    return 0


def _count_user_turns(messages: list[dict]) -> int:
    return sum(
        1
        for msg in messages
        if msg.get("role") == "user" and isinstance(msg.get("content"), str)
    )


def _split_index(
    messages: list[dict],
    keep_recent_turns: int,
    *,
    target_tokens: int | None = None,
) -> int:
    """按预算选择摘要边界，并保留最近若干轮作为最低上下文。"""
    user_indices = [
        i
        for i, msg in enumerate(messages)
        if msg.get("role") == "user" and isinstance(msg.get("content"), str)
    ]
    if len(user_indices) <= keep_recent_turns and target_tokens is None:
        return 0
    minimum_split = (
        user_indices[-keep_recent_turns] if len(user_indices) > keep_recent_turns else 0
    )
    if target_tokens is None:
        return minimum_split

    candidates = [0, *user_indices[1:]]
    for candidate in candidates:
        if estimate_tokens(messages[candidate:]) <= target_tokens:
            return max(candidate, minimum_split)
    return minimum_split


def _summarize_messages(messages: list[dict]) -> str:
    """把早期对话压成固定字段摘要，不额外调 LLM。"""
    constraints: list[str] = []
    modified_files: list[str] = []
    test_results: list[str] = []
    decisions: list[str] = []
    remaining_steps: list[str] = []
    latest_plan = None
    for msg in messages:
        role = msg.get("role", "")
        content = msg.get("content", "")

        if role == "user" and isinstance(content, str):
            existing_summary = _parse_summary_sections(content)
            if existing_summary is None:
                constraints.append(_preview_text(content, 300))
            else:
                constraints.extend(existing_summary["[User constraints]"])
                modified_files.extend(existing_summary["[Modified files]"])
                test_results.extend(existing_summary["[Test results]"])
                decisions.extend(existing_summary["[Key decisions]"])
                remaining_steps.extend(existing_summary["[Remaining steps]"])
        elif role == "user" and isinstance(content, list):
            for block in content:
                if block.get("type") == "tool_result":
                    result_text = _content_text(block.get("content", ""))
                    if any(
                        word in result_text.lower()
                        for word in ("test", "pytest", "unittest", "failed", "passed")
                    ):
                        test_results.append(_preview_text(result_text, 240))
        elif role == "assistant" and isinstance(content, list):
            for block in content:
                if block.get("type") == "text":
                    text = block.get("text", "")
                    if "[PLAN]" in text:
                        latest_plan = parse_plan(text)
                    else:
                        decisions.append(_preview_text(text, 240))
                elif block.get("type") == "tool_use":
                    tool_name = block.get("name", "")
                    args = block.get("input", {})
                    if (
                        isinstance(args, dict)
                        and args.get("path")
                        and tool_name in {"write", "edit", "patch"}
                    ):
                        modified_files.append(str(args["path"]))

    if latest_plan is not None:
        remaining_steps = [
            step.text for step in latest_plan.steps if step.status != "completed"
        ]

    sections = {
        "[User constraints]": constraints,
        "[Modified files]": modified_files,
        "[Test results]": test_results,
        "[Key decisions]": decisions,
        "[Remaining steps]": remaining_steps,
    }
    lines = ["[Earlier conversation summary — compressed to save context]"]
    for section in SUMMARY_SECTIONS:
        lines.append(section)
        items = _unique(sections[section])
        if items:
            lines.extend(f"- {item}" for item in items)
        elif section == "[Remaining steps]":
            lines.append("- None recorded")

    return "\n".join(lines)


def _parse_summary_sections(content: str) -> dict[str, list[str]] | None:
    """解析已有固定分区摘要，供重复压缩时继承历史。"""
    if SUMMARY_HEADER not in content:
        return None

    sections = {section: [] for section in SUMMARY_SECTIONS}
    current_section: str | None = None
    for raw_line in content.splitlines():
        line = raw_line.strip()
        if line in sections:
            current_section = line
            continue
        if current_section is None or not line.startswith("-"):
            continue
        item = line[1:].strip()
        if item and item != "None recorded":
            sections[current_section].append(item)
    return sections


def _content_text(content) -> str:
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return " ".join(
            str(block.get("text", "")) for block in content if isinstance(block, dict)
        )
    return str(content)


def _unique(items: list[str]) -> list[str]:
    result: list[str] = []
    seen: set[str] = set()
    for item in items:
        if item and item not in seen:
            seen.add(item)
            result.append(item)
    return result


def _preview_text(text: str, limit: int) -> str:
    compact = text.replace("\n", " ").strip()
    if len(compact) <= limit:
        return compact
    return compact[:limit] + "..."
