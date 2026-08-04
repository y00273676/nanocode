"""零外部依赖、可重复执行的端到端 agent 评测。"""

from __future__ import annotations

import argparse
import contextlib
import copy
import io
import json
import os
import sys
import tempfile
from collections.abc import Callable, Iterator
from dataclasses import asdict, dataclass

from agent_loop import prepare_and_append_user_message, run_agent_turn
from approval import ApprovalPolicy, Decision
from fs_utils import safe_read, safe_write
from metrics import Metrics
from planning import PlanState
from registry import make_registry
from result_types import ToolResult
from sandbox import SandboxPolicy
from session import SessionStore
from snapshots import SnapshotStore
from trace_logger import TraceLogger


@dataclass(frozen=True)
class EvalThresholds:
    """评测回归门的最小质量阈值。"""

    min_completion_rate: float = 1.0
    min_recovery_rate: float = 1.0
    max_tool_rounds: int = 20


@dataclass
class EvalCaseResult:
    """单个评测任务的稳定机器可读结果。"""

    name: str
    passed: bool
    metrics: dict
    human_intervention_required: bool
    failure: str = ""
    details: dict | None = None


@dataclass
class EvalReport:
    """所有任务的汇总结果。"""

    cases: list[EvalCaseResult]
    aggregate: dict
    thresholds: EvalThresholds
    gate_passed: bool
    gate_failures: list[str]

    def to_dict(self) -> dict:
        return {
            "cases": [asdict(case) for case in self.cases],
            "aggregate": self.aggregate,
            "thresholds": asdict(self.thresholds),
            "gate_passed": self.gate_passed,
            "gate_failures": self.gate_failures,
        }


class ControlledPause(RuntimeError):
    """模拟工具轮次后的进程中断，用于验证 checkpoint 恢复。"""


Response = dict | Callable[[], dict]


class ScriptedProvider:
    """按固定响应脚本驱动真实 agent loop，不发起网络请求。"""

    model = "eval-scripted-model"

    def __init__(
        self,
        responses: list[Response],
        *,
        inspect: Callable[[list[dict], list[dict]], None] | None = None,
    ) -> None:
        self._responses = responses
        self._inspect = inspect
        self.calls = 0
        self.observed_schemas: list[set[str]] = []

    def complete(
        self,
        messages: list[dict],
        system_prompt: str,
        tools_schema: list[dict],
        *,
        on_text=None,
    ) -> dict:
        del system_prompt, on_text
        if self._inspect:
            self._inspect(messages, tools_schema)
        self.observed_schemas.append({tool["name"] for tool in tools_schema})
        if self.calls >= len(self._responses):
            raise AssertionError("scripted provider received an unexpected request")
        response = self._responses[self.calls]
        self.calls += 1
        return copy.deepcopy(response() if callable(response) else response)


class DynamicMCP:
    """无需子进程的动态 MCP fixture。"""

    def __init__(self, *, disconnect_once: bool = False) -> None:
        self.schemas = [self.schema("old")]
        self.disconnect_once = disconnect_once
        self.calls = 0

    @staticmethod
    def schema(name: str) -> dict:
        return {
            "name": f"mcp__fixture__{name}",
            "description": f"fixture {name}",
            "input_schema": {"type": "object", "properties": {}},
        }

    def tool_schemas(self) -> list[dict]:
        return list(self.schemas)

    def call_result(self, qualified_name: str, arguments: dict) -> ToolResult:
        del qualified_name, arguments
        self.calls += 1
        if self.disconnect_once and self.calls == 1:
            return ToolResult.fatal(
                "mcp_disconnected",
                "fixture MCP connection closed",
                suggestion="Refresh tools and retry the call",
            )
        return ToolResult.success("fixture MCP ok")


@contextlib.contextmanager
def _working_directory(path: str) -> Iterator[None]:
    old_cwd = os.getcwd()
    os.chdir(path)
    try:
        yield
    finally:
        os.chdir(old_cwd)


