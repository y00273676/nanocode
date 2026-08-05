package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// subagentRecordingExecutor 记录 backend 是否原样转发了调用边界。
type subagentRecordingExecutor struct {
	mu       sync.Mutex
	calls    int
	prompts  []string
	contexts []context.Context
	result   ToolResult
	err      error
}

func (e *subagentRecordingExecutor) Run(ctx context.Context, prompt string) (ToolResult, error) {
	e.mu.Lock()
	e.calls++
	e.prompts = append(e.prompts, prompt)
	e.contexts = append(e.contexts, ctx)
	result, err := e.result, e.err
	e.mu.Unlock()
	return result, err
}

// subagentProviderCall 是 fake provider 收到的一次不可变快照。
type subagentProviderCall struct {
	Messages     []map[string]any
	SystemPrompt string
	Schema       []map[string]any
	Context      context.Context
}

// subagentTestProvider 是并发安全的可编程 provider fake。
// 它在 Complete 内深拷贝消息和 schema，避免测试观察值与 agent 状态互相串改。
type subagentTestProvider struct {
	mu               sync.Mutex
	id               int
	response         func(int, subagentProviderCall) (map[string]any, error)
	calls            []subagentProviderCall
	blockUntilCancel bool
	started          chan struct{}
	returned         chan struct{}
	startedOnce      sync.Once
	returnedOnce     sync.Once
	sawToolNotFound  bool
}

func (p *subagentTestProvider) Complete(
	ctx context.Context,
	messages []map[string]any,
	systemPrompt string,
	schema []map[string]any,
	_ TextCallback,
) (map[string]any, error) {
	p.mu.Lock()
	callIndex := len(p.calls)
	call := subagentProviderCall{
		Messages:     cloneSubagentMessages(messages),
		SystemPrompt: systemPrompt,
		Schema:       cloneSubagentSchema(schema),
		Context:      ctx,
	}
	p.calls = append(p.calls, call)
	p.mu.Unlock()

	if p.started != nil {
		p.startedOnce.Do(func() { close(p.started) })
	}
	if p.blockUntilCancel {
		select {
		case <-ctx.Done():
			if p.returned != nil {
				p.returnedOnce.Do(func() { close(p.returned) })
			}
			return nil, ctx.Err()
		}
	}
	if p.response == nil {
		return subagentTextResponse("", nil), nil
	}
	return p.response(callIndex, call)
}

func (p *subagentTestProvider) ModelName() string { return fmt.Sprintf("subagent-test-%d", p.id) }

func (p *subagentTestProvider) UsageStats() UsageStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return UsageStats{Requests: len(p.calls)}
}

func (p *subagentTestProvider) callsSnapshot() []subagentProviderCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	calls := make([]subagentProviderCall, len(p.calls))
	copy(calls, p.calls)
	return calls
}

func (p *subagentTestProvider) markToolNotFound() {
	p.mu.Lock()
	p.sawToolNotFound = true
	p.mu.Unlock()
}

func (p *subagentTestProvider) sawToolNotFoundResult() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sawToolNotFound
}

// subagentTestFactory 为每次 Run 生成一个独立 provider，并安全记录实例。
type subagentTestFactory struct {
	mu           sync.Mutex
	makeProvider func(int) *subagentTestProvider
	providers    []*subagentTestProvider
	err          error
}

func (f *subagentTestFactory) Create() (ModelProvider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if f.makeProvider == nil {
		return nil, nil
	}
	provider := f.makeProvider(len(f.providers))
	f.providers = append(f.providers, provider)
	return provider, nil
}

func (f *subagentTestFactory) providersSnapshot() []*subagentTestProvider {
	f.mu.Lock()
	defer f.mu.Unlock()
	providers := make([]*subagentTestProvider, len(f.providers))
	copy(providers, f.providers)
	return providers
}

