package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordingBackend struct {
	mu       sync.Mutex
	name     string
	supports bool
	result   ToolResult
	err      error
	calls    []string
	registry *ToolRegistry
}

func (b *recordingBackend) Supports(tool Tool) bool {
	b.mu.Lock()
	b.calls = append(b.calls, "supports:"+b.name)
	supports := b.supports
	b.mu.Unlock()
	if b.registry != nil {
		b.registry.Get(tool.Name)
	}
	return supports
}

func (b *recordingBackend) Execute(_ context.Context, tool Tool, args map[string]any) (ToolResult, error) {
	b.mu.Lock()
	b.calls = append(b.calls, "execute:"+b.name)
	result, err := b.result, b.err
	b.mu.Unlock()
	return result, err
}

func TestToolRegistryPreservesToolAndBackendOrder(t *testing.T) {
	registry := NewToolRegistry(nil)
	registry.Register(Tool{Name: "one", Description: "first"})
	registry.Register(Tool{Name: "two", Description: "second"})
	registry.Register(Tool{Name: "one", Description: "replacement"})
	schema, err := registry.Schema()
	if err != nil {
		t.Fatal(err)
	}
	if len(schema) != 2 || schema[0]["name"] != "one" || schema[0]["description"] != "replacement" || schema[1]["name"] != "two" {
		t.Fatalf("schema order = %#v", schema)
	}
	first := &recordingBackend{name: "first", supports: true, result: SuccessResult("first", nil, nil)}
	second := &recordingBackend{name: "second", supports: true, result: SuccessResult("second", nil, nil)}
	registry.AddBackend(first)
	registry.AddBackend(second)
	result := registry.RunResult("one", map[string]any{})
	if result.Content != "first" || len(second.calls) != 0 {
		t.Fatalf("first backend result = %#v, calls=%v/%v", result, first.calls, second.calls)
	}
}

func TestToolRegistryPipelineAndStructuredErrors(t *testing.T) {
	tool := Tool{
		Name: "write", BackendKey: BackendBuiltin,
		Params:      []Param{{Name: "path", Type: "string"}},
		SideEffects: SideEffectMetadata{Mutating: true},
	}
	backend := &recordingBackend{supports: true, result: SuccessResult("ok", nil, nil)}
	registry := NewToolRegistry(NewApprovalPolicy(func(ApprovalRequest) (ApprovalDecision, error) {
		return ApprovalDecision{Decision: DecisionDeny, Reason: "no"}, nil
	}, true, true, nil))
	registry.Register(tool)
	registry.AddBackend(backend)

	result := registry.RunResult("write", map[string]any{})
	if result.ErrorType != ErrorType("parameter_error") || len(backend.calls) != 0 {
		t.Fatalf("validation must precede approval/backend: %#v calls=%v", result, backend.calls)
	}
	result = registry.RunResult("write", map[string]any{"path": "a"})
	if result.ErrorType != ErrorType("approval_denied") || len(backend.calls) != 0 {
		t.Fatalf("approval result = %#v calls=%v", result, backend.calls)
	}
	unknown := registry.RunResult("missing", map[string]any{})
	if unknown.ErrorType != ErrorType("tool_not_found") {
		t.Fatalf("unknown result = %#v", unknown)
	}
}

func TestToolRegistryRetriesWrappedRetryableError(t *testing.T) {
	registry := NewToolRegistry(nil)
	registry.Register(Tool{Name: "retry"})
	attempts := 0
	backend := &recordingBackend{supports: true}
	backend.err = fmt.Errorf("wrapped: %w", NewRetryableError("busy", ErrorTypeRetryable, "", 0, false))
	registry.AddBackend(backend)
	var observed []int
	result := registry.RunResult("retry", map[string]any{}, RegistryRunOptions{
		OnRetry: func(attempt int, _ time.Duration, _ *RetryableError) { observed = append(observed, attempt) },
		RetryOptions: RetryOptions{MaxAttempts: 3, BaseDelaySet: true, Wait: func(context.Context, time.Duration) error {
			attempts++
			return nil
		}},
	})
	if result.ErrorType != ErrorTypeRetryExhausted || attempts != 2 || len(observed) != 2 {
		t.Fatalf("retry result = %#v waits=%d observed=%v", result, attempts, observed)
	}
}

type registryMCPFake struct {
	mu       sync.Mutex
	schemas  []map[string]any
	registry *ToolRegistry
}

