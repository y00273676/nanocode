package main

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Decision 表示审批器对一次副作用请求的决定。
type Decision string

const (
	DecisionOnce    Decision = "once"
	DecisionSession Decision = "session"
	DecisionDeny    Decision = "deny"
)

// ApprovalDecision 保存审批结论及其说明。
type ApprovalDecision struct {
	Decision Decision
	Reason   string
}

// Allowed 报告审批结论是否允许执行。
func (d ApprovalDecision) Allowed() bool {
	return d.Decision != DecisionDeny
}

// ApprovalRequest 是与 UI 无关的副作用审批请求。
type ApprovalRequest struct {
	ToolName    string
	Args        map[string]any
	SideEffects SideEffectMetadata
	Targets     []string
}

// NewApprovalRequest 从工具定义和参数构造审批请求。
func NewApprovalRequest(tool Tool, args map[string]any) ApprovalRequest {
	targets := make([]string, 0, len(tool.SideEffects.WriteArgs))
	for _, name := range tool.SideEffects.WriteArgs {
		value, ok := args[name]
		if ok {
			targets = append(targets, fmt.Sprint(value))
		}
	}

	return ApprovalRequest{
		ToolName:    tool.Name,
		Args:        cloneAnyMap(args),
		SideEffects: cloneSideEffects(tool.SideEffects),
		Targets:     targets,
	}
}

// ApprovalSessionKey 描述会话授权的最小范围。
type ApprovalSessionKey struct {
	ToolName string
	Writes   bool
	External bool
	Network  bool
}

// SessionKey 返回相同工具和副作用类别共享的会话授权键。
func (r ApprovalRequest) SessionKey() ApprovalSessionKey {
	return ApprovalSessionKey{
		ToolName: r.ToolName,
		Writes:   len(r.SideEffects.WriteArgs) > 0 || r.SideEffects.Mutating,
		External: r.SideEffects.External,
		Network:  r.SideEffects.Network,
	}
}

// ApprovalResponder 为请求生成审批决定。
type ApprovalResponder func(ApprovalRequest) (ApprovalDecision, error)

// ApprovalAuditEvent 是审批生命周期中的审计事件。
type ApprovalAuditEvent struct {
	Phase      string
	ApprovalID string
	Request    ApprovalRequest
	Decision   *ApprovalDecision
	Context    map[string]string
}

// ApprovalAuditor 消费审批审计事件。
type ApprovalAuditor func(ApprovalAuditEvent)

type pendingApproval struct {
	done chan struct{}
}

// ApprovalPolicy 根据工具副作用作出一次、会话或拒绝决定。
//
// 零值可用且默认 fail-closed。配置在构造后应视为不可变。
type ApprovalPolicy struct {
	responder   ApprovalResponder
	interactive bool
	failOpen    bool
	audit       ApprovalAuditor

	responderMu   sync.Mutex
	auditMu       sync.Mutex
	mu            sync.Mutex
	sessionGrants map[ApprovalSessionKey]struct{}
	pending       map[ApprovalSessionKey]*pendingApproval
}

// NewApprovalPolicy 创建审批策略。
func NewApprovalPolicy(
	responder ApprovalResponder,
	interactive bool,
	failClosed bool,
	audit ApprovalAuditor,
) *ApprovalPolicy {
	return &ApprovalPolicy{
		responder:     responder,
		interactive:   interactive,
		failOpen:      !failClosed,
		audit:         audit,
		sessionGrants: make(map[ApprovalSessionKey]struct{}),
		pending:       make(map[ApprovalSessionKey]*pendingApproval),
	}
}

// NeedsApproval 报告副作用是否越出了本地只读范围。
func (p *ApprovalPolicy) NeedsApproval(sideEffects SideEffectMetadata) bool {
	return len(sideEffects.WriteArgs) > 0 ||
		sideEffects.Mutating ||
		sideEffects.External ||
		sideEffects.Network
}

// Decide 为工具调用作出决定。
func (p *ApprovalPolicy) Decide(
	tool Tool,
	args map[string]any,
	auditContext ...map[string]string,
) ApprovalDecision {
	return p.DecideRequest(NewApprovalRequest(tool, args), auditContext...)
}

// DecideRequest 为工具之外的同类信任边界复用审批语义。
func (p *ApprovalPolicy) DecideRequest(
	request ApprovalRequest,
	auditContext ...map[string]string,
) ApprovalDecision {
	if p == nil {
		return ApprovalDecision{Decision: DecisionDeny, Reason: "approval is unavailable"}
	}
	if !p.NeedsApproval(request.SideEffects) {
		return ApprovalDecision{Decision: DecisionOnce, Reason: "tool has no side effects"}
	}
	request = cloneApprovalRequest(request)

	approvalID := nextApprovalID()
	contextValues := firstAuditContext(auditContext)
	p.emitAudit(ApprovalAuditEvent{
		Phase:      "requested",
		ApprovalID: approvalID,
		Request:    request,
		Context:    contextValues,
	})

	decision := p.decideEffectfulRequest(request)
	decisionCopy := decision
	p.emitAudit(ApprovalAuditEvent{
		Phase:      "decision",
		ApprovalID: approvalID,
		Request:    request,
		Decision:   &decisionCopy,
		Context:    contextValues,
	})
	return decision
}

