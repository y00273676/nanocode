from __future__ import annotations

"""Agent 循环与工具批处理。"""

from concurrent.futures import ThreadPoolExecutor

from cli_ui import print_tool_result
from hooks import HookRunner
from memory import maybe_compress
from planning import after_tool_nudge, prepare_user_turn
from registry import ToolRegistry
from retry import MAX_RETRIES
from snapshots import SnapshotRecorder
from tool_types import RetryableError


def run_tool_batch(
    registry: ToolRegistry,
    tool_blocks: list[dict],
    *,
    hooks: HookRunner | None,
    store: SnapshotRecorder,
) -> list[dict]:
    """并行执行同一轮的所有 tool_use，并按原始顺序返回 tool_result。"""
    if not tool_blocks:
        return []

    store.begin_batch()

    def execute(block: dict) -> tuple[str, str]:
        result = registry.run(block["name"], block["input"], hooks=hooks)
        return block["id"], result

    try:
        if len(tool_blocks) == 1:
            pairs = [execute(tool_blocks[0])]
        else:
            with ThreadPoolExecutor(max_workers=min(len(tool_blocks), 8)) as pool:
                pairs = list(pool.map(execute, tool_blocks))
        store.commit_batch()
    except Exception:
        store.discard_batch()
        raise

    results_by_id = dict(pairs)
    tool_results = []
    for block in tool_blocks:
        result = results_by_id[block["id"]]
        print_tool_result(block["name"], block["input"], result)
        tool_results.append(
            {
                "type": "tool_result",
                "tool_use_id": block["id"],
                "content": result,
            }
        )
    return tool_results


def run_agent_turn(
    *,
    registry: ToolRegistry,
    messages: list[dict],
    system_prompt: str,
    tools_schema: list[dict],
    hook_runner: HookRunner | None,
    store: SnapshotRecorder,
    call_api,
    render_markdown,
) -> None:
    """执行一轮 agent 内层循环，直到模型不再请求工具。"""
    while True:
        messages[:] = maybe_compress(messages)
        try:
            response = call_api(messages, system_prompt, tools_schema)
        except RetryableError as err:
            from theme import RED, RESET

            print(f"{RED}⏺ API failed after {MAX_RETRIES} retries: {err}{RESET}")
            break

        content_blocks = response.get("content", [])
        tool_blocks = [b for b in content_blocks if b["type"] == "tool_use"]

        from theme import CYAN, RESET

        for block in content_blocks:
            if block["type"] == "text":
                print(f"\n{CYAN}⏺{RESET} {render_markdown(block['text'])}")

        tool_results = run_tool_batch(
            registry,
            tool_blocks,
            hooks=hook_runner,
            store=store,
        )

        messages.append({"role": "assistant", "content": content_blocks})
        if not tool_results:
            break
        messages.append({"role": "user", "content": tool_results})
        nudge = after_tool_nudge(tool_results, messages)
        if nudge:
            messages.append({"role": "user", "content": nudge})


def prepare_and_append_user_message(
    messages: list[dict],
    user_input: str,
) -> None:
    messages.append({
        "role": "user",
        "content": prepare_user_turn(user_input, messages),
    })