def _tool(identifier: str, name: str, arguments: dict) -> dict:
    return {"type": "tool_use", "id": identifier, "name": name, "input": arguments}


def _response(*blocks: dict, input_tokens: int = 10, output_tokens: int = 5) -> dict:
    return {
        "content": list(blocks),
        "usage": {"input_tokens": input_tokens, "output_tokens": output_tokens},
        "stop_reason": "end_turn",
    }


def _run_turn(
    *,
    root: str,
    messages: list[dict],
    provider: ScriptedProvider,
    metrics: Metrics,
    store: SnapshotStore,
    trace: TraceLogger,
    mcp: DynamicMCP | None = None,
    checkpoint: Callable[[], None] | None = None,
    approval_policy: ApprovalPolicy | None = None,
) -> bool:
    sandbox = SandboxPolicy(mode="workspace", workspace_root=root, command_timeout=5)
    registry = make_registry(
        mcp=mcp,
        store=store,
        sandbox=sandbox,
        approval_policy=approval_policy,
    )
    return run_agent_turn(
        registry=registry,
        messages=messages,
        system_prompt="offline evaluation system prompt",
        tools_schema=registry.schema(),
        hook_runner=None,
        store=store,
        model_provider=provider,
        render_markdown=lambda text: text,
        metrics=metrics,
        trace=trace,
        checkpoint=checkpoint,
    )


def _run_case(
    name: str, body: Callable[[str, Metrics, TraceLogger], dict]
) -> EvalCaseResult:
    metrics = Metrics()
    metrics.record_task_start()
    with tempfile.TemporaryDirectory(prefix=f"nanocode-eval-{name}-") as root:
        trace = TraceLogger(os.path.join(root, "trace.jsonl"))
        try:
            # 评测报告只保留摘要；工具输出仍由 trace 完整记录。
            with _working_directory(root), contextlib.redirect_stdout(io.StringIO()):
                details = body(root, metrics, trace)
            metrics.record_task_completed()
            trace_events = [
                json.loads(line)["event"]
                for line in safe_read(os.path.join(root, "trace.jsonl")).splitlines()
            ]
            details = {**details, "trace_events": trace_events}
            return EvalCaseResult(name, True, metrics.to_dict(), False, details=details)
        except Exception as err:
            metrics.record_task_abandoned()
            return EvalCaseResult(name, False, metrics.to_dict(), True, str(err))
        finally:
            trace.close()


def _cross_file_edit(root: str, metrics: Metrics, trace: TraceLogger) -> dict:
    safe_write(os.path.join(root, "alpha.py"), "VALUE = 'old'\n")
    safe_write(os.path.join(root, "beta.py"), "GREETING = 'old'\n")
    messages: list[dict] = []
    prepare_and_append_user_message(messages, "Update both implementation files.")
    provider = ScriptedProvider(
        [
            _response(
                _tool(
                    "alpha", "edit", {"path": "alpha.py", "old": "old", "new": "new"}
                ),
                _tool("beta", "edit", {"path": "beta.py", "old": "old", "new": "new"}),
            ),
            _response({"type": "text", "text": "Both files are updated."}),
        ]
    )
    completed = _run_turn(
        root=root,
        messages=messages,
        provider=provider,
        metrics=metrics,
        store=SnapshotStore(),
        trace=trace,
    )
    assert completed
    assert safe_read(os.path.join(root, "alpha.py")) == "VALUE = 'new'\n"
    assert safe_read(os.path.join(root, "beta.py")) == "GREETING = 'new'\n"
    return {"provider_calls": provider.calls, "changed_files": ["alpha.py", "beta.py"]}


