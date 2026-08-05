package main

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

func TestApprovalReadOnlySkipsResponderAndAudit(t *testing.T) {
	var responderCalls atomic.Int32
	var auditCalls atomic.Int32
	policy := NewApprovalPolicy(
		func(ApprovalRequest) (ApprovalDecision, error) {
			responderCalls.Add(1)
			return ApprovalDecision{Decision: DecisionDeny}, nil
		},
		true,
		true,
		func(ApprovalAuditEvent) { auditCalls.Add(1) },
	)

	decision := policy.Decide(Tool{Name: "read"}, map[string]any{"path": "note.txt"})
	if !decision.Allowed() || decision.Decision != DecisionOnce {
		t.Fatalf("Decide() = %+v, want read-only once approval", decision)
	}
	if got := responderCalls.Load(); got != 0 {
		t.Fatalf("responder calls = %d, want 0", got)
	}
	if got := auditCalls.Load(); got != 0 {
		t.Fatalf("audit calls = %d, want 0", got)
	}
}

func TestApprovalUnavailableModes(t *testing.T) {
	write := Tool{
		Name: "write",
		SideEffects: SideEffectMetadata{
			WriteArgs: []string{"path"},
		},
	}
	tests := []struct {
		name       string
		policy     *ApprovalPolicy
		want       Decision
		wantReason string
	}{
		{
			name:       "zero value is fail closed",
			policy:     &ApprovalPolicy{},
			want:       DecisionDeny,
			wantReason: "non-interactive approval is unavailable",
		},
		{
			name:       "configured fail closed",
			policy:     NewApprovalPolicy(nil, true, true, nil),
			want:       DecisionDeny,
			wantReason: "interactive approval is unavailable",
		},
		{
			name:       "configured fail open",
			policy:     NewApprovalPolicy(nil, false, false, nil),
			want:       DecisionOnce,
			wantReason: "non-interactive approval is unavailable; fail-open configured",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decision := tt.policy.Decide(write, map[string]any{"path": "note.txt"})
			if decision.Decision != tt.want || decision.Reason != tt.wantReason {
				t.Fatalf("Decide() = %+v, want decision %q and reason %q", decision, tt.want, tt.wantReason)
			}
		})
	}
}

func TestApprovalOnceIsNotRemembered(t *testing.T) {
	var calls atomic.Int32
	policy := NewApprovalPolicy(
		func(ApprovalRequest) (ApprovalDecision, error) {
			calls.Add(1)
			return ApprovalDecision{Decision: DecisionOnce}, nil
		},
		false,
		true,
		nil,
	)
	request := ApprovalRequest{
		ToolName: "write",
		SideEffects: SideEffectMetadata{
			Mutating: true,
		},
	}

	policy.DecideRequest(request)
	policy.DecideRequest(request)
	if got := calls.Load(); got != 2 {
		t.Fatalf("responder calls = %d, want 2", got)
	}
}

