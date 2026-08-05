package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTraceAuditRedactionAndReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	trace := NewTraceLogger(path, "session_test", 5*1024*1024, 5)
	taskID := trace.TaskStart("password=very-secret")
	turnID := trace.TurnStart(taskID)
	trace.ToolStart(taskID, turnID, "batch", "write", "tool_failed", map[string]any{"content": "sk-sensitive-value", "path": "secret.txt"})
	trace.ToolEnd(taskID, turnID, "batch", "write", "tool_failed", FatalResult("command_failed", "Bearer very-secret-token", "", nil, nil))
	trace.Rollback("completed", taskID, turnID, "batch", []string{"tool_failed"}, nil)

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), "very-secret") || strings.Contains(string(content), "sk-sensitive") {
		t.Fatalf("trace leaked secret: %s", content)
	}
	replay, err := LoadTraceReplay(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(replay.TaskEvents(taskID)) == 0 || !strings.Contains(FormatTraceReplay(replay), "task") {
		t.Fatalf("replay = %#v", replay)
	}
	timeline := replay.FailureTimeline()
	if len(timeline) != 2 || timeline[1].Event != "rollback_completed" || len(timeline[1].Causes) != 1 {
		t.Fatalf("timeline = %#v", timeline)
	}
}

func TestTracePayloadSummaryAndRotation(t *testing.T) {
	summary := PayloadSummary(map[string]any{"value": "do-not-log", "token": "secret"})
	encoded, _ := json.Marshal(summary)
	if strings.Contains(string(encoded), "do-not-log") || summary["type"] != "dict" {
		t.Fatalf("summary = %s", encoded)
	}

	path := filepath.Join(t.TempDir(), "trace.jsonl")
	trace := NewTraceLogger(path, "session", 1, 1)
	trace.Record("one", Metadata{"marker": "first"})
	trace.Record("two", Metadata{"marker": "second"})
	trace.Record("three", Metadata{"marker": "third"})
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".2"); !os.IsNotExist(err) {
		t.Fatalf("unexpected retained trace: %v", err)
	}
}

func TestTraceSanitizesTypedCollectionsAndUnsupportedLeaves(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	trace := NewTraceLogger(path, "session", 1024*1024, 1)
	trace.Record("typed", Metadata{
		"details": []map[string]string{{"api_key": "nested-secret", "value": "ok"}},
		"error":   fmt.Errorf("boom"),
		"metric":  math.NaN(),
	})
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), "nested-secret") || !strings.Contains(string(content), "[REDACTED]") {
		t.Fatalf("typed collection was not redacted: %s", content)
	}
	if !strings.Contains(string(content), `"error":"<errorString>"`) {
		t.Fatalf("unsupported leaf dropped the event: %s", content)
	}
	if !strings.Contains(string(content), `"metric":"<float64>"`) {
		t.Fatalf("non-finite float dropped the event: %s", content)
	}
}

func TestTraceApprovalAudit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	trace := NewTraceLogger(path, "session", 1024*1024, 1)
	request := ApprovalRequest{ToolName: "write", Args: map[string]any{"path": "a"}, SideEffects: SideEffectMetadata{Mutating: true}}
	decision := ApprovalDecision{Decision: DecisionDeny, Reason: "no"}
	trace.RecordApprovalEvent(ApprovalAuditEvent{Phase: "requested", ApprovalID: "approval", Request: request, Context: map[string]string{"task_id": "task"}})
	trace.RecordApprovalEvent(ApprovalAuditEvent{Phase: "decision", ApprovalID: "approval", Request: request, Decision: &decision, Context: map[string]string{"task_id": "task"}})
	replay, err := LoadTraceReplay(path)
	if err != nil {
		t.Fatal(err)
	}
	items := replay.FailureTimeline()
	if len(items) != 1 || items[0].Event != "approval_decision" {
		t.Fatalf("approval timeline = %#v", items)
	}
}

