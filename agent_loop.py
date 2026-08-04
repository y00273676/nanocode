"""Agent 循环与工具批处理。"""

from __future__ import annotations

from collections.abc import Callable
from concurrent.futures import ThreadPoolExecutor
from typing import cast

from cli_ui import print_tool_result
from hooks import HookRunner
from memory import estimate_tokens, maybe_compress
from metrics import Metrics
from model_provider import ModelProvider
from planning import PlanState, after_tool_nudge, prepare_user_turn, update_plan_state
from registry import ToolRegistry
from result_types import ToolResult
from retry import MAX_RETRIES
from runtime_control import CancellationToken, RuntimeBudget, RuntimeController
from snapshots import SnapshotRecorder
from tool_types import RetryableError
from trace_logger import TraceLogger, new_correlation_id, payload_summary


def run_tool_batch(
    registry: ToolRegistry,
    tool_blocks: list[dict],
    *,
    hooks: HookRunner | None,
    store: SnapshotRecorder,
    metrics: Metrics | None = None,
    trace: TraceLogger | None = None,
    cancellation: CancellationToken | None = None,
    result_observer: Callable[[list[ToolResult]], object] | None = None,
    task_id: str | None = None,
    turn_id: str | None = None,
) -> list[dict]:
    """只并行执行连续的安全工具，并按原始顺序返回 tool_result。"""
    if not tool_blocks:
        return []

    store.begin_batch()
    batch_id = new_correlation_id("batch")

    def execute(block: dict) -> tuple[str, ToolResult]:
        if cancellation and cancellation.cancelled:
            return block["id"], ToolResult.fatal(
                "cancelled", "Tool execution cancelled"
            )
        if trace:
            trace.tool_start(
                task_id=task_id,
                turn_id=turn_id,
                batch_id=batch_id,
                tool=block["name"],
                tool_use_id=block["id"],
                input_value=block["input"],
            )
        on_retry: Callable[[int, float, RetryableError], None] | None = None
        if trace:
            trace_logger = trace

            def retry_observer(attempt: int, delay: float, err: RetryableError) -> None:
                trace_logger.retry(
                    task_id=task_id,
                    turn_id=turn_id,
                    batch_id=batch_id,
                    tool=block["name"],
                    tool_use_id=block["id"],
                    attempt=attempt,
                    delay_sec=delay,
                    error=err,
                )

            on_retry = retry_observer

        approval_context = {
            key: value
            for key, value in {
                "task_id": task_id,
                "turn_id": turn_id,
                "tool_use_id": block["id"],
            }.items()
            if isinstance(value, str)
        }
        audited_run = getattr(registry, "run_result_with_audit", None)
        if callable(audited_run):
            result = cast(
                ToolResult,
                audited_run(
                    block["name"],
                    block["input"],
                    hooks=hooks,
                    on_retry=on_retry,
                    approval_context=approval_context,
                ),
            )
        else:
            result = registry.run_result(block["name"], block["input"], hooks=hooks)
        if trace:
            trace.tool_end(
                task_id=task_id,
                turn_id=turn_id,
                batch_id=batch_id,
                tool=block["name"],
                tool_use_id=block["id"],
                result=result,
            )
        return block["id"], result

    def execute_safe_group(blocks: list[dict]) -> list[tuple[str, ToolResult]]:
        if not blocks:
            return []
        if len(blocks) == 1:
            return [execute(blocks[0])]
        pool = ThreadPoolExecutor(max_workers=min(len(blocks), 8))
        try:
            return list(pool.map(execute, blocks))
        except KeyboardInterrupt:
            if cancellation:
                cancellation.cancel()
            raise
        finally:
            pool.shutdown(wait=True)

    pairs: list[tuple[str, ToolResult]] = []
    executed_pairs: list[tuple[str, ToolResult]] = []
    results_complete = False
    rollback_attempted = False
    rollback_succeeded = False
    try:
        safe_group: list[dict] = []
        for block in tool_blocks:
            tool = registry.get(block["name"])
            if tool and tool.parallel_safe and hooks is None:
                safe_group.append(block)
                continue
            pairs.extend(execute_safe_group(safe_group))
            safe_group = []
            pairs.append(execute(block))
        pairs.extend(execute_safe_group(safe_group))
        executed_pairs = list(pairs)
        results_complete = True
        if any(result.is_failure() for _, result in pairs):
            rollback = getattr(store, "rollback_batch", None)
            rollback_attempted = True
            failed_tool_ids = [
                tool_use_id for tool_use_id, result in pairs if result.is_failure()
            ]
            if rollback:
                if trace:
                    trace.rollback(
                        "start",
                        task_id=task_id,
                        turn_id=turn_id,
                        batch_id=batch_id,
                        caused_by_tool_ids=failed_tool_ids,
                    )
                try:
                    rollback()
                except Exception as err:
                    if trace:
                        trace.rollback(
                            "failed",
                            task_id=task_id,
                            turn_id=turn_id,
                            batch_id=batch_id,
                            caused_by_tool_ids=failed_tool_ids,
                            error=err,
                        )
                    raise
                rolled_back = True
                rollback_succeeded = True
                if trace:
                    trace.rollback(
                        "completed",
                        task_id=task_id,
                        turn_id=turn_id,
                        batch_id=batch_id,
                        caused_by_tool_ids=failed_tool_ids,
                    )
            else:
                store.discard_batch()
                rolled_back = False
                if trace:
                    trace.rollback(
                        "discarded",
                        task_id=task_id,
                        turn_id=turn_id,
                        batch_id=batch_id,
                        caused_by_tool_ids=failed_tool_ids,
                    )
            if rolled_back:
                block_names = {block["id"]: block["name"] for block in tool_blocks}
                rolled_back_pairs: list[tuple[str, ToolResult]] = []
                for tool_use_id, result in pairs:
                    tool = registry.get(block_names[tool_use_id])
                    if result.ok and tool and tool.side_effects.write_args:
                        result = ToolResult.fatal(
                            "rolled_back",
                            "Tool completed, but its file changes were rolled back because another tool in this batch failed.",
                            suggestion="Fix the failed tool and retry the file change.",
                            metadata={"rolled_back": True},
                        )
                    rolled_back_pairs.append((tool_use_id, result))
                pairs = rolled_back_pairs
        else:
            store.commit_batch()
    except BaseException:
        if cancellation:
            cancellation.cancel()
        if not rollback_attempted:
            rollback = getattr(store, "rollback_batch", None)
            rollback_attempted = True
            if rollback:
                rollback()
            else:
                store.discard_batch()
        if (
            metrics
            and results_complete
            and any(result.is_failure() for _, result in executed_pairs)
        ):
            metrics.record_tools(
                [result for _, result in executed_pairs],
                rollback_succeeded=rollback_succeeded,
            )
        raise

    results_by_id = dict(pairs)
    tool_results = []
    for block in tool_blocks:
        result = results_by_id[block["id"]]
        rendered = result.to_model_text()
        print_tool_result(block["name"], block["input"], rendered)
        tool_result = result.to_message_block(block["id"])
        tool_results.append(tool_result)
    if metrics:
        metrics.record_tools(
            [result for _, result in executed_pairs],
            rollback_succeeded=rollback_succeeded,
        )
    if result_observer:
        result_observer([result for _, result in executed_pairs])
    return tool_results