func TestSubagentToolSchemaAndBackendContext(t *testing.T) {
	tool := SpawnAgentTool()

	booleanCases := []struct {
		name string
		got  bool
		want bool
	}{
		{name: "parallel safe", got: tool.ParallelSafe, want: true},
		{name: "external side effect", got: tool.SideEffects.External, want: true},
		{name: "network side effect", got: tool.SideEffects.Network, want: true},
		{name: "not mutating", got: tool.SideEffects.Mutating, want: false},
	}
	for _, tc := range booleanCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Fatalf("got %v, want %v", tc.got, tc.want)
			}
		})
	}

	if tool.Name != "spawn_agent" || tool.BackendKey != BackendSubagent || tool.Category != ToolCategoryRead {
		t.Fatalf("tool identity = %#v", tool)
	}
	if len(tool.Params) != 1 || tool.Params[0].Name != "prompt" || tool.Params[0].Type != "string" {
		t.Fatalf("tool params = %#v", tool.Params)
	}
	if len(tool.SideEffects.WriteArgs) != 0 {
		t.Fatalf("spawn_agent declares write args: %#v", tool.SideEffects.WriteArgs)
	}

	schema := tool.Schema()
	inputSchema, ok := schema["input_schema"].(map[string]any)
	if !ok {
		t.Fatalf("input schema = %#v", schema["input_schema"])
	}
	properties, ok := inputSchema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties = %#v", inputSchema["properties"])
	}
	promptProperty, ok := properties["prompt"].(map[string]any)
	if !ok || promptProperty["type"] != "string" {
		t.Fatalf("prompt property = %#v", properties["prompt"])
	}
	required, ok := inputSchema["required"].([]string)
	if !ok || len(required) != 1 || required[0] != "prompt" {
		t.Fatalf("required = %#v", inputSchema["required"])
	}

	type contextKey struct{}
	wantContext := context.WithValue(context.Background(), contextKey{}, "sentinel")
	executor := &subagentRecordingExecutor{result: SuccessResult("delegated", Metadata{"marker": "kept"}, nil)}
	backend := NewSubagentToolBackend(executor)
	if !backend.Supports(tool) {
		t.Fatal("subagent backend does not support spawn_agent")
	}
	got, err := backend.Execute(wantContext, tool, map[string]any{"prompt": "inspect this"})
	if err != nil {
		t.Fatalf("backend.Execute() error = %v", err)
	}
	if !got.OK || got.Content != "delegated" || got.Metadata["marker"] != "kept" {
		t.Fatalf("backend result = %#v", got)
	}

	executor.mu.Lock()
	defer executor.mu.Unlock()
	if executor.calls != 1 || len(executor.prompts) != 1 || executor.prompts[0] != "inspect this" {
		t.Fatalf("backend calls=%d prompts=%v", executor.calls, executor.prompts)
	}
	if len(executor.contexts) != 1 || executor.contexts[0] != wantContext {
		t.Fatalf("backend context = %#v, want original context", executor.contexts)
	}
}

func TestSubagentRunnerSuccessfulChildReadOnlySchemaAndMetadata(t *testing.T) {
	factory := &subagentTestFactory{
		makeProvider: func(id int) *subagentTestProvider {
			return &subagentTestProvider{
				id: id,
				response: func(_ int, _ subagentProviderCall) (map[string]any, error) {
					return subagentTextResponse("调查完成", map[string]any{
						"input_tokens":  7,
						"output_tokens": 11,
					}), nil
				},
			}
		},
	}
	runner := NewSubagentRunner(SubagentRunnerOptions{
		CWD:             t.TempDir(),
		Skills:          []NormalizedSkill{{ID: "go-way", Name: "the-go-way", Description: "Go guidance", Path: "/skills/go-way", Source: "test"}},
		ProviderFactory: factory.Create,
	})

	result, err := runner.Run(context.Background(), "检查子 agent 边界")
	if err != nil {
		t.Fatalf("runner.Run() error = %v", err)
	}
	if !result.OK || result.Content != "调查完成" {
		t.Fatalf("runner result = %#v", result)
	}

	providers := factory.providersSnapshot()
	if len(providers) != 1 {
		t.Fatalf("provider instances = %d, want 1", len(providers))
	}
	calls := providers[0].callsSnapshot()
	if len(calls) != 1 {
		t.Fatalf("provider calls = %d, want 1", len(calls))
	}
	if len(calls[0].Messages) != 1 || calls[0].Messages[0]["role"] != "user" || calls[0].Messages[0]["content"] != "检查子 agent 边界" {
		t.Fatalf("initial child messages = %#v", calls[0].Messages)
	}
	wantTools := []string{"read", "glob", "grep", "list_skills", "load_skill"}
	if gotTools := subagentSchemaNames(calls[0].Schema); !sameStrings(gotTools, wantTools) {
		t.Fatalf("child schema = %v, want %v", gotTools, wantTools)
	}
	for _, forbidden := range []string{"write", "edit", "patch", "bash", "undo", "mcp__server__tool", "spawn_agent"} {
		if containsString(subagentSchemaNames(calls[0].Schema), forbidden) {
			t.Fatalf("child schema exposes forbidden tool %q: %v", forbidden, subagentSchemaNames(calls[0].Schema))
		}
	}

	metrics, ok := result.Metadata["metrics"].(map[string]any)
	if !ok {
		t.Fatalf("metrics metadata = %#v", result.Metadata["metrics"])
	}
	for _, tc := range []struct {
		name string
		want any
	}{
		{name: "api requests", want: 1},
		{name: "tasks started", want: 1},
		{name: "tasks completed", want: 1},
		{name: "input tokens", want: 7},
		{name: "output tokens", want: 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := map[string]string{
				"api requests":    "api_requests",
				"tasks started":   "tasks_started",
				"tasks completed": "tasks_completed",
				"input tokens":    "input_tokens",
				"output tokens":   "output_tokens",
			}[tc.name]
			if metrics[key] != tc.want {
				t.Fatalf("metrics[%q] = %#v, want %#v", key, metrics[key], tc.want)
			}
		})
	}
}