func TestTraceToolTimingUsesFullScope(t *testing.T) {
	type toolScope struct {
		taskID  string
		turnID  string
		batchID string
	}

	path := filepath.Join(t.TempDir(), "trace.jsonl")
	trace := NewTraceLogger(path, "session", 1024*1024, 1)
	scopes := []toolScope{
		{taskID: "task_a", turnID: "turn_a", batchID: "batch_a"},
		{taskID: "task_b", turnID: "turn_b", batchID: "batch_b"},
	}
	const toolUseID = "call_1"
	for _, scope := range scopes {
		trace.ToolStart(scope.taskID, scope.turnID, scope.batchID, "read", toolUseID, nil)
	}

	keys := []toolTimingKey{
		makeToolTimingKey(scopes[0].taskID, scopes[0].turnID, scopes[0].batchID, toolUseID),
		makeToolTimingKey(scopes[1].taskID, scopes[1].turnID, scopes[1].batchID, toolUseID),
	}
	if keys[0] == keys[1] {
		t.Fatalf("tool timing keys collided: %#v", keys)
	}
	trace.mu.Lock()
	if got, want := len(trace.toolStarts), len(scopes); got != want {
		trace.mu.Unlock()
		t.Fatalf("tool starts = %d, want %d", got, want)
	}
	// 固定起始时间为零值，让 duration_ms 稳定为 0，并通过 ToolEnd 验证各自的 timing 被弹出。
	trace.toolStarts[keys[0]] = time.Time{}
	trace.toolStarts[keys[1]] = time.Time{}
	trace.mu.Unlock()

	trace.ToolEnd(scopes[0].taskID, scopes[0].turnID, scopes[0].batchID, "read", toolUseID, SuccessResult("a", nil, nil))
	trace.mu.Lock()
	_, firstPending := trace.toolStarts[keys[0]]
	_, secondPending := trace.toolStarts[keys[1]]
	trace.mu.Unlock()
	if firstPending || !secondPending {
		t.Fatalf("after first tool end, pending timing = first:%t second:%t", firstPending, secondPending)
	}

	trace.ToolEnd(scopes[1].taskID, scopes[1].turnID, scopes[1].batchID, "read", toolUseID, SuccessResult("b", nil, nil))
	trace.mu.Lock()
	remaining := len(trace.toolStarts)
	trace.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("remaining tool timings = %d, want 0", remaining)
	}

	replay, err := LoadTraceReplay(path)
	if err != nil {
		t.Fatal(err)
	}
	ends := make(map[string]TraceEvent, len(scopes))
	for _, event := range replay.Events {
		if event.Event != "tool_end" {
			continue
		}
		taskID, ok := event.Fields["task_id"].(string)
		if !ok {
			t.Fatalf("tool_end task_id = %#v", event.Fields["task_id"])
		}
		ends[taskID] = event
	}
	if got, want := len(ends), len(scopes); got != want {
		t.Fatalf("tool_end events = %d, want %d", got, want)
	}
	for _, scope := range scopes {
		event, ok := ends[scope.taskID]
		if !ok {
			t.Fatalf("missing tool_end for %s", scope.taskID)
		}
		for field, want := range map[string]string{
			"task_id": scope.taskID, "turn_id": scope.turnID, "batch_id": scope.batchID, "tool_use_id": toolUseID,
		} {
			if got := event.Fields[field]; got != want {
				t.Fatalf("%s %s = %#v, want %q", scope.taskID, field, got, want)
			}
		}
		duration, ok := event.Fields["duration_ms"].(json.Number)
		if !ok || duration.String() != "0" {
			t.Fatalf("%s duration_ms = %#v, want 0", scope.taskID, event.Fields["duration_ms"])
		}
	}
}

func TestTraceReplayIncludesAllApprovalDecisions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	content := strings.Join([]string{
		`{"timestamp":"1","event":"approval_decision","session_id":"s","approved":true}`,
		`{"timestamp":"2","event":"approval_decision","session_id":"s","approved":false}`,
		`{"timestamp":"3","event":"retry"} trailing`,
	}, "\n")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	replay, err := LoadTraceReplay(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(replay.Events) != 2 {
		t.Fatalf("events = %#v", replay.Events)
	}
	if items := replay.FailureTimeline(); len(items) != 2 {
		t.Fatalf("timeline = %#v", items)
	}
}

func TestFormatTraceReplayPreservesFirstSeenOrder(t *testing.T) {
	replay := &TraceReplay{Events: []TraceEvent{
		{Fields: Metadata{"session_id": "z", "task_id": "second"}},
		{Fields: Metadata{"session_id": "a", "task_id": "first"}},
	}}
	formatted := FormatTraceReplay(replay)
	if strings.Index(formatted, "session z") > strings.Index(formatted, "session a") {
		t.Fatalf("format order = %q", formatted)
	}
}

func TestTraceEnvIntRejectsTrailingGarbage(t *testing.T) {
	t.Setenv("NANOCODE_TRACE_RETENTION", "7x")
	if got := traceEnvInt("NANOCODE_TRACE_RETENTION", 5); got != 5 {
		t.Fatalf("traceEnvInt = %d", got)
	}
}