def run_agent_turn(
    *,
    registry: ToolRegistry,
    messages: list[dict],
    system_prompt: str,
    tools_schema: list[dict],
    hook_runner: HookRunner | None,
    store: SnapshotRecorder,
    call_api=None,
    render_markdown: Callable[[str], str] | None = None,
    model_provider: ModelProvider | None = None,
    plan_state: PlanState | None = None,
    metrics: Metrics | None = None,
    trace: TraceLogger | None = None,
    checkpoint: Callable[[], None] | None = None,
    runtime: RuntimeController | None = None,
    cancellation: CancellationToken | None = None,
    task_id: str | None = None,
) -> bool:
    """执行一轮 agent 内层循环，直到模型不再请求工具。"""
    render = render_markdown or (lambda text: text)
    runtime = runtime or RuntimeBudget().controller()
    cancellation = cancellation or CancellationToken()

    def stop(termination) -> bool:
        if trace:
            trace.record("runtime_terminated", **termination.to_dict())
        if checkpoint:
            checkpoint()
        return False

    while True:
        turn_id = trace.turn_start(task_id) if trace and task_id else None
        termination = runtime.check_before_model(cancellation)
        if termination:
            return stop(termination)
        tools_schema[:] = registry.schema()
        reserved_tokens = (
            estimate_tokens(
                [
                    {"role": "system", "content": system_prompt},
                    {"role": "system", "content": tools_schema},
                ]
            )
            + 8192
        )
        messages[:] = maybe_compress(messages, reserved_tokens=reserved_tokens)
        streamed = False
        try:
            if metrics:
                metrics.record_api()
            if trace:
                trace.record(
                    "model_request",
                    task_id=task_id,
                    turn_id=turn_id,
                    message_count=len(messages),
                    tool_count=len(tools_schema),
                )
            if model_provider:
                from theme import CYAN, RESET

                set_retry_observer = getattr(model_provider, "set_retry_observer", None)
                if callable(set_retry_observer):
                    set_retry_observer(
                        (
                            lambda attempt, delay, err: (
                                trace.retry(
                                    task_id=task_id,
                                    turn_id=turn_id,
                                    tool="model",
                                    attempt=attempt,
                                    delay_sec=delay,
                                    error=err,
                                )
                                if trace
                                else None
                            )
                        )
                    )

                def on_text(text: str) -> None:
                    nonlocal streamed
                    streamed = True
                    print(
                        f"{CYAN}{render(text)}{RESET}",
                        end="",
                        flush=True,
                    )

                response = model_provider.complete(
                    messages,
                    system_prompt,
                    tools_schema,
                    on_text=on_text,
                )
            else:
                if call_api is None:
                    raise RuntimeError("no model provider configured")
                response = call_api(messages, system_prompt, tools_schema)
        except KeyboardInterrupt:
            cancellation.cancel()
            termination = runtime.check_before_model(cancellation)
            assert termination is not None
            return stop(termination)
        except RetryableError as err:
            if metrics:
                metrics.api_failures += 1
            if trace:
                trace.record(
                    "model_error",
                    task_id=task_id,
                    turn_id=turn_id,
                    error_summary=payload_summary(str(err)),
                    retryable=True,
                )
                if task_id and turn_id:
                    trace.turn_end(task_id, turn_id, completed=False)
            from theme import RED, RESET

            print(f"{RED}⏺ API failed after {MAX_RETRIES} retries: {err}{RESET}")
            return False

        content_blocks = response.get("content", [])
        if not isinstance(content_blocks, list):
            raise RuntimeError("model response content must be a list")
        if trace:
            trace.record(
                "model_response",
                task_id=task_id,
                turn_id=turn_id,
                stop_reason=response.get("stop_reason"),
                usage=response.get("usage") or {},
                content_blocks=len(content_blocks),
            )
        if metrics:
            metrics.record_usage(response.get("usage"))
        runtime.record_usage(response.get("usage"))
        content_blocks = [
            block
            for block in content_blocks
            if (
                isinstance(block, dict)
                and block.get("type") == "text"
                and isinstance(block.get("text"), str)
            )
            or (
                isinstance(block, dict)
                and block.get("type") == "tool_use"
                and isinstance(block.get("id"), str)
                and isinstance(block.get("name"), str)
                and isinstance(block.get("input"), dict)
            )
        ]
        tool_blocks = [block for block in content_blocks if block["type"] == "tool_use"]

        from theme import CYAN, RESET

        if not streamed:
            for block in content_blocks:
                if block["type"] == "text":
                    print(f"\n{CYAN}⏺{RESET} {render(block['text'])}")
        elif content_blocks:
            print()

        if tool_blocks:
            termination = runtime.check_before_model(cancellation)
            if termination:
                return stop(termination)
            termination = runtime.check_before_tools(tool_blocks)
            if termination:
                return stop(termination)
        try:
            tool_results = run_tool_batch(
                registry,
                tool_blocks,
                hooks=hook_runner,
                store=store,
                metrics=metrics,
                trace=trace,
                cancellation=cancellation,
                result_observer=runtime.record_tool_results if tool_blocks else None,
                task_id=task_id,
                turn_id=turn_id,
            )
        except KeyboardInterrupt:
            cancellation.cancel()
            termination = runtime.check_before_model(cancellation)
            assert termination is not None
            return stop(termination)

        messages.append({"role": "assistant", "content": content_blocks})
        if plan_state is not None:
            update_plan_state(plan_state, messages)
        if not tool_results:
            if trace and task_id and turn_id:
                trace.turn_end(task_id, turn_id, completed=True)
            return True
        messages.append({"role": "user", "content": tool_results})
        nudge = after_tool_nudge(tool_results, messages, plan_state=plan_state)
        if nudge:
            messages.append({"role": "user", "content": nudge})
        if checkpoint:
            checkpoint()
        if trace and task_id and turn_id:
            trace.turn_end(task_id, turn_id, completed=True)
        termination = runtime.check_before_model(cancellation)
        if termination:
            return stop(termination)


def prepare_and_append_user_message(
    messages: list[dict],
    user_input: str,
    plan_state: PlanState | None = None,
) -> None:
    messages.append(
        {
            "role": "user",
            "content": prepare_user_turn(user_input, messages, plan_state=plan_state),
        }
    )