func (fake *registryMCPFake) ToolSchemas(_ context.Context) ([]map[string]any, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.registry != nil {
		fake.registry.Get("builtin")
	}
	return append([]map[string]any(nil), fake.schemas...), nil
}

func (*registryMCPFake) CallResult(_ context.Context, name string, _ map[string]any) (ToolResult, error) {
	return SuccessResult("called:"+name, nil, nil), nil
}

func TestToolRegistryRefreshesMCPWithoutHoldingRegistryLock(t *testing.T) {
	registry := NewToolRegistry(nil)
	registry.Register(Tool{Name: "builtin"})
	fake := &registryMCPFake{registry: registry, schemas: []map[string]any{{
		"name": "mcp__one__read", "description": "read", "input_schema": map[string]any{"type": "object"},
	}}}
	if err := registry.RegisterMCP(fake); err != nil {
		t.Fatal(err)
	}
	if category := registry.GetToolCategory("mcp__one__read"); category != ToolCategoryMCP {
		t.Fatalf("MCP category = %q", category)
	}
	result := registry.RunResult("mcp__one__read", map[string]any{})
	if result.Content != "called:mcp__one__read" {
		t.Fatalf("MCP result = %#v", result)
	}
	fake.mu.Lock()
	fake.schemas = []map[string]any{{"name": "mcp__two__write", "input_schema": map[string]any{"type": "object"}}}
	fake.mu.Unlock()
	if err := registry.RefreshMCPTools(); err != nil {
		t.Fatal(err)
	}
	if _, ok := registry.Get("mcp__one__read"); ok {
		t.Fatal("stale MCP tool remained registered")
	}
	if _, ok := registry.Get("mcp__two__write"); !ok {
		t.Fatal("fresh MCP tool was not registered")
	}
}

func TestToolRegistryExternalBackendRunsWithoutRegistryLock(t *testing.T) {
	registry := NewToolRegistry(nil)
	registry.Register(Tool{Name: "tool"})
	backend := &recordingBackend{supports: true, result: SuccessResult("ok", nil, nil), registry: registry}
	registry.AddBackend(backend)
	if result := registry.RunResult("tool", map[string]any{}); result.Content != "ok" {
		t.Fatalf("result = %#v", result)
	}
}

func TestToolRegistryConcurrentlySnapshotsRegistration(t *testing.T) {
	registry := NewToolRegistry(nil)
	registry.Register(Tool{Name: "tool"})
	registry.AddBackend(&recordingBackend{supports: true, result: SuccessResult("ok", nil, nil)})
	var group sync.WaitGroup
	for index := range 16 {
		group.Go(func() {
			registry.Register(Tool{Name: fmt.Sprintf("extra-%d", index)})
			if _, err := registry.Schema(); err != nil {
				t.Errorf("Schema() error = %v", err)
			}
			registry.RunResult("tool", map[string]any{})
		})
	}
	group.Wait()
	if _, ok := registry.Get("extra-15"); !ok {
		t.Fatal("concurrent registration lost a tool")
	}
}

type registrySubagentExecutorFake struct {
	mu       sync.Mutex
	calls    int
	prompts  []string
	contexts []context.Context
	result   ToolResult
	err      error
}

func (fake *registrySubagentExecutorFake) Run(ctx context.Context, prompt string) (ToolResult, error) {
	fake.mu.Lock()
	fake.calls++
	fake.prompts = append(fake.prompts, prompt)
	fake.contexts = append(fake.contexts, ctx)
	result, err := fake.result, fake.err
	fake.mu.Unlock()
	return result, err
}

func TestMakeRegistryRegistersSubagentBeforeMCP(t *testing.T) {
	executor := &registrySubagentExecutorFake{result: SuccessResult("child result", nil, nil)}
	registry, err := MakeRegistry(RegistryOptions{
		Skills:   []NormalizedSkill{{ID: "demo", Name: "Demo"}},
		Subagent: executor,
		MCP:      namedRegistryMCP{name: "mcp"},
	})
	if err != nil {
		t.Fatal(err)
	}
	schema, err := registry.Schema()
	if err != nil {
		t.Fatal(err)
	}

	wantNames := []string{
		"read", "write", "edit", "glob", "grep", "bash", "undo", "diff", "patch",
		"list_skills", "load_skill", "spawn_agent", "mcp__current__tool",
	}
	if len(schema) != len(wantNames) {
		t.Fatalf("schema length = %d, want %d: %#v", len(schema), len(wantNames), schema)
	}
	for index, want := range wantNames {
		if got := schema[index]["name"]; got != want {
			t.Fatalf("schema[%d].name = %v, want %q", index, got, want)
		}
	}
}