func TestApprovalSessionGrantIsConcurrentAndScoped(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	policy := NewApprovalPolicy(
		func(ApprovalRequest) (ApprovalDecision, error) {
			calls.Add(1)
			enterOnce.Do(func() { close(entered) })
			<-release
			return ApprovalDecision{Decision: DecisionSession}, nil
		},
		false,
		true,
		nil,
	)
	request := ApprovalRequest{
		ToolName: "write",
		SideEffects: SideEffectMetadata{
			WriteArgs: []string{"path"},
		},
	}

	const goroutines = 24
	var wg sync.WaitGroup
	wg.Add(goroutines)
	decisions := make(chan ApprovalDecision, goroutines)
	for range goroutines {
		go func() {
			defer wg.Done()
			decisions <- policy.DecideRequest(request)
		}()
	}
	<-entered
	close(release)
	wg.Wait()
	close(decisions)

	for decision := range decisions {
		if decision.Decision != DecisionSession {
			t.Errorf("concurrent decision = %+v, want session", decision)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("responder calls = %d, want 1", got)
	}

	otherTool := request
	otherTool.ToolName = "bash"
	if decision := policy.DecideRequest(otherTool); decision.Decision != DecisionSession {
		t.Fatalf("other tool decision = %+v, want responder session", decision)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("responder calls after different key = %d, want 2", got)
	}

	policy.ClearSessionGrants()
	policy.DecideRequest(request)
	if got := calls.Load(); got != 3 {
		t.Fatalf("responder calls after clear = %d, want 3", got)
	}
}

func TestApprovalResponderFailureAndInvalidDecisionFailClosed(t *testing.T) {
	request := ApprovalRequest{
		ToolName: "bash",
		SideEffects: SideEffectMetadata{
			External: true,
		},
	}
	tests := []struct {
		name      string
		responder ApprovalResponder
	}{
		{
			name: "error",
			responder: func(ApprovalRequest) (ApprovalDecision, error) {
				return ApprovalDecision{}, errors.New("input closed")
			},
		},
		{
			name: "panic",
			responder: func(ApprovalRequest) (ApprovalDecision, error) {
				panic("broken responder")
			},
		},
		{
			name: "invalid decision",
			responder: func(ApprovalRequest) (ApprovalDecision, error) {
				return ApprovalDecision{Decision: "always"}, nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := NewApprovalPolicy(tt.responder, false, true, nil)
			decision := policy.DecideRequest(request)
			if decision.Decision != DecisionDeny {
				t.Fatalf("DecideRequest() = %+v, want deny", decision)
			}
		})
	}
}

func TestApprovalAuditLifecycleAndIsolation(t *testing.T) {
	var events []ApprovalAuditEvent
	policy := NewApprovalPolicy(
		func(request ApprovalRequest) (ApprovalDecision, error) {
			if got := request.Args["path"]; got != "note.txt" {
				t.Fatalf("responder path = %v, want note.txt", got)
			}
			return ApprovalDecision{Decision: DecisionOnce, Reason: "approved"}, nil
		},
		false,
		true,
		func(event ApprovalAuditEvent) {
			events = append(events, event)
			if event.Phase == "requested" {
				panic("audit sink failed")
			}
		},
	)
	tool := Tool{
		Name: "write",
		SideEffects: SideEffectMetadata{
			WriteArgs: []string{"path"},
		},
	}
	args := map[string]any{"path": "note.txt"}
	contextValues := map[string]string{"tool_use_id": "tool-1"}

	decision := policy.Decide(tool, args, contextValues)
	if decision.Decision != DecisionOnce {
		t.Fatalf("Decide() = %+v, want once", decision)
	}
	if len(events) != 2 {
		t.Fatalf("audit events = %d, want 2", len(events))
	}
	if events[0].Phase != "requested" || events[1].Phase != "decision" {
		t.Fatalf("audit phases = %q, %q", events[0].Phase, events[1].Phase)
	}
	if events[0].ApprovalID == "" || events[0].ApprovalID != events[1].ApprovalID {
		t.Fatalf("approval IDs = %q, %q, want equal non-empty IDs", events[0].ApprovalID, events[1].ApprovalID)
	}
	if events[1].Decision == nil || events[1].Decision.Decision != DecisionOnce {
		t.Fatalf("decision audit event = %+v", events[1])
	}
	if got := events[1].Context["tool_use_id"]; got != "tool-1" {
		t.Fatalf("audit context = %q, want tool-1", got)
	}
	contextValues["tool_use_id"] = "changed"
	args["path"] = "changed.txt"
	if got := events[0].Context["tool_use_id"]; got != "tool-1" {
		t.Fatalf("captured context changed to %q", got)
	}
	if got := events[0].Request.Args["path"]; got != "note.txt" {
		t.Fatalf("captured args changed to %v", got)
	}
	if len(events[0].Request.Targets) != 1 || events[0].Request.Targets[0] != "note.txt" {
		t.Fatalf("targets = %v, want [note.txt]", events[0].Request.Targets)
	}
}
