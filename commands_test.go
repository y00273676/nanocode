package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

type commandSnapshotRecorder struct {
	cleared  bool
	baseline *string
	found    bool
}

func (*commandSnapshotRecorder) BeginBatch()             {}
func (*commandSnapshotRecorder) CommitBatch()            {}
func (*commandSnapshotRecorder) DiscardBatch()           {}
func (*commandSnapshotRecorder) RollbackBatch() error    { return nil }
func (*commandSnapshotRecorder) RecordFile(string) error { return nil }
func (*commandSnapshotRecorder) RecordBash(string)       {}
func (*commandSnapshotRecorder) Undo() ToolResult        { return SuccessResult("undone", nil, nil) }
func (*commandSnapshotRecorder) Diff(path string) ToolResult {
	return SuccessResult("diff "+path, nil, nil)
}
func (recorder *commandSnapshotRecorder) Baseline(string) (*string, bool) {
	return recorder.baseline, recorder.found
}
func (recorder *commandSnapshotRecorder) Clear() { recorder.cleared = true }

func TestHandleCommandRecognitionAndQuit(t *testing.T) {
	ctx := NewCommandContext()
	if HandleCommand(ctx, "hello") || HandleCommand(ctx, "/unknown") {
		t.Fatal("ordinary or unknown input was treated as a command")
	}
	if !HandleCommand(ctx, "/q") || !ctx.ShouldExit {
		t.Fatal("/q did not request exit")
	}
}

func TestClearCommandResetsInjectedState(t *testing.T) {
	var output bytes.Buffer
	recorder := &commandSnapshotRecorder{}
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save([]map[string]any{{"role": "user", "content": "saved"}}, PlanState{Status: "active"}); err != nil {
		t.Fatal(err)
	}
	ctx := &CommandContext{
		Messages:     []map[string]any{{"role": "user", "content": "current"}},
		PlanState:    PlanState{Status: "active"},
		Store:        recorder,
		SessionStore: store,
		Writer:       &output,
	}
	if !HandleCommand(ctx, "/c") {
		t.Fatal("/c was not handled")
	}
	if len(ctx.Messages) != 0 || ctx.PlanState.Status != "abandoned" || !recorder.cleared {
		t.Fatalf("clear state = messages %#v, plan %#v, recorder %#v", ctx.Messages, ctx.PlanState, recorder)
	}
	if state, err := store.Load(); err != nil || state != nil {
		t.Fatalf("cleared SessionStore.Load() = (%#v, %v)", state, err)
	}
	if !strings.Contains(output.String(), Green+"⏺ Cleared conversation"+Reset) {
		t.Fatalf("/c output = %q", output.String())
	}
}

func TestPlanAndCompactCommands(t *testing.T) {
	var output bytes.Buffer
	ctx := &CommandContext{
		Messages: []map[string]any{
			{"role": "user", "content": "one"}, {"role": "assistant", "content": "reply one"},
			{"role": "user", "content": "two"}, {"role": "assistant", "content": "reply two"},
			{"role": "user", "content": "three"}, {"role": "assistant", "content": "reply three"},
		},
		PlanState: PlanState{Status: "active", Steps: []PlanStep{{Text: "work", Status: "active"}}},
		Writer:    &output,
	}
	HandleCommand(ctx, "/plan complete")
	if ctx.PlanState.Status != "completed" || ctx.PlanState.Reason != "completed by user" {
		t.Fatalf("/plan state = %#v", ctx.PlanState)
	}
	before := len(ctx.Messages)
	HandleCommand(ctx, "/compact")
	if len(ctx.Messages) >= before || !strings.Contains(output.String(), "Compacted conversation: 6 ->") {
		t.Fatalf("/compact messages/output = %#v / %q", ctx.Messages, output.String())
	}
}

func TestSaveAndRestoreCommands(t *testing.T) {
	var output bytes.Buffer
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := &CommandContext{
		Messages:     []map[string]any{{"role": "user", "content": "saved"}},
		PlanState:    PlanState{Status: "completed", Reason: "done"},
		SessionStore: store,
		Writer:       &output,
	}
	HandleCommand(ctx, "/save")
	ctx.Messages = nil
	ctx.PlanState = NewPlanState()
	HandleCommand(ctx, "/restore")
	if len(ctx.Messages) != 1 || ctx.Messages[0]["content"] != "saved" || ctx.PlanState.Status != "completed" {
		t.Fatalf("restored context = %#v", ctx)
	}
	if !strings.Contains(output.String(), "Session saved") || !strings.Contains(output.String(), "Session restored") {
		t.Fatalf("save/restore output = %q", output.String())
	}
}

