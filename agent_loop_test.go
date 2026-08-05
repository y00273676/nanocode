package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
)

type batchStoreFake struct {
	mu sync.Mutex

	beginCalls    int
	commitCalls   int
	discardCalls  int
	rollbackCalls int
	rollbackErr   error
}

func (s *batchStoreFake) BeginBatch() {
	s.mu.Lock()
	s.beginCalls++
	s.mu.Unlock()
}

func (s *batchStoreFake) CommitBatch() {
	s.mu.Lock()
	s.commitCalls++
	s.mu.Unlock()
}

func (s *batchStoreFake) DiscardBatch() {
	s.mu.Lock()
	s.discardCalls++
	s.mu.Unlock()
}

func (s *batchStoreFake) RollbackBatch() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rollbackCalls++
	return s.rollbackErr
}

type discardBatchStoreFake struct {
	beginCalls, commitCalls, discardCalls int
}

func (s *discardBatchStoreFake) BeginBatch()   { s.beginCalls++ }
func (s *discardBatchStoreFake) CommitBatch()  { s.commitCalls++ }
func (s *discardBatchStoreFake) DiscardBatch() { s.discardCalls++ }

func registryWithTools(tools ...Tool) *ToolRegistry {
	registry := NewToolRegistry(nil)
	registry.RegisterBuiltins(tools)
	return registry
}

func toolUse(id, name string, input map[string]any) ContentBlock {
	return ContentBlock{"type": "tool_use", "id": id, "name": name, "input": input}
}

func TestRunToolBatchParallelSafePreservesInputOrder(t *testing.T) {
	started := make(chan string, 2)
	release := make(chan struct{})
	makeTool := func(name string) Tool {
		return Tool{
			Name: name, BackendKey: BackendBuiltin, ParallelSafe: true,
			Handler: func(map[string]any) (ToolResult, error) {
				started <- name
				<-release
				return SuccessResult(name, nil, nil), nil
			},
		}
	}
	registry := registryWithTools(makeTool("first"), makeTool("second"))
	store := &batchStoreFake{}
	type outcome struct {
		results []map[string]any
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		results, err := RunToolBatch(t.Context(), registry, []ContentBlock{
			toolUse("a", "first", map[string]any{}),
			toolUse("b", "second", map[string]any{}),
		}, ToolBatchOptions{Store: store})
		done <- outcome{results: results, err: err}
	}()

	seen := []string{<-started, <-started}
	slices.Sort(seen)
	if !slices.Equal(seen, []string{"first", "second"}) {
		t.Fatalf("started = %v", seen)
	}
	close(release)
	result := <-done
	if result.err != nil {
		t.Fatal(result.err)
	}
	if result.results[0]["tool_use_id"] != "a" || result.results[1]["tool_use_id"] != "b" {
		t.Fatalf("results = %#v", result.results)
	}
	if store.beginCalls != 1 || store.commitCalls != 1 || store.rollbackCalls != 0 {
		t.Fatalf("store = %#v", store)
	}
}

func TestRunToolBatchPrintsByDefaultUsingDeclaredParamOrder(t *testing.T) {
	registry := registryWithTools(Tool{
		Name: "read", BackendKey: BackendBuiltin,
		Params: []Param{{Name: "path"}, {Name: "unused"}},
		Handler: func(map[string]any) (ToolResult, error) {
			return SuccessResult("contents", nil, nil), nil
		},
	})
	var output bytes.Buffer
	_, err := RunToolBatch(t.Context(), registry, []ContentBlock{
		toolUse("read-1", "read", map[string]any{"unused": "later", "path": []any{"demo", true}}),
	}, ToolBatchOptions{Store: &batchStoreFake{}, ResultWriter: &output})
	if err != nil {
		t.Fatal(err)
	}
	want := Green + "⏺ Read" + Reset + "(" + Dim + "['demo', True]" + Reset + ")"
	if !strings.Contains(output.String(), want) {
		t.Fatalf("default batch output = %q, want preview %q", output.String(), want)
	}
}

