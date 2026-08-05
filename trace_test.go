package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