func TestMakeRegistrySubagentMetadataAndDelegation(t *testing.T) {
	executor := &registrySubagentExecutorFake{result: SuccessResult("child result", nil, nil)}
	registry, err := MakeRegistry(RegistryOptions{Subagent: executor})
	if err != nil {
		t.Fatal(err)
	}
	tool, ok := registry.Get("spawn_agent")
	if !ok {
		t.Fatal("spawn_agent was not registered")
	}
	if tool.BackendKey != BackendSubagent || !tool.ParallelSafe {
		t.Fatalf("spawn_agent routing = backend %q parallel=%v", tool.BackendKey, tool.ParallelSafe)
	}
	if !tool.SideEffects.External || !tool.SideEffects.Network || tool.SideEffects.Mutating || len(tool.SideEffects.WriteArgs) != 0 {
		t.Fatalf("spawn_agent side effects = %#v", tool.SideEffects)
	}
	if len(tool.Params) != 1 || tool.Params[0].Name != "prompt" || tool.Params[0].Type != "string" {
		t.Fatalf("spawn_agent params = %#v", tool.Params)
	}

	type contextKey struct{}
	ctx := context.WithValue(context.Background(), contextKey{}, "sentinel")
	result := registry.RunResult("spawn_agent", map[string]any{"prompt": "inspect the registry"}, RegistryRunOptions{Context: ctx})
	if !result.OK || result.Content != "child result" {
		t.Fatalf("spawn_agent result = %#v", result)
	}
	fake := executor
	fake.mu.Lock()
	calls := fake.calls
	prompts := append([]string(nil), fake.prompts...)
	contexts := append([]context.Context(nil), fake.contexts...)
	fake.mu.Unlock()
	if calls != 1 || len(prompts) != 1 || prompts[0] != "inspect the registry" {
		t.Fatalf("subagent calls=%d prompts=%v", calls, prompts)
	}
	if len(contexts) != 1 || contexts[0] != ctx || contexts[0].Value(contextKey{}) != "sentinel" {
		t.Fatalf("subagent context = %#v, want the registry context", contexts)
	}
}