func TestRunToolBatchCapsParallelWorkersAtEight(t *testing.T) {
	started := make(chan struct{}, 9)
	release := make(chan struct{})
	tools := make([]Tool, 9)
	blocks := make([]ContentBlock, 9)
	for index := range 9 {
		name := fmt.Sprintf("safe-%d", index)
		tools[index] = Tool{
			Name: name, BackendKey: BackendBuiltin, ParallelSafe: true,
			Handler: func(map[string]any) (ToolResult, error) {
				started <- struct{}{}
				<-release
				return SuccessResult("ok", nil, nil), nil
			},
		}
		blocks[index] = toolUse(fmt.Sprintf("id-%d", index), name, map[string]any{})
	}
	done := make(chan error, 1)
	go func() {
		_, err := RunToolBatch(t.Context(), registryWithTools(tools...), blocks, ToolBatchOptions{Store: &batchStoreFake{}})
		done <- err
	}()
	for range 8 {
		<-started
	}
	select {
	case <-started:
		t.Fatal("more than eight tools started concurrently")
	default:
	}
	close(release)
	<-started
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRunToolBatchHooksForceSerialExecution(t *testing.T) {
	firstStarted := make(chan struct{}, 1)
	secondStarted := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	registry := registryWithTools(
		Tool{
			Name: "first", BackendKey: BackendBuiltin, ParallelSafe: true,
			Handler: func(map[string]any) (ToolResult, error) {
				firstStarted <- struct{}{}
				<-releaseFirst
				return SuccessResult("first", nil, nil), nil
			},
		},
		Tool{
			Name: "second", BackendKey: BackendBuiltin, ParallelSafe: true,
			Handler: func(map[string]any) (ToolResult, error) {
				secondStarted <- struct{}{}
				return SuccessResult("second", nil, nil), nil
			},
		},
	)
	done := make(chan error, 1)
	go func() {
		_, err := RunToolBatch(t.Context(), registry, []ContentBlock{
			toolUse("a", "first", map[string]any{}), toolUse("b", "second", map[string]any{}),
		}, ToolBatchOptions{Store: &batchStoreFake{}, Hooks: NewHookRunner(nil, t.TempDir(), nil)})
		done <- err
	}()
	<-firstStarted
	select {
	case <-secondStarted:
		t.Fatal("second tool started before first completed")
	default:
	}
	close(releaseFirst)
	<-secondStarted
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRunToolBatchRollbackRewritesWritesButMetricsUseOriginalResults(t *testing.T) {
	registry := registryWithTools(
		Tool{
			Name: "write", BackendKey: BackendBuiltin,
			SideEffects: SideEffectMetadata{WriteArgs: []string{"path"}},
			Handler:     func(map[string]any) (ToolResult, error) { return SuccessResult("ok", nil, nil), nil },
		},
		Tool{
			Name: "fail", BackendKey: BackendBuiltin,
			Handler: func(map[string]any) (ToolResult, error) {
				return FatalResult("command_failed", "failed", "", nil, nil), nil
			},
		},
	)
	store := &batchStoreFake{}
	metrics := &Metrics{}
	var observed []ToolResult
	results, err := RunToolBatch(t.Context(), registry, []ContentBlock{
		toolUse("write-1", "write", map[string]any{"path": "demo"}),
		toolUse("fail-1", "fail", map[string]any{}),
	}, ToolBatchOptions{
		Store: store, Metrics: metrics,
		ResultObserver: func(results []ToolResult) error {
			observed = append([]ToolResult(nil), results...)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if store.rollbackCalls != 1 || store.commitCalls != 0 {
		t.Fatalf("store = %#v", store)
	}
	if results[0]["is_error"] != true || results[1]["is_error"] != true {
		t.Fatalf("results = %#v", results)
	}
	var rewritten map[string]any
	if err := json.Unmarshal([]byte(results[0]["content"].(string)), &rewritten); err != nil {
		t.Fatal(err)
	}
	if rewritten["type"] != "rolled_back" || rewritten["metadata"].(map[string]any)["rolled_back"] != true {
		t.Fatalf("rewritten = %#v", rewritten)
	}
	if len(observed) != 2 || observed[0].IsFailure() || !observed[1].IsFailure() {
		t.Fatalf("observed = %#v", observed)
	}
	if metrics.ToolFailures != 1 || metrics.FailedBatches != 1 || metrics.RecoveredBatches != 1 {
		t.Fatalf("metrics = %#v", metrics)
	}
}

func TestRunToolBatchDiscardAndRollbackError(t *testing.T) {
	registry := registryWithTools(Tool{
		Name: "fail", BackendKey: BackendBuiltin,
		Handler: func(map[string]any) (ToolResult, error) {
			return FatalResult("failed", "failed", "", nil, nil), nil
		},
	})
	blocks := []ContentBlock{toolUse("failed", "fail", map[string]any{})}

	discard := &discardBatchStoreFake{}
	metrics := &Metrics{}
	if _, err := RunToolBatch(t.Context(), registry, blocks, ToolBatchOptions{Store: discard, Metrics: metrics}); err != nil {
		t.Fatal(err)
	}
	if discard.discardCalls != 1 || metrics.RecoveredBatches != 0 {
		t.Fatalf("discard=%#v metrics=%#v", discard, metrics)
	}

	rollback := &batchStoreFake{rollbackErr: errors.New("rollback failed")}
	metrics = &Metrics{}
	_, err := RunToolBatch(t.Context(), registry, blocks, ToolBatchOptions{Store: rollback, Metrics: metrics})
	if err == nil || err.Error() != "rollback failed" {
		t.Fatalf("RunToolBatch() error = %v", err)
	}
	if metrics.FailedBatches != 1 || metrics.RecoveredBatches != 0 {
		t.Fatalf("metrics = %#v", metrics)
	}
}

type scriptedModelProvider struct {
	mu        sync.Mutex
	responses []map[string]any
	err       error
	calls     int
	onCall    func(int, []map[string]any, []map[string]any)
}

func (p *scriptedModelProvider) Complete(
	_ context.Context,
	messages []map[string]any,
	_ string,
	schema []map[string]any,
	_ TextCallback,
) (map[string]any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	call := p.calls
	p.calls++
	if p.onCall != nil {
		p.onCall(call, messages, schema)
	}
	if p.err != nil {
		return nil, p.err
	}
	return p.responses[call], nil
}

func (*scriptedModelProvider) ModelName() string      { return "scripted" }
func (*scriptedModelProvider) UsageStats() UsageStats { return UsageStats{} }

func TestRunAgentTurnProviderToolLoopCheckpointAndMetrics(t *testing.T) {
	registry := registryWithTools(Tool{
		Name: "echo", BackendKey: BackendBuiltin, ParallelSafe: true,
		Handler: func(input map[string]any) (ToolResult, error) {
			return SuccessResult(input["text"].(string), nil, nil), nil
		},
	})
	provider := &scriptedModelProvider{responses: []map[string]any{
		{
			"content": []any{map[string]any{
				"type": "tool_use", "id": "echo-1", "name": "echo", "input": map[string]any{"text": "hello"},
			}},
			"usage": map[string]any{"input_tokens": 2, "output_tokens": 1},
		},
		{"content": []any{map[string]any{"type": "text", "text": "done"}}, "usage": map[string]any{"input_tokens": 3, "output_tokens": 2}},
	}}
	messages := []map[string]any{{"role": "user", "content": "test"}}
	schema := []map[string]any{}
	metrics := &Metrics{}
	checkpoints := 0
	completed, err := RunAgentTurn(t.Context(), AgentTurnOptions{
		Registry: registry, Messages: &messages, SystemPrompt: "system", ToolsSchema: &schema,
		Store: &batchStoreFake{}, Provider: provider, Metrics: metrics, Writer: io.Discard,
		ToolPrinter: func(string, map[string]any, string) {},
		Checkpoint:  func() error { checkpoints++; return nil },
	})
	if err != nil || !completed {
		t.Fatalf("RunAgentTurn() = %t, %v", completed, err)
	}
	if provider.calls != 2 || checkpoints != 1 {
		t.Fatalf("provider calls=%d checkpoints=%d", provider.calls, checkpoints)
	}
	if metrics.APIRequests != 2 || metrics.ToolRounds != 1 || metrics.InputTokens != 5 || metrics.OutputTokens != 3 {
		t.Fatalf("metrics = %#v", metrics)
	}
	if len(messages) != 4 || messages[1]["role"] != "assistant" || messages[2]["role"] != "user" || messages[3]["role"] != "assistant" {
		t.Fatalf("messages = %#v", messages)
	}
	toolResults := messages[2]["content"].([]map[string]any)
	if toolResults[0]["tool_use_id"] != "echo-1" {
		t.Fatalf("tool results = %#v", toolResults)
	}
}

func TestRunAgentTurnDefaultToolPrinterUsesCLIFormat(t *testing.T) {
	registry := registryWithTools(Tool{
		Name: "echo", BackendKey: BackendBuiltin, Params: []Param{{Name: "text"}},
		Handler: func(input map[string]any) (ToolResult, error) {
			return SuccessResult(input["text"].(string), nil, nil), nil
		},
	})
	provider := &scriptedModelProvider{responses: []map[string]any{
		{"content": []any{map[string]any{"type": "tool_use", "id": "echo-1", "name": "echo", "input": map[string]any{"ignored": "later", "text": "hello"}}}},
		{"content": []any{map[string]any{"type": "text", "text": "done"}}},
	}}
	messages := []map[string]any{{"role": "user", "content": "test"}}
	var output bytes.Buffer
	completed, err := RunAgentTurn(t.Context(), AgentTurnOptions{
		Registry: registry, Messages: &messages, Store: &batchStoreFake{}, Provider: provider, Writer: &output,
	})
	if err != nil || !completed {
		t.Fatalf("RunAgentTurn() = %t, %v", completed, err)
	}
	want := Green + "⏺ Echo" + Reset + "(" + Dim + "hello" + Reset + ")"
	if !strings.Contains(output.String(), want) {
		t.Fatalf("default agent tool output = %q, want %q", output.String(), want)
	}
}

type dynamicMCPFake struct {
	mu       sync.Mutex
	toolName string
}

func (m *dynamicMCPFake) ToolSchemas(context.Context) ([]map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return []map[string]any{{
		"name": "mcp__dynamic__" + m.toolName, "description": "dynamic",
		"input_schema": map[string]any{"type": "object", "properties": map[string]any{}},
	}}, nil
}

func (*dynamicMCPFake) CallResult(context.Context, string, map[string]any) (ToolResult, error) {
	return SuccessResult("ok", nil, nil), nil
}

func TestRunAgentTurnRefreshesMCPSchemaBeforeEveryModelRequest(t *testing.T) {
	mcp := &dynamicMCPFake{toolName: "old"}
	registry := NewToolRegistry(nil)
	if err := registry.RegisterMCP(mcp); err != nil {
		t.Fatal(err)
	}
	provider := &scriptedModelProvider{responses: []map[string]any{
		{"content": []any{map[string]any{
			"type": "tool_use", "id": "call-1", "name": "mcp__dynamic__old", "input": map[string]any{},
		}}},
		{"content": []any{map[string]any{"type": "text", "text": "done"}}},
	}}
	observed := make([][]string, 0, 2)
	provider.onCall = func(call int, _ []map[string]any, schema []map[string]any) {
		names := make([]string, len(schema))
		for index := range schema {
			names[index], _ = schema[index]["name"].(string)
		}
		observed = append(observed, names)
		if call == 0 {
			mcp.mu.Lock()
			mcp.toolName = "new"
			mcp.mu.Unlock()
		}
	}
	messages := []map[string]any{{"role": "user", "content": "refresh"}}
	completed, err := RunAgentTurn(t.Context(), AgentTurnOptions{
		Registry: registry, Messages: &messages, SystemPrompt: "system", Store: &batchStoreFake{}, Provider: provider,
		Writer: io.Discard, ToolPrinter: func(string, map[string]any, string) {},
	})
	if err != nil || !completed {
		t.Fatalf("RunAgentTurn() = %t, %v", completed, err)
	}
	if !slices.Contains(observed[0], "mcp__dynamic__old") || !slices.Contains(observed[1], "mcp__dynamic__new") || slices.Contains(observed[1], "mcp__dynamic__old") {
		t.Fatalf("observed schemas = %#v", observed)
	}
}

func TestRunAgentTurnRuntimeLimitAndCancellationCheckpoint(t *testing.T) {
	t.Run("tool round limit", func(t *testing.T) {
		registry := registryWithTools(Tool{
			Name: "noop", BackendKey: BackendBuiltin,
			Handler: func(map[string]any) (ToolResult, error) { return SuccessResult("same", nil, nil), nil },
		})
		provider := &scriptedModelProvider{responses: []map[string]any{
			{"content": []any{map[string]any{"type": "tool_use", "id": "one", "name": "noop", "input": map[string]any{}}}},
			{"content": []any{map[string]any{"type": "tool_use", "id": "two", "name": "noop", "input": map[string]any{}}}},
		}}
		limit := 1
		runtime, err := NewRuntimeController(RuntimeBudget{MaxToolRounds: &limit})
		if err != nil {
			t.Fatal(err)
		}
		messages := []map[string]any{{"role": "user", "content": "test"}}
		completed, err := RunAgentTurn(t.Context(), AgentTurnOptions{
			Registry: registry, Messages: &messages, Store: &batchStoreFake{}, Provider: provider,
			Runtime: runtime, Writer: io.Discard, ToolPrinter: func(string, map[string]any, string) {},
		})
		if err != nil || completed {
			t.Fatalf("RunAgentTurn() = %t, %v", completed, err)
		}
		if provider.calls != 2 || runtime.Termination().Reason != TerminationToolRoundLimit {
			t.Fatalf("calls=%d termination=%#v", provider.calls, runtime.Termination())
		}
	})

	t.Run("provider cancellation checkpoints", func(t *testing.T) {
		token := NewCancellationToken(t.Context())
		provider := &scriptedModelProvider{err: context.Canceled}
		messages := []map[string]any{{"role": "user", "content": "test"}}
		checkpoints := 0
		completed, err := RunAgentTurn(t.Context(), AgentTurnOptions{
			Registry: NewToolRegistry(nil), Messages: &messages, Store: &batchStoreFake{}, Provider: provider,
			Cancellation: token, Writer: io.Discard,
			Checkpoint: func() error { checkpoints++; return nil },
		})
		if err != nil || completed || checkpoints != 1 || !token.Cancelled() {
			t.Fatalf("completed=%t err=%v checkpoints=%d cancelled=%t", completed, err, checkpoints, token.Cancelled())
		}
	})
}

func TestRunAgentTurnInternalCancellationIsCleanedUp(t *testing.T) {
	provider := &contextCaptureProvider{response: map[string]any{"content": []any{}}}
	messages := []map[string]any{{"role": "user", "content": "test"}}
	completed, err := RunAgentTurn(t.Context(), AgentTurnOptions{
		Registry: NewToolRegistry(nil), Messages: &messages, Store: &batchStoreFake{}, Provider: provider, Writer: io.Discard,
	})
	if err != nil || !completed {
		t.Fatalf("RunAgentTurn() = %t, %v", completed, err)
	}
	select {
	case <-provider.ctx.Done():
	default:
		t.Fatal("internally-created cancellation context remained live after turn")
	}

	external := NewCancellationToken(t.Context())
	defer external.Cancel()
	provider = &contextCaptureProvider{response: map[string]any{"content": []any{}}}
	messages = []map[string]any{{"role": "user", "content": "test"}}
	completed, err = RunAgentTurn(t.Context(), AgentTurnOptions{
		Registry: NewToolRegistry(nil), Messages: &messages, Store: &batchStoreFake{}, Provider: provider,
		Cancellation: external, Writer: io.Discard,
	})
	if err != nil || !completed {
		t.Fatalf("RunAgentTurn() with caller token = %t, %v", completed, err)
	}
	select {
	case <-provider.ctx.Done():
		t.Fatal("RunAgentTurn cancelled caller-owned token")
	default:
	}
}

func TestRunAgentTurnOnlyCountsRetryableAPIFailures(t *testing.T) {
	for _, test := range []struct {
		name     string
		err      error
		wantFail int
	}{
		{name: "fatal", err: errors.New("bad request"), wantFail: 0},
		{name: "retryable", err: NewRetryableError("busy", "provider_unavailable", "", 0, false), wantFail: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := &scriptedModelProvider{err: test.err}
			messages := []map[string]any{{"role": "user", "content": "test"}}
			metrics := &Metrics{}
			_, err := RunAgentTurn(t.Context(), AgentTurnOptions{
				Registry: NewToolRegistry(nil), Messages: &messages, Store: &batchStoreFake{}, Provider: provider,
				Metrics: metrics, Writer: io.Discard,
			})
			if test.wantFail == 0 && !errors.Is(err, test.err) {
				t.Fatalf("RunAgentTurn() error = %v, want %v", err, test.err)
			}
			if test.wantFail == 1 && err != nil {
				t.Fatalf("RunAgentTurn() retryable error = %v", err)
			}
			if metrics.APIRequests != 1 || metrics.APIFailures != test.wantFail {
				t.Fatalf("metrics = %#v", metrics)
			}
		})
	}
}

type contextCaptureProvider struct {
	ctx      context.Context
	response map[string]any
}

func (p *contextCaptureProvider) Complete(ctx context.Context, _ []map[string]any, _ string, _ []map[string]any, _ TextCallback) (map[string]any, error) {
	p.ctx = ctx
	return p.response, nil
}

func (*contextCaptureProvider) ModelName() string      { return "capture" }
func (*contextCaptureProvider) UsageStats() UsageStats { return UsageStats{} }

func TestRunAgentTurnSchemaErrorAndPrepareUserMessage(t *testing.T) {
	mcp := &schemaErrorMCP{err: errors.New("refresh failed")}
	registry := NewToolRegistry(nil)
	registry.mcp = mcp
	messages := []map[string]any{{"role": "user", "content": "test"}}
	provider := &scriptedModelProvider{responses: []map[string]any{{"content": []any{}}}}
	completed, err := RunAgentTurn(t.Context(), AgentTurnOptions{
		Registry: registry, Messages: &messages, Store: &batchStoreFake{}, Provider: provider, Writer: io.Discard,
	})
	if err == nil || completed || provider.calls != 0 {
		t.Fatalf("RunAgentTurn() = %t, %v, provider calls=%d", completed, err, provider.calls)
	}

	prepared := []map[string]any{}
	complexTask := "创建项目、写测试、运行测试、修复失败测试、然后提交"
	PrepareAndAppendUserMessage(&prepared, complexTask, nil)
	if len(prepared) != 1 || prepared[0]["role"] != "user" {
		t.Fatalf("prepared = %#v", prepared)
	}
	if text := prepared[0]["content"].(string); text == complexTask {
		t.Fatalf("plan-first prompt was not appended: %q", text)
	}
}

type schemaErrorMCP struct{ err error }

func (m *schemaErrorMCP) ToolSchemas(context.Context) ([]map[string]any, error) {
	return nil, m.err
}

func (*schemaErrorMCP) CallResult(context.Context, string, map[string]any) (ToolResult, error) {
	return ToolResult{}, nil
}

func TestValidModelContentRejectsNonListAndFiltersMalformedBlocks(t *testing.T) {
	if _, err := validModelContent(map[string]any{"content": "bad"}); err == nil {
		t.Fatal("validModelContent() accepted non-list")
	}
	blocks, err := validModelContent(map[string]any{"content": []any{
		map[string]any{"type": "tool_use"},
		map[string]any{"type": "text", "text": 1},
		map[string]any{"type": "text", "text": "safe"},
	}})
	if err != nil || len(blocks) != 1 || blocks[0]["text"] != "safe" {
		t.Fatalf("validModelContent() = %#v, %v", blocks, err)
	}
}