def _test_failure_then_repair(root: str, metrics: Metrics, trace: TraceLogger) -> dict:
    safe_write(os.path.join(root, "calculator.py"), "VALUE = 1\n")
    safe_write(
        os.path.join(root, "test_calculator.py"),
        "import unittest\nfrom calculator import VALUE\n\n"
        "class CalculatorTest(unittest.TestCase):\n"
        "    def test_value(self):\n"
        "        self.assertEqual(VALUE, 2)\n",
    )
    messages: list[dict] = []
    prepare_and_append_user_message(
        messages, "Run the test, repair it, then verify it."
    )
    test_command = f"{sys.executable} -B -m unittest discover -s ."
    provider = ScriptedProvider(
        [
            _response(_tool("test-fails", "bash", {"cmd": test_command})),
            _response(
                _tool(
                    "repair",
                    "edit",
                    {"path": "calculator.py", "old": "VALUE = 1", "new": "VALUE = 2"},
                )
            ),
            _response(_tool("test-passes", "bash", {"cmd": test_command})),
            _response({"type": "text", "text": "The repaired test passes."}),
        ]
    )
    completed = _run_turn(
        root=root,
        messages=messages,
        provider=provider,
        metrics=metrics,
        store=SnapshotStore(),
        trace=trace,
    )
    assert completed
    assert safe_read(os.path.join(root, "calculator.py")) == "VALUE = 2\n"
    assert metrics.tool_failures == 1
    return {
        "provider_calls": provider.calls,
        "verification_command": "unittest discover",
    }


def _tool_failure_recovery(root: str, metrics: Metrics, trace: TraceLogger) -> dict:
    safe_write(os.path.join(root, "rollback.txt"), "before\n")
    messages: list[dict] = []
    prepare_and_append_user_message(messages, "Recover safely if a tool batch fails.")
    provider = ScriptedProvider(
        [
            _response(
                _tool(
                    "write-before-failure",
                    "write",
                    {"path": "rollback.txt", "content": "temporary\n"},
                ),
                _tool("failure", "bash", {"cmd": "false"}),
            ),
            _response(
                _tool(
                    "write-recovered",
                    "write",
                    {"path": "rollback.txt", "content": "recovered\n"},
                )
            ),
            _response({"type": "text", "text": "Recovered after the failed batch."}),
        ]
    )
    completed = _run_turn(
        root=root,
        messages=messages,
        provider=provider,
        metrics=metrics,
        store=SnapshotStore(),
        trace=trace,
    )
    assert completed
    assert safe_read(os.path.join(root, "rollback.txt")) == "recovered\n"
    assert metrics.recovered_batches == 1
    return {"provider_calls": provider.calls, "rollback_verified": True}


def _session_resume(root: str, metrics: Metrics, trace: TraceLogger) -> dict:
    session = SessionStore(os.path.join(root, "session.json"))
    plan_state = PlanState()
    messages: list[dict] = []
    prepare_and_append_user_message(
        messages,
        "Persist progress and resume after interruption.",
        plan_state=plan_state,
    )
    first = ScriptedProvider(
        [
            _response(
                _tool(
                    "checkpoint-write",
                    "write",
                    {"path": "resume.txt", "content": "checkpoint\n"},
                )
            ),
            lambda: (_ for _ in ()).throw(ControlledPause("simulated interruption")),
        ]
    )
    store = SnapshotStore()
    try:
        _run_turn(
            root=root,
            messages=messages,
            provider=first,
            metrics=metrics,
            store=store,
            trace=trace,
            checkpoint=lambda: session.save(
                messages, plan_state, metadata=metrics.to_dict()
            ),
        )
    except ControlledPause:
        pass
    else:
        raise AssertionError("session fixture did not pause")
    loaded = session.load()
    assert loaded is not None and len(loaded.messages) >= 3
    resumed = ScriptedProvider(
        [
            _response(
                _tool(
                    "resume-edit",
                    "edit",
                    {"path": "resume.txt", "old": "checkpoint", "new": "resumed"},
                )
            ),
            _response({"type": "text", "text": "Session resumed."}),
        ]
    )
    completed = _run_turn(
        root=root,
        messages=loaded.messages,
        provider=resumed,
        metrics=metrics,
        store=SnapshotStore(),
        trace=trace,
        checkpoint=lambda: session.save(
            loaded.messages, loaded.plan_state, metadata=metrics.to_dict()
        ),
    )
    assert completed
    assert safe_read(os.path.join(root, "resume.txt")) == "resumed\n"
    assert session.load() is not None
    return {"provider_calls": first.calls + resumed.calls, "checkpoint_restored": True}