func TestRegistryCommandsAndErrors(t *testing.T) {
	var output bytes.Buffer
	ctx := &CommandContext{Writer: &output}
	HandleCommand(ctx, "/undo")
	HandleCommand(ctx, "/diff")
	if !strings.Contains(output.String(), "Registry is not ready") || !strings.Contains(output.String(), "Usage: /diff <path>") {
		t.Fatalf("missing command errors: %q", output.String())
	}

	output.Reset()
	before := "before\n"
	recorder := &commandSnapshotRecorder{baseline: &before, found: true}
	registry, err := MakeRegistry(RegistryOptions{Store: recorder})
	if err != nil {
		t.Fatal(err)
	}
	ctx.Registry = registry
	path := filepath.Join(t.TempDir(), "file.txt")
	if err := SafeWrite(path, "after\n"); err != nil {
		t.Fatal(err)
	}
	HandleCommand(ctx, "/undo")
	HandleCommand(ctx, "/diff "+path)
	if !strings.Contains(output.String(), "undone") || !strings.Contains(output.String(), "-before") || !strings.Contains(output.String(), "+after") {
		t.Fatalf("registry command output = %q", output.String())
	}
}

func TestConfigCommandsAndSkillLoading(t *testing.T) {
	var output bytes.Buffer
	skillPath := filepath.Join(t.TempDir(), "SKILL.md")
	if err := SafeWrite(skillPath, "skill body"); err != nil {
		t.Fatal(err)
	}
	cfg := NanocodeConfig{
		Providers: []string{"codex"},
		Skills:    []NormalizedSkill{{ID: "demo", Name: "Demo", Description: "example", Path: skillPath, Source: "test"}},
		Hooks:     []NormalizedHook{{Event: "pre_tool_use", Command: "true", Source: "test"}},
	}
	ctx := &CommandContext{Cfg: &cfg, Writer: &output}
	for _, command := range []string{"/status", "/skills", "/hooks", "/skill demo"} {
		if !HandleCommand(ctx, command) {
			t.Fatalf("%s was not handled", command)
		}
	}
	if len(ctx.Messages) != 1 || ctx.Messages[0]["content"] != "Use this skill:\n\nskill body" {
		t.Fatalf("loaded skill message = %#v", ctx.Messages)
	}
	for _, expected := range []string{"nanocode", "demo | Demo", "pre_tool_use", "Loaded skill: Demo"} {
		if !strings.Contains(output.String(), expected) {
			t.Fatalf("config command output %q missing %q", output.String(), expected)
		}
	}
}

func TestTraceCommandUsesExplicitAndConfiguredPaths(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	content := "{\"timestamp\":\"2026-01-01T00:00:00Z\",\"event\":\"tool_end\",\"session_id\":\"s\",\"ok\":false,\"tool\":\"bash\",\"error_type\":\"command_failed\"}\n"
	if err := SafeWrite(path, content); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	ctx := &CommandContext{Trace: NewTraceLogger(path, "session", 0, 0), Writer: &output}
	HandleCommand(ctx, "/trace")
	HandleCommand(ctx, "/trace failures "+path)
	if !strings.Contains(output.String(), "Trace events: 1") || !strings.Contains(output.String(), "tool_end tool=bash error=command_failed") {
		t.Fatalf("trace output = %q", output.String())
	}
}

func TestTraceCommandPreservesNonFailurePathWithSpaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace with spaces.jsonl")
	if err := SafeWrite(path, "{\"timestamp\":\"2026-01-01T00:00:00Z\",\"event\":\"task_start\"}\n"); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	ctx := &CommandContext{Writer: &output}
	HandleCommand(ctx, "/trace "+path)
	if !strings.Contains(output.String(), "Trace events: 1") {
		t.Fatalf("/trace path with spaces output = %q", output.String())
	}
}

func TestMissingCommandDependenciesAreReported(t *testing.T) {
	tests := []struct {
		command string
		want    string
	}{
		{command: "/save", want: "Session persistence is not configured"},
		{command: "/restore", want: "Session persistence is not configured"},
		{command: "/status", want: "Configuration is not ready"},
		{command: "/skills", want: "Configuration is not ready"},
		{command: "/hooks", want: "Configuration is not ready"},
		{command: "/skill", want: "Usage: /skill <name>"},
		{command: "/trace", want: "Usage: /trace [failures] [path]"},
	}
	for _, test := range tests {
		t.Run(test.command, func(t *testing.T) {
			var output bytes.Buffer
			ctx := &CommandContext{Writer: &output}
			if !HandleCommand(ctx, test.command) || !strings.Contains(output.String(), Red+"⏺ "+test.want+Reset) {
				t.Fatalf("HandleCommand(%q) output = %q", test.command, output.String())
			}
		})
	}
}
