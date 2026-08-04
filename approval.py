"""工具副作用的审批策略。"""

from __future__ import annotations

import uuid
from collections.abc import Callable
from dataclasses import dataclass, field
from enum import Enum
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from tool_spec import SideEffectMetadata, Tool


class Decision(str, Enum):
    """审批器可返回的决定。"""

    ONCE = "once"
    SESSION = "session"
    DENY = "deny"


@dataclass(frozen=True)
class ApprovalDecision:
    """一次审批判断及其说明。"""

    decision: Decision
    reason: str = ""

    @property
    def allowed(self) -> bool:
        return self.decision is not Decision.DENY


@dataclass(frozen=True)
class ApprovalRequest:
    """交给审批器的、与 UI 无关的副作用请求。"""

    tool_name: str
    args: dict
    side_effects: SideEffectMetadata
    targets: tuple[str, ...] = ()

    @classmethod
    def from_tool(cls, tool: Tool, args: dict) -> ApprovalRequest:
        targets = tuple(
            str(args[name]) for name in tool.side_effects.write_args if name in args
        )
        return cls(
            tool_name=tool.name,
            args=dict(args),
            side_effects=tool.side_effects,
            targets=targets,
        )

    def session_key(self) -> tuple[str, bool, bool, bool]:
        """返回本会话授权的范围：相同工具及副作用类别。"""
        effects = self.side_effects
        return (
            self.tool_name,
            bool(effects.write_args or effects.mutating),
            effects.external,
            effects.network,
        )


ApprovalResponder = Callable[[ApprovalRequest], ApprovalDecision | Decision | str]


@dataclass(frozen=True)
class ApprovalAuditEvent:
    """审批生命周期事件，供审计实现以最小耦合方式消费。"""

    phase: str
    approval_id: str
    request: ApprovalRequest
    decision: ApprovalDecision | None = None
    context: dict[str, str] = field(default_factory=dict)


ApprovalAuditor = Callable[[ApprovalAuditEvent], None]


@dataclass
class ApprovalPolicy:
    """根据工具副作用作出一次、会话或拒绝决定。"""

    responder: ApprovalResponder | None = None
    interactive: bool = False
    fail_closed: bool = True
    audit: ApprovalAuditor | None = None
    _session_grants: set[tuple[str, bool, bool, bool]] = field(
        default_factory=set, init=False, repr=False
    )

    def needs_approval(self, side_effects: SideEffectMetadata) -> bool:
        """只有可能改变状态或越出本地读取范围的工具需要审批。"""
        return bool(
            side_effects.write_args
            or side_effects.mutating
            or side_effects.external
            or side_effects.network
        )

    def decide(
        self,
        tool: Tool,
        args: dict,
        *,
        audit_context: dict[str, str] | None = None,
    ) -> ApprovalDecision:
        """为工具调用作出决定，并记住会话授权。"""
        return self.decide_request(
            ApprovalRequest.from_tool(tool, args),
            audit_context=audit_context,
        )

    def decide_request(
        self,
        request: ApprovalRequest,
        *,
        audit_context: dict[str, str] | None = None,
    ) -> ApprovalDecision:
        """为工具之外的同类信任边界复用审批语义。"""
        if not self.needs_approval(request.side_effects):
            return ApprovalDecision(Decision.ONCE, "tool has no side effects")

        approval_id = f"approval_{uuid.uuid4().hex}"
        context = dict(audit_context or {})
        self._audit(
            ApprovalAuditEvent(
                phase="requested",
                approval_id=approval_id,
                request=request,
                context=context,
            )
        )
        if request.session_key() in self._session_grants:
            decision = ApprovalDecision(Decision.SESSION, "approved for this session")
        elif self.responder is None:
            mode = "interactive" if self.interactive else "non-interactive"
            decision = self._unavailable_decision(f"{mode} approval is unavailable")
        else:
            try:
                decision = self._coerce_decision(self.responder(request))
            except Exception as err:
                decision = self._unavailable_decision(f"approval failed: {err}")
        if decision.decision is Decision.SESSION:
            self._session_grants.add(request.session_key())
        self._audit(
            ApprovalAuditEvent(
                phase="decision",
                approval_id=approval_id,
                request=request,
                decision=decision,
                context=context,
            )
        )
        return decision

    def clear_session_grants(self) -> None:
        """清除本会话内已记住的授权。"""
        self._session_grants.clear()

    def _unavailable_decision(
        self, reason: str = "approval is unavailable"
    ) -> ApprovalDecision:
        if self.fail_closed:
            return ApprovalDecision(Decision.DENY, reason)
        return ApprovalDecision(Decision.ONCE, f"{reason}; fail-open configured")

    def _audit(self, event: ApprovalAuditEvent) -> None:
        """审计故障不能改变审批和工具执行结果。"""
        if not self.audit:
            return
        try:
            self.audit(event)
        except Exception:
            pass

    @staticmethod
    def _coerce_decision(value: ApprovalDecision | Decision | str) -> ApprovalDecision:
        if isinstance(value, ApprovalDecision):
            return value
        if isinstance(value, Decision):
            return ApprovalDecision(value)
        try:
            return ApprovalDecision(Decision(value.strip().lower()))
        except (AttributeError, ValueError) as err:
            raise ValueError(
                "approval responder must return once, session, or deny"
            ) from err