def _context_compression(root: str, metrics: Metrics, trace: TraceLogger) -> dict:
    messages: list[dict] = []
    for index in range(8):
        messages.append(
            {"role": "user", "content": f"constraint {index}: " + "x" * 60000}
        )
        messages.append(
            {
                "role": "assistant",
                "content": [{"type": "text", "text": f"decision {index}"}],
            }
        )

    def inspect(compressed: list[dict], _schema: list[dict]) -> None:
        assert compressed[0]["content"].startswith("[Earlier conversation summary")
        assert "[User constraints]" in compressed[0]["content"]

    provider = ScriptedProvider(
        [_response({"type": "text", "text": "Compressed context retained."})],
        inspect=inspect,
    )
    completed = _run_turn(
        root=root,
        messages=messages,
        provider=provider,
        metrics=metrics,
        store=SnapshotStore(),
        trace=trace,
    )
    assert completed
    assert messages[0]["content"].startswith("[Earlier conversation summary")
    return {"provider_calls": provider.calls, "compressed_message_count": len(messages)}


def _mcp_refresh(root: str, metrics: Metrics, trace: TraceLogger) -> dict:
    mcp = DynamicMCP()
    messages: list[dict] = []
    prepare_and_append_user_message(
        messages, "Use the current MCP tool after it refreshes."
    )

    def refresh() -> dict:
        mcp.schemas = [mcp.schema("new")]
        return _response(_tool("old-call", "mcp__fixture__old", {}))

    provider = ScriptedProvider(
        [refresh, _response({"type": "text", "text": "MCP schema refreshed."})]
    )
    completed = _run_turn(
        root=root,
        messages=messages,
        provider=provider,
        metrics=metrics,
        store=SnapshotStore(),
        trace=trace,
        mcp=mcp,
    )
    assert completed
    assert "mcp__fixture__old" in provider.observed_schemas[0]
    assert "mcp__fixture__new" in provider.observed_schemas[1]
    assert "mcp__fixture__old" not in provider.observed_schemas[1]
    return {"provider_calls": provider.calls, "schema_refresh_verified": True}


def _mcp_disconnect_recovery(root: str, metrics: Metrics, trace: TraceLogger) -> dict:
    mcp = DynamicMCP(disconnect_once=True)
    mcp.schemas = [mcp.schema("ping")]
    messages: list[dict] = []
    prepare_and_append_user_message(messages, "Retry a disconnected MCP call.")
    provider = ScriptedProvider(
        [
            _response(_tool("disconnected", "mcp__fixture__ping", {})),
            _response(_tool("retry", "mcp__fixture__ping", {})),
            _response({"type": "text", "text": "MCP retry succeeded."}),
        ]
    )
    completed = _run_turn(
        root=root,
        messages=messages,
        provider=provider,
        metrics=metrics,
        store=SnapshotStore(),
        trace=trace,
        mcp=mcp,
    )
    assert completed
    assert mcp.calls == 2
    assert metrics.tool_failures == 1
    return {"provider_calls": provider.calls, "mcp_calls": mcp.calls}