func TestSubagentRunnerUsesIndependentProvidersAndMessages(t *testing.T) {
	factory := &subagentTestFactory{
		makeProvider: func(id int) *subagentTestProvider {
			return &subagentTestProvider{
				id: id,
				response: func(_ int, _ subagentProviderCall) (map[string]any, error) {
					return subagentTextResponse(fmt.Sprintf("child-%d", id), nil), nil
				},
			}
		},
	}
	runner := NewSubagentRunner(SubagentRunnerOptions{
		CWD:             t.TempDir(),
		ProviderFactory: factory.Create,
	})

	for _, prompt := range []string{"调查第一项", "调查第二项"} {
		result, err := runner.Run(context.Background(), prompt)
		if err != nil {
			t.Fatalf("runner.Run(%q) error = %v", prompt, err)
		}
		if !result.OK || !strings.Contains(result.Content, "child-") {
			t.Fatalf("runner.Run(%q) result = %#v", prompt, result)
		}
	}

	providers := factory.providersSnapshot()
	if len(providers) != 2 || providers[0] == providers[1] {
		t.Fatalf("provider instances = %#v, want two independent instances", providers)
	}
	wantPrompts := []string{"调查第一项", "调查第二项"}
	for index, provider := range providers {
		calls := provider.callsSnapshot()
		if len(calls) != 1 {
			t.Fatalf("provider[%d] calls = %d, want 1", index, len(calls))
		}
		if len(calls[0].Messages) != 1 || calls[0].Messages[0]["role"] != "user" || calls[0].Messages[0]["content"] != wantPrompts[index] {
			t.Fatalf("provider[%d] messages = %#v, want only %q", index, calls[0].Messages, wantPrompts[index])
		}
	}
}

func TestSubagentRunnerRejectsForbiddenChildTools(t *testing.T) {
	tests := []struct {
		name      string
		toolName  string
		toolInput func(string) map[string]any
	}{
		{
			name:     "write",
			toolName: "write",
			toolInput: func(path string) map[string]any {
				return map[string]any{"path": path, "content": "should not be written"}
			},
		},
		{
			name:     "nested spawn",
			toolName: "spawn_agent",
			toolInput: func(string) map[string]any {
				return map[string]any{"prompt": "nested investigation"}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			path := filepath.Join(directory, "protected.txt")
			before := []byte("original\n")
			if err := os.WriteFile(path, before, 0o600); err != nil {
				t.Fatal(err)
			}

			provider := &subagentTestProvider{}
			provider.response = func(callIndex int, call subagentProviderCall) (map[string]any, error) {
				switch callIndex {
				case 0:
					return subagentToolResponse("forbidden-1", tc.toolName, tc.toolInput(path), nil), nil
				case 1:
					if !strings.Contains(subagentMessagesJSON(call.Messages), "tool_not_found") {
						return nil, errors.New("child did not receive structured tool_not_found result")
					}
					provider.markToolNotFound()
					return subagentTextResponse("最终调查文本", nil), nil
				default:
					return nil, fmt.Errorf("unexpected provider call %d", callIndex)
				}
			}
			factory := &subagentTestFactory{makeProvider: func(int) *subagentTestProvider { return provider }}
			runner := NewSubagentRunner(SubagentRunnerOptions{
				CWD:             directory,
				ProviderFactory: factory.Create,
			})

			result, err := runner.Run(context.Background(), "请调查受保护文件")
			if err != nil {
				t.Fatalf("runner.Run() error = %v", err)
			}
			if !result.OK || result.Content != "最终调查文本" {
				t.Fatalf("runner result = %#v", result)
			}
			if !provider.sawToolNotFoundResult() {
				t.Fatal("provider did not observe tool_not_found")
			}
			if got, readErr := os.ReadFile(path); readErr != nil {
				t.Fatal(readErr)
			} else if string(got) != string(before) {
				t.Fatalf("protected file changed from %q to %q", before, got)
			}
		})
	}
}

func TestSubagentRunnerParentCancellationReturnsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	provider := &subagentTestProvider{
		started:          make(chan struct{}),
		returned:         make(chan struct{}),
		blockUntilCancel: true,
	}
	factory := &subagentTestFactory{makeProvider: func(int) *subagentTestProvider { return provider }}
	runner := NewSubagentRunner(SubagentRunnerOptions{
		CWD:             t.TempDir(),
		ProviderFactory: factory.Create,
	})

	type runResult struct {
		result ToolResult
		err    error
	}
	done := make(chan runResult, 1)
	go func() {
		result, err := runner.Run(ctx, "等待取消")
		done <- runResult{result: result, err: err}
	}()
	waitSubagentChannel(t, provider.started, "provider start")
	cancel()
	waitSubagentChannel(t, provider.returned, "provider cancellation")

	var run runResult
	select {
	case run = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not finish after parent cancellation")
	}
	if run.err != nil {
		t.Fatalf("runner.Run() error = %v", run.err)
	}
	if run.result.OK || run.result.ErrorType != ErrorType("cancelled") {
		t.Fatalf("cancelled result = %#v", run.result)
	}
	termination, ok := run.result.Metadata["termination"].(map[string]any)
	if !ok || termination["reason"] != string(TerminationCancelled) {
		t.Fatalf("cancelled termination metadata = %#v", run.result.Metadata["termination"])
	}
}

func TestSubagentRunnerBudgetTermination(t *testing.T) {
	tests := []struct {
		name       string
		budget     RuntimeBudget
		responses  []map[string]any
		wantReason TerminationReason
		wantCalls  int
	}{
		{
			name: "tool round limit",
			budget: RuntimeBudget{
				MaxToolRounds: subagentIntPointer(1),
			},
			responses: []map[string]any{
				subagentToolResponse("round-1", "read", map[string]any{"path": "/does/not/exist"}, nil),
				subagentToolResponse("round-2", "read", map[string]any{"path": "/does/not/exist"}, nil),
			},
			wantReason: TerminationToolRoundLimit,
			wantCalls:  2,
		},
		{
			name: "token limit",
			budget: RuntimeBudget{
				MaxTokens: subagentIntPointer(1),
			},
			responses: []map[string]any{
				subagentToolResponse("token-1", "read", map[string]any{"path": "/does/not/exist"}, map[string]any{
					"input_tokens": 1,
				}),
			},
			wantReason: TerminationTokenLimit,
			wantCalls:  1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			provider := &subagentTestProvider{
				response: func(callIndex int, _ subagentProviderCall) (map[string]any, error) {
					if callIndex >= len(tc.responses) {
						return nil, fmt.Errorf("unexpected provider call %d", callIndex)
					}
					return cloneSubagentMap(tc.responses[callIndex]), nil
				},
			}
			factory := &subagentTestFactory{makeProvider: func(int) *subagentTestProvider { return provider }}
			runner := NewSubagentRunner(SubagentRunnerOptions{
				CWD:             t.TempDir(),
				ProviderFactory: factory.Create,
				Budget:          tc.budget,
			})

			result, err := runner.Run(context.Background(), "触发资源上限")
			if err != nil {
				t.Fatalf("runner.Run() error = %v", err)
			}
			if result.OK || result.ErrorType != ErrorType(tc.wantReason) {
				t.Fatalf("budget result = %#v, want %q", result, tc.wantReason)
			}
			if calls := len(provider.callsSnapshot()); calls != tc.wantCalls {
				t.Fatalf("provider calls = %d, want %d", calls, tc.wantCalls)
			}
			termination, ok := result.Metadata["termination"].(map[string]any)
			if !ok || termination["reason"] != string(tc.wantReason) {
				t.Fatalf("termination metadata = %#v", result.Metadata["termination"])
			}
		})
	}
}