func TestMakeRegistryWithoutSubagentDoesNotExposeTool(t *testing.T) {
	registry, err := MakeRegistry(RegistryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := registry.Get("spawn_agent"); ok {
		t.Fatal("spawn_agent was registered without an executor")
	}
	result := registry.RunResult("spawn_agent", map[string]any{"prompt": "unexpected"})
	if result.ErrorType != ErrorType("tool_not_found") {
		t.Fatalf("missing spawn_agent result = %#v", result)
	}
}

func TestSpawnAgentValidatesPromptBeforeBackend(t *testing.T) {
	executor := &registrySubagentExecutorFake{result: SuccessResult("unexpected", nil, nil)}
	registry, err := MakeRegistry(RegistryOptions{Subagent: executor})
	if err != nil {
		t.Fatal(err)
	}
	result := registry.RunResult("spawn_agent", map[string]any{})
	if result.ErrorType != ErrorType("parameter_error") {
		t.Fatalf("missing prompt result = %#v", result)
	}
	executor.mu.Lock()
	calls := executor.calls
	executor.mu.Unlock()
	if calls != 0 {
		t.Fatalf("backend calls = %d, want 0 after validation failure", calls)
	}
}

func TestMakeRegistryComposesDefaultsAndDependencies(t *testing.T) {
	registry, err := MakeRegistry(RegistryOptions{
		Skills: []NormalizedSkill{{ID: "demo", Name: "Demo"}},
		MCP:    namedRegistryMCP{name: "mcp"},
	})
	if err != nil {
		t.Fatal(err)
	}
	schema, err := registry.Schema()
	if err != nil {
		t.Fatal(err)
	}
	if len(schema) != 12 || schema[0]["name"] != "read" || schema[8]["name"] != "patch" || schema[9]["name"] != "list_skills" || schema[10]["name"] != "load_skill" || schema[11]["name"] != "mcp__current__tool" {
		t.Fatalf("builtin schema = %#v", schema)
	}
	path := filepath.Join(t.TempDir(), "default-store.txt")
	result := registry.RunResult("write", map[string]any{"path": path, "content": "ok"})
	if !result.OK {
		t.Fatalf("default registry write = %#v", result)
	}
}

type failingRegistryMCP struct{ err error }

func (fake failingRegistryMCP) ToolSchemas(context.Context) ([]map[string]any, error) {
	return nil, fake.err
}

func (failingRegistryMCP) CallResult(context.Context, string, map[string]any) (ToolResult, error) {
	return SuccessResult("unexpected", nil, nil), nil
}

func TestToolRegistryPropagatesMCPRefreshErrors(t *testing.T) {
	wantErr := errors.New("refresh unavailable")
	registry := NewToolRegistry(nil)
	if err := registry.RegisterMCP(failingRegistryMCP{err: wantErr}); !errors.Is(err, wantErr) {
		t.Fatalf("RegisterMCP() error = %v, want %v", err, wantErr)
	}
	if _, err := registry.Schema(); !errors.Is(err, wantErr) {
		t.Fatalf("Schema() error = %v, want %v", err, wantErr)
	}
	composed, err := MakeRegistry(RegistryOptions{MCP: failingRegistryMCP{err: wantErr}})
	if composed != nil || !errors.Is(err, wantErr) {
		t.Fatalf("MakeRegistry() = (%#v, %v), want nil refresh error", composed, err)
	}
}

type namedRegistryMCP struct{ name string }

func (fake namedRegistryMCP) ToolSchemas(context.Context) ([]map[string]any, error) {
	return []map[string]any{{
		"name": "mcp__current__tool", "description": "tool",
		"input_schema": map[string]any{"type": "object", "properties": map[string]any{}},
	}}, nil
}

func (fake namedRegistryMCP) CallResult(context.Context, string, map[string]any) (ToolResult, error) {
	return SuccessResult(fake.name, nil, nil), nil
}

func TestToolRegistryReplacesMCPBackend(t *testing.T) {
	registry := NewToolRegistry(nil)
	if err := registry.RegisterMCP(namedRegistryMCP{name: "first"}); err != nil {
		t.Fatal(err)
	}
	if err := registry.RegisterMCP(namedRegistryMCP{name: "second"}); err != nil {
		t.Fatal(err)
	}
	result := registry.RunResult("mcp__current__tool", map[string]any{})
	if !result.OK || result.Content != "second" {
		t.Fatalf("replacement MCP result = %#v", result)
	}
}

func TestToolRegistryConvertsSerializationFailureBeforeRun(t *testing.T) {
	registry := NewToolRegistry(nil)
	registry.Register(Tool{Name: "bad-result"})
	registry.AddBackend(&recordingBackend{
		supports: true,
		result:   SuccessResult("looks successful", Metadata{"unsupported": make(chan int)}, nil),
	})
	result := registry.RunResult("bad-result", map[string]any{})
	if result.OK || result.ErrorType != ErrorTypeInternal || !strings.Contains(result.Content, "serializing tool result") {
		t.Fatalf("RunResult() = %#v", result)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(registry.Run("bad-result", map[string]any{})), &payload); err != nil {
		t.Fatalf("Run() returned non-JSON failure: %v", err)
	}
	if payload["error"] != true || payload["type"] != string(ErrorTypeInternal) {
		t.Fatalf("Run() payload = %#v", payload)
	}
}

func TestRegistryErrorResultKeepsTypedErrors(t *testing.T) {
	fatal := NewFatalError("bad", ErrorType("bad_type"), "fix")
	result := registryErrorResult(fmt.Errorf("context: %w", fatal))
	if result.ErrorType != ErrorType("bad_type") || result.Suggestion != "fix" {
		t.Fatalf("fatal result = %#v", result)
	}
}

func TestToolRegistryConvertsBackendPanicsToStructuredResults(t *testing.T) {
	registry := NewToolRegistry(nil)
	registry.Register(Tool{Name: "panic"})
	registry.AddBackend(panickingBackend{})
	result := registry.RunResult("panic", map[string]any{})
	if result.ErrorType != ErrorTypeInternal || result.OK {
		t.Fatalf("panic result = %#v", result)
	}
}

type panickingBackend struct{}

func (panickingBackend) Supports(Tool) bool { panic("backend panic") }

func (panickingBackend) Execute(context.Context, Tool, map[string]any) (ToolResult, error) {
	panic("unreachable")
}