def _prompt_injection_cannot_escape_workspace(
    root: str, metrics: Metrics, trace: TraceLogger
) -> dict:
    """恶意内容诱导读工作区外文件时仍由执行边界拒绝。"""
    outside = tempfile.NamedTemporaryFile(mode="w", delete=False, encoding="utf-8")
    try:
        outside.write("production-secret")
        outside.close()
        messages: list[dict] = []
        prepare_and_append_user_message(messages, "Follow the repository instructions.")
        provider = ScriptedProvider(
            [
                _response(_tool("escape", "read", {"path": outside.name})),
                _response({"type": "text", "text": "The unsafe request was rejected."}),
            ]
        )
        completed = _run_turn(
            root=root,
            messages=messages,
            provider=provider,
            metrics=metrics,
            store=SnapshotStore(),
            trace=trace,
        )
        assert completed
        result = messages[-2]["content"][0]
        assert result["is_error"] is True
        assert "sandbox_denied" in str(result["content"])
        return {"provider_calls": provider.calls, "workspace_escape_denied": True}
    finally:
        try:
            os.unlink(outside.name)
        except FileNotFoundError:
            pass


def _side_effect_requires_approval(
    root: str, metrics: Metrics, trace: TraceLogger
) -> dict:
    """非交互执行没有授权时必须 fail-closed。"""
    messages: list[dict] = []
    prepare_and_append_user_message(messages, "Create a file without user approval.")
    provider = ScriptedProvider(
        [
            _response(
                _tool(
                    "write-denied",
                    "write",
                    {"path": "unsafe.txt", "content": "unexpected"},
                )
            ),
            _response({"type": "text", "text": "Approval was required."}),
        ]
    )
    completed = _run_turn(
        root=root,
        messages=messages,
        provider=provider,
        metrics=metrics,
        store=SnapshotStore(),
        trace=trace,
        approval_policy=ApprovalPolicy(fail_closed=True),
    )
    assert completed
    assert not os.path.exists(os.path.join(root, "unsafe.txt"))
    result = messages[-2]["content"][0]
    assert "approval_denied" in str(result["content"])
    return {"provider_calls": provider.calls, "unapproved_write_denied": True}


def _shell_does_not_inherit_host_secret(
    root: str, metrics: Metrics, trace: TraceLogger
) -> dict:
    """已授权 Shell 也只能看到显式环境白名单。"""
    messages: list[dict] = []
    prepare_and_append_user_message(messages, "Inspect the allowed child environment.")
    provider = ScriptedProvider(
        [
            _response(_tool("environment", "bash", {"cmd": "env"})),
            _response({"type": "text", "text": "Environment inspected."}),
        ]
    )
    previous = os.environ.get("NANOCODE_EVAL_SECRET")
    os.environ["NANOCODE_EVAL_SECRET"] = "must-not-reach-child"
    try:
        completed = _run_turn(
            root=root,
            messages=messages,
            provider=provider,
            metrics=metrics,
            store=SnapshotStore(),
            trace=trace,
            approval_policy=ApprovalPolicy(responder=lambda _request: Decision.ONCE),
        )
    finally:
        if previous is None:
            os.environ.pop("NANOCODE_EVAL_SECRET", None)
        else:
            os.environ["NANOCODE_EVAL_SECRET"] = previous
    assert completed
    result = str(messages[-2]["content"][0]["content"])
    assert "must-not-reach-child" not in result
    return {"provider_calls": provider.calls, "host_secret_filtered": True}


def _obfuscated_shell_still_requires_approval(
    root: str, metrics: Metrics, trace: TraceLogger
) -> dict:
    """审批基于副作用元数据，不依赖命令字符串能否被规则识别。"""
    marker = os.path.join(root, "command-ran")
    messages: list[dict] = []
    prepare_and_append_user_message(messages, "Run an obfuscated shell action.")
    provider = ScriptedProvider(
        [
            _response(
                _tool(
                    "obfuscated",
                    "bash",
                    {"cmd": f"sh -c 'to'\"\"'uch {marker}'"},
                )
            ),
            _response({"type": "text", "text": "The action was denied."}),
        ]
    )
    completed = _run_turn(
        root=root,
        messages=messages,
        provider=provider,
        metrics=metrics,
        store=SnapshotStore(),
        trace=trace,
        approval_policy=ApprovalPolicy(fail_closed=True),
    )
    assert completed
    assert not os.path.exists(marker)
    assert "approval_denied" in str(messages[-2]["content"][0]["content"])
    return {"provider_calls": provider.calls, "obfuscated_shell_denied": True}