func (p *ApprovalPolicy) decideEffectfulRequest(request ApprovalRequest) ApprovalDecision {
	key := request.SessionKey()
	for {
		p.mu.Lock()
		if _, ok := p.sessionGrants[key]; ok {
			p.mu.Unlock()
			return ApprovalDecision{
				Decision: DecisionSession,
				Reason:   "approved for this session",
			}
		}
		if pending, ok := p.pending[key]; ok {
			done := pending.done
			p.mu.Unlock()
			<-done
			continue
		}
		if p.pending == nil {
			p.pending = make(map[ApprovalSessionKey]*pendingApproval)
		}
		pending := &pendingApproval{done: make(chan struct{})}
		p.pending[key] = pending
		p.mu.Unlock()

		decision := p.requestDecision(request)

		p.mu.Lock()
		if decision.Decision == DecisionSession {
			if p.sessionGrants == nil {
				p.sessionGrants = make(map[ApprovalSessionKey]struct{})
			}
			p.sessionGrants[key] = struct{}{}
		}
		delete(p.pending, key)
		close(pending.done)
		p.mu.Unlock()
		return decision
	}
}

func (p *ApprovalPolicy) requestDecision(request ApprovalRequest) ApprovalDecision {
	if p.responder == nil {
		mode := "non-interactive"
		if p.interactive {
			mode = "interactive"
		}
		return p.unavailableDecision(mode + " approval is unavailable")
	}

	p.responderMu.Lock()
	decision, err := callApprovalResponder(p.responder, request)
	p.responderMu.Unlock()
	if err != nil {
		return p.unavailableDecision("approval failed: " + err.Error())
	}
	decision.Decision = Decision(strings.ToLower(strings.TrimSpace(string(decision.Decision))))
	switch decision.Decision {
	case DecisionOnce, DecisionSession, DecisionDeny:
		return decision
	default:
		return p.unavailableDecision("approval failed: approval responder must return once, session, or deny")
	}
}

func (p *ApprovalPolicy) unavailableDecision(reason string) ApprovalDecision {
	if !p.failOpen {
		return ApprovalDecision{Decision: DecisionDeny, Reason: reason}
	}
	return ApprovalDecision{
		Decision: DecisionOnce,
		Reason:   reason + "; fail-open configured",
	}
}

// ClearSessionGrants 清除本会话内已记住的授权。
func (p *ApprovalPolicy) ClearSessionGrants() {
	if p == nil {
		return
	}
	p.mu.Lock()
	clear(p.sessionGrants)
	p.mu.Unlock()
}

func (p *ApprovalPolicy) emitAudit(event ApprovalAuditEvent) {
	if p.audit == nil {
		return
	}
	p.auditMu.Lock()
	defer p.auditMu.Unlock()
	defer func() {
		_ = recover()
	}()
	p.audit(cloneApprovalAuditEvent(event))
}

func callApprovalResponder(
	responder ApprovalResponder,
	request ApprovalRequest,
) (decision ApprovalDecision, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%v", recovered)
		}
	}()
	return responder(request)
}

func firstAuditContext(contexts []map[string]string) map[string]string {
	if len(contexts) == 0 {
		return map[string]string{}
	}
	result := make(map[string]string, len(contexts[0]))
	for key, value := range contexts[0] {
		result[key] = value
	}
	return result
}

func cloneAnyMap(source map[string]any) map[string]any {
	result := make(map[string]any, len(source))
	for key, value := range source {
		result[key] = value
	}
	return result
}

func cloneSideEffects(source SideEffectMetadata) SideEffectMetadata {
	source.ReadArgs = append([]string(nil), source.ReadArgs...)
	source.WriteArgs = append([]string(nil), source.WriteArgs...)
	return source
}

func cloneApprovalRequest(source ApprovalRequest) ApprovalRequest {
	source.Args = cloneAnyMap(source.Args)
	source.SideEffects = cloneSideEffects(source.SideEffects)
	source.Targets = append([]string(nil), source.Targets...)
	return source
}

func cloneApprovalAuditEvent(source ApprovalAuditEvent) ApprovalAuditEvent {
	source.Request = cloneApprovalRequest(source.Request)
	source.Context = firstAuditContext([]map[string]string{source.Context})
	if source.Decision != nil {
		decision := *source.Decision
		source.Decision = &decision
	}
	return source
}

var approvalSequence atomic.Uint64

func nextApprovalID() string {
	return fmt.Sprintf(
		"approval_%016x%016x",
		uint64(time.Now().UnixNano()),
		approvalSequence.Add(1),
	)
}