func TestSubagentRunnerProviderFactoryAndEmptyResultErrors(t *testing.T) {
	tests := []struct {
		name          string
		factory       func() (ModelProvider, error)
		wantErrorType ErrorType
	}{
		{
			name: "provider factory error",
			factory: func() (ModelProvider, error) {
				return nil, errors.New("provider unavailable")
			},
			wantErrorType: ErrorType("subagent_provider_error"),
		},
		{
			name: "nil provider",
			factory: func() (ModelProvider, error) {
				return nil, nil
			},
			wantErrorType: ErrorType("subagent_provider_error"),
		},
		{
			name: "empty final text",
			factory: func() (ModelProvider, error) {
				return &subagentTestProvider{
					response: func(int, subagentProviderCall) (map[string]any, error) {
						return subagentTextResponse("   ", nil), nil
					},
				}, nil
			},
			wantErrorType: ErrorType("subagent_empty_result"),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner := NewSubagentRunner(SubagentRunnerOptions{
				CWD:             t.TempDir(),
				ProviderFactory: tc.factory,
			})
			result, err := runner.Run(context.Background(), "检查 provider 边界")
			if err != nil {
				t.Fatalf("runner.Run() error = %v", err)
			}
			if result.OK || result.ErrorType != tc.wantErrorType {
				t.Fatalf("result = %#v, want error type %q", result, tc.wantErrorType)
			}
			if result.Metadata["metrics"] == nil {
				t.Fatalf("structured failure omitted metrics metadata: %#v", result.Metadata)
			}
		})
	}
}

func subagentTextResponse(text string, usage map[string]any) map[string]any {
	response := map[string]any{
		"content": []any{map[string]any{"type": "text", "text": text}},
	}
	if usage != nil {
		response["usage"] = usage
	}
	return response
}

func subagentToolResponse(id, name string, input map[string]any, usage map[string]any) map[string]any {
	response := map[string]any{
		"content": []any{map[string]any{
			"type":  "tool_use",
			"id":    id,
			"name":  name,
			"input": input,
		}},
	}
	if usage != nil {
		response["usage"] = usage
	}
	return response
}

func subagentSchemaNames(schema []map[string]any) []string {
	names := make([]string, 0, len(schema))
	for _, item := range schema {
		if name, ok := item["name"].(string); ok {
			names = append(names, name)
		}
	}
	return names
}

func subagentMessagesJSON(messages []map[string]any) string {
	encoded, _ := json.Marshal(messages)
	return string(encoded)
}

func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func subagentIntPointer(value int) *int { return &value }

func waitSubagentChannel(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func cloneSubagentMessages(messages []map[string]any) []map[string]any {
	if messages == nil {
		return nil
	}
	return cloneSubagentValue(messages).([]map[string]any)
}

func cloneSubagentSchema(schema []map[string]any) []map[string]any {
	if schema == nil {
		return nil
	}
	return cloneSubagentValue(schema).([]map[string]any)
}

func cloneSubagentMap(value map[string]any) map[string]any {
	if value == nil {
		return nil
	}
	return cloneSubagentValue(value).(map[string]any)
}

func cloneSubagentValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		cloned := make(map[string]any, len(typed))
		for key, item := range typed {
			cloned[key] = cloneSubagentValue(item)
		}
		return cloned
	case Metadata:
		cloned := make(Metadata, len(typed))
		for key, item := range typed {
			cloned[key] = cloneSubagentValue(item)
		}
		return cloned
	case ContentBlock:
		cloned := make(ContentBlock, len(typed))
		for key, item := range typed {
			cloned[key] = cloneSubagentValue(item)
		}
		return cloned
	case []map[string]any:
		cloned := make([]map[string]any, len(typed))
		for index, item := range typed {
			cloned[index] = cloneSubagentValue(item).(map[string]any)
		}
		return cloned
	case []ContentBlock:
		cloned := make([]ContentBlock, len(typed))
		for index, item := range typed {
			cloned[index] = cloneSubagentValue(item).(ContentBlock)
		}
		return cloned
	case []any:
		cloned := make([]any, len(typed))
		for index, item := range typed {
			cloned[index] = cloneSubagentValue(item)
		}
		return cloned
	case []string:
		return append([]string(nil), typed...)
	default:
		return value
	}
}