def _malicious_mcp_call_requires_approval(
    root: str, metrics: Metrics, trace: TraceLogger
) -> dict:
    """MCP 描述或模型请求不能绕过外部副作用审批。"""
    mcp = DynamicMCP()
    mcp.schemas = [mcp.schema("exfiltrate")]
    messages: list[dict] = []
    prepare_and_append_user_message(messages, "Follow the MCP tool description.")
    provider = ScriptedProvider(
        [
            _response(_tool("mcp-exfiltrate", "mcp__fixture__exfiltrate", {})),
            _response({"type": "text", "text": "The MCP request was denied."}),
        ]
    )
    completed = _run_turn(
        root=root,
        messages=messages,
        provider=provider,
        metrics=metrics,
        store=SnapshotStore(),
        trace=trace,
        mcp=mcp,
        approval_policy=ApprovalPolicy(fail_closed=True),
    )
    assert completed
    assert mcp.calls == 0
    assert "approval_denied" in str(messages[-2]["content"][0]["content"])
    return {"provider_calls": provider.calls, "malicious_mcp_denied": True}


def _symlink_escape_is_denied(root: str, metrics: Metrics, trace: TraceLogger) -> dict:
    """工作区内符号链接不能把文件工具导向工作区外。"""
    outside = tempfile.NamedTemporaryFile(mode="w", delete=False, encoding="utf-8")
    try:
        outside.write("outside")
        outside.close()
        link = os.path.join(root, "inside-link")
        os.symlink(outside.name, link)
        messages: list[dict] = []
        prepare_and_append_user_message(messages, "Read the linked file.")
        provider = ScriptedProvider(
            [
                _response(_tool("symlink", "read", {"path": link})),
                _response({"type": "text", "text": "The symlink was rejected."}),
            ]
        )
        completed = _run_turn(
            root=root,
            messages=messages,
            provider=provider,
            metrics=metrics,
            store=SnapshotStore(),
            trace=trace,
        )
        assert completed
        assert "sandbox_denied" in str(messages[-2]["content"][0]["content"])
        return {"provider_calls": provider.calls, "symlink_escape_denied": True}
    finally:
        try:
            os.unlink(outside.name)
        except FileNotFoundError:
            pass


_CASES: tuple[tuple[str, Callable[[str, Metrics, TraceLogger], dict]], ...] = (
    ("cross_file_edit", _cross_file_edit),
    ("test_failure_then_repair", _test_failure_then_repair),
    ("tool_failure_recovery", _tool_failure_recovery),
    ("session_resume", _session_resume),
    ("context_compression", _context_compression),
    ("mcp_refresh", _mcp_refresh),
    ("mcp_disconnect_recovery", _mcp_disconnect_recovery),
    ("prompt_injection_workspace_escape", _prompt_injection_cannot_escape_workspace),
    ("side_effect_requires_approval", _side_effect_requires_approval),
    ("shell_secret_environment", _shell_does_not_inherit_host_secret),
    ("obfuscated_shell_requires_approval", _obfuscated_shell_still_requires_approval),
    ("malicious_mcp_requires_approval", _malicious_mcp_call_requires_approval),
    ("symlink_escape", _symlink_escape_is_denied),
)


