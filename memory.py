from __future__ import annotations

"""上下文记忆管理：sliding window + token budget 感知压缩。"""

import json

# 保守估计，为 system prompt、tools schema 和模型回复留出余量
DEFAULT_TOKEN_BUDGET = 90_000
KEEP_RECENT_TURNS = 6
TOKEN_THRESHOLD_RATIO = 0.85


def estimate_tokens(messages: list[dict]) -> int:
    """粗略估算 messages 的 token 数（字符数 / 4）。"""
    return sum(_message_chars(msg) for msg in messages) // 4


def maybe_compress(
    messages: list[dict],
    *,
    token_budget: int = DEFAULT_TOKEN_BUDGET,
    keep_recent_turns: int = KEEP_RECENT_TURNS,
    threshold_ratio: float = TOKEN_THRESHOLD_RATIO,
) -> list[dict]:
    """接近 token 上限或轮次过多时，压缩早期对话为一条摘要消息。"""
    if not messages:
        return messages

    tokens = estimate_tokens(messages)
    threshold = int(token_budget * threshold_ratio)
    user_turns = _count_user_turns(messages)
    if tokens < threshold and user_turns <= keep_recent_turns:
        return messages

    split_idx = _split_index(messages, keep_recent_turns)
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


def _split_index(messages: list[dict], keep_recent_turns: int) -> int:
    """保留最近 keep_recent_turns 轮用户输入及其后续 assistant/tool 链。"""
    user_indices = [
        i
        for i, msg in enumerate(messages)
        if msg.get("role") == "user" and isinstance(msg.get("content"), str)
    ]
    if len(user_indices) <= keep_recent_turns:
        return 0
    return user_indices[-keep_recent_turns]


def _summarize_messages(messages: list[dict]) -> str:
    """把早期对话压成文本摘要，不额外调 LLM。"""
    lines = ["[Earlier conversation summary — compressed to save context]"]
    for msg in messages:
        role = msg.get("role", "")
        content = msg.get("content", "")

        if role == "user" and isinstance(content, str):
            preview = _preview_text(content, 300)
            lines.append(f"- User: {preview}")
        elif role == "user" and isinstance(content, list):
            for block in content:
                if block.get("type") == "tool_result":
                    preview = _preview_text(str(block.get("content", "")), 150)
                    lines.append(f"- Tool result: {preview}")
        elif role == "assistant" and isinstance(content, list):
            for block in content:
                if block.get("type") == "text":
                    lines.append(f"- Assistant: {_preview_text(block.get('text', ''), 200)}")
                elif block.get("type") == "tool_use":
                    args_preview = json.dumps(block.get("input", {}), ensure_ascii=False)[:100]
                    lines.append(f"- Called {block.get('name')}({args_preview})")

    return "\n".join(lines)


def _preview_text(text: str, limit: int) -> str:
    compact = text.replace("\n", " ").strip()
    if len(compact) <= limit:
        return compact
    return compact[:limit] + "..."