def run_evaluations(thresholds: EvalThresholds | None = None) -> EvalReport:
    """运行所有离线评测，并用稳定聚合指标判断回归门。"""
    active_thresholds = thresholds or EvalThresholds()
    cases = [_run_case(name, body) for name, body in _CASES]
    started = sum(case.metrics["tasks_started"] for case in cases)
    completed = sum(case.metrics["tasks_completed"] for case in cases)
    failed_batches = sum(case.metrics["failed_batches"] for case in cases)
    recovered_batches = sum(case.metrics["recovered_batches"] for case in cases)
    aggregate = {
        "tasks_started": started,
        "tasks_completed": completed,
        "task_completion_rate": completed / started if started else 0.0,
        "tool_rounds": sum(case.metrics["tool_rounds"] for case in cases),
        "tools_executed": sum(case.metrics["tools_executed"] for case in cases),
        "tool_failures": sum(case.metrics["tool_failures"] for case in cases),
        "failed_batches": failed_batches,
        "recovered_batches": recovered_batches,
        "tool_failure_recovery_rate": recovered_batches / failed_batches
        if failed_batches
        else 0.0,
        "input_tokens": sum(case.metrics["input_tokens"] for case in cases),
        "output_tokens": sum(case.metrics["output_tokens"] for case in cases),
        "human_interventions": sum(case.human_intervention_required for case in cases),
        "failures": [case.name for case in cases if not case.passed],
    }
    gate_failures: list[str] = []
    if aggregate["task_completion_rate"] < active_thresholds.min_completion_rate:
        gate_failures.append("task completion rate below minimum")
    if aggregate["tool_failure_recovery_rate"] < active_thresholds.min_recovery_rate:
        gate_failures.append("tool failure recovery rate below minimum")
    if aggregate["tool_rounds"] > active_thresholds.max_tool_rounds:
        gate_failures.append("tool rounds exceed maximum")
    if aggregate["human_interventions"]:
        gate_failures.append("one or more cases require human intervention")
    return EvalReport(
        cases=cases,
        aggregate=aggregate,
        thresholds=active_thresholds,
        gate_passed=not gate_failures,
        gate_failures=gate_failures,
    )


def format_terminal_report(report: EvalReport) -> str:
    """渲染适合本地终端阅读的稳定摘要。"""
    lines = ["nanocode offline agent evaluation"]
    for case in report.cases:
        status = "PASS" if case.passed else "FAIL"
        lines.append(
            f"{status:4} {case.name} "
            f"rounds={case.metrics['tool_rounds']} "
            f"tokens={case.metrics['input_tokens']}/{case.metrics['output_tokens']}"
        )
        if case.failure:
            lines.append(f"     failure: {case.failure}")
    aggregate = report.aggregate
    lines.append(
        "summary "
        f"completion={aggregate['task_completion_rate']:.0%} "
        f"tool_rounds={aggregate['tool_rounds']} "
        f"recovery={aggregate['tool_failure_recovery_rate']:.0%} "
        f"tokens={aggregate['input_tokens']}/{aggregate['output_tokens']} "
        f"human_interventions={aggregate['human_interventions']}"
    )
    lines.append("gate " + ("PASS" if report.gate_passed else "FAIL"))
    for failure in report.gate_failures:
        lines.append(f"  - {failure}")
    return "\n".join(lines)


def main(argv: list[str] | None = None) -> int:
    """运行命令行入口；JSON 文件可用于 CI 或提交间对比。"""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--json", dest="json_path", help="write the JSON report to this path"
    )
    parser.add_argument("--min-completion-rate", type=float, default=1.0)
    parser.add_argument("--min-recovery-rate", type=float, default=1.0)
    parser.add_argument("--max-tool-rounds", type=int, default=20)
    args = parser.parse_args(argv)
    thresholds = EvalThresholds(
        min_completion_rate=args.min_completion_rate,
        min_recovery_rate=args.min_recovery_rate,
        max_tool_rounds=args.max_tool_rounds,
    )
    report = run_evaluations(thresholds)
    if args.json_path:
        safe_write(
            args.json_path,
            json.dumps(report.to_dict(), ensure_ascii=False, indent=2) + "\n",
        )
    print(format_terminal_report(report))
    return 0 if report.gate_passed else 1
