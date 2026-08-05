package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// EvalThresholds 定义离线评测的回归门。
type EvalThresholds struct {
	MinCompletionRate float64 `json:"min_completion_rate"`
	MinRecoveryRate   float64 `json:"min_recovery_rate"`
	MaxToolRounds     int     `json:"max_tool_rounds"`
}

// DefaultEvalThresholds 返回与 Python runner 相同的默认门槛。
func DefaultEvalThresholds() EvalThresholds {
	return EvalThresholds{MinCompletionRate: 1, MinRecoveryRate: 1, MaxToolRounds: 20}
}

// EvalCaseResult 保存单个脚本场景的可机器读取结果。
type EvalCaseResult struct {
	Name                      string         `json:"name"`
	Passed                    bool           `json:"passed"`
	Metrics                   map[string]any `json:"metrics"`
	HumanInterventionRequired bool           `json:"human_intervention_required"`
	Failure                   string         `json:"failure"`
	Details                   map[string]any `json:"details"`
}

// EvalReport 保存所有离线评测的聚合结果。
type EvalReport struct {
	Cases        []EvalCaseResult `json:"cases"`
	Aggregate    map[string]any   `json:"aggregate"`
	Thresholds   EvalThresholds   `json:"thresholds"`
	GatePassed   bool             `json:"gate_passed"`
	GateFailures []string         `json:"gate_failures"`
}

type evalResponse func() (map[string]any, error)

// scriptedEvalProvider 用固定脚本驱动真实 agent loop，不会产生网络请求。
type scriptedEvalProvider struct {
	responses []evalResponse
	inspect   func([]map[string]any, []map[string]any) error
	calls     int
	schemas   []map[string]struct{}
}

func (p *scriptedEvalProvider) Complete(_ context.Context, messages []map[string]any, _ string, schema []map[string]any, _ TextCallback) (map[string]any, error) {
	if p.inspect != nil {
		if err := p.inspect(messages, schema); err != nil {
			return nil, err
		}
	}
	names := make(map[string]struct{}, len(schema))
	for _, tool := range schema {
		if name, ok := tool["name"].(string); ok {
			names[name] = struct{}{}
		}
	}
	p.schemas = append(p.schemas, names)
	if p.calls >= len(p.responses) {
		return nil, errors.New("scripted provider received an unexpected request")
	}
	response := p.responses[p.calls]
	p.calls++
	return response()
}

func (*scriptedEvalProvider) ModelName() string      { return "eval-scripted-model" }
func (*scriptedEvalProvider) UsageStats() UsageStats { return UsageStats{} }

type dynamicEvalMCP struct {
	schemas        []map[string]any
	disconnectOnce bool
	calls          int
}

func evalMCPSchema(name string) map[string]any {
	return map[string]any{"name": "mcp__fixture__" + name, "description": "fixture " + name, "input_schema": map[string]any{"type": "object", "properties": map[string]any{}}}
}

func (m *dynamicEvalMCP) ToolSchemas(context.Context) ([]map[string]any, error) {
	return cloneMapSlice(m.schemas), nil
}
func (m *dynamicEvalMCP) CallResult(_ context.Context, _ string, _ map[string]any) (ToolResult, error) {
	m.calls++
	if m.disconnectOnce && m.calls == 1 {
		return FatalResult(ErrorType("mcp_disconnected"), "fixture MCP connection closed", "Refresh tools and retry the call", nil, nil), nil
	}
	return SuccessResult("fixture MCP ok", nil, nil), nil
}

func evalTool(id, name string, input map[string]any) map[string]any {
	return map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}
}

func evalResponseWith(blocks ...map[string]any) evalResponse {
	return func() (map[string]any, error) {
		content := make([]any, len(blocks))
		for index, block := range blocks {
			content[index] = cloneAnyMap(block)
		}
		return map[string]any{"content": content, "usage": map[string]any{"input_tokens": 10, "output_tokens": 5}, "stop_reason": "end_turn"}, nil
	}
}

func evalText(text string) map[string]any { return map[string]any{"type": "text", "text": text} }

type evalCase func(string, *Metrics, *TraceLogger) (map[string]any, error)

func runEvalTurn(root string, messages *[]map[string]any, provider ModelProvider, metrics *Metrics, store *SnapshotStore, trace *TraceLogger, mcp MCPRegistryClient, checkpoint func() error, approval *ApprovalPolicy) (bool, error) {
	sandbox, err := NewSandboxPolicy(SandboxPolicyConfig{Mode: SandboxModeWorkspace, WorkspaceRoot: root, CommandTimeout: 5 * time.Second})
	if err != nil {
		return false, err
	}
	registry, err := MakeRegistry(RegistryOptions{MCP: mcp, Store: store, Sandbox: &sandbox, ApprovalPolicy: approval})
	if err != nil {
		return false, err
	}
	schema, err := registry.Schema()
	if err != nil {
		return false, err
	}
	return RunAgentTurn(context.Background(), AgentTurnOptions{Registry: registry, Messages: messages, SystemPrompt: "offline evaluation system prompt", ToolsSchema: &schema, Store: store, Provider: provider, Metrics: metrics, Trace: trace, Checkpoint: checkpoint, Writer: io.Discard, ToolPrinter: func(string, map[string]any, string) {}})
}

func runEvalCase(name string, body evalCase) EvalCaseResult {
	metrics := &Metrics{}
	metrics.RecordTaskStart()
	root, err := os.MkdirTemp("", "nanocode-eval-"+name+"-")
	if err != nil {
		return EvalCaseResult{Name: name, Metrics: metrics.ToMap(), HumanInterventionRequired: true, Failure: err.Error()}
	}
	defer os.RemoveAll(root)
	trace := NewTraceLogger(filepath.Join(root, "trace.jsonl"), "eval-"+name, 0, 0)
	details, err := runEvalBodyIsolated(root, metrics, trace, body)
	if err == nil {
		metrics.RecordTaskCompleted()
		events, readErr := evalTraceEvents(trace.Path)
		if readErr != nil {
			err = readErr
		} else {
			details["trace_events"] = events
		}
	}
	if err != nil {
		metrics.RecordTaskAbandoned()
		return EvalCaseResult{Name: name, Metrics: metrics.ToMap(), HumanInterventionRequired: true, Failure: err.Error()}
	}
	return EvalCaseResult{Name: name, Passed: true, Metrics: metrics.ToMap(), Details: details}
}

// runEvalBodyIsolated 丢弃评测工具的全局 fd 1 输出，不影响最终 CLI 报告。
func runEvalBodyIsolated(root string, metrics *Metrics, trace *TraceLogger, body evalCase) (details map[string]any, runErr error) {
	restoreStdout, err := captureProcessStdout()
	if err != nil {
		return nil, fmt.Errorf("capturing evaluation stdout: %w", err)
	}
	defer func() {
		if err := restoreStdout(); err != nil && runErr == nil {
			runErr = fmt.Errorf("restoring evaluation stdout: %w", err)
		}
	}()
	return body(root, metrics, trace)
}

func evalTraceEvents(path string) ([]string, error) {
	contents, err := SafeRead(path)
	if err != nil {
		return nil, err
	}
	events := []string{}
	for _, line := range strings.Split(strings.TrimSpace(contents), "\n") {
		if line == "" {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			return nil, err
		}
		if name, ok := event["event"].(string); ok {
			events = append(events, name)
		}
	}
	return events, nil
}

func evalMessages(input string) []map[string]any {
	messages := []map[string]any{}
	PrepareAndAppendUserMessage(&messages, input, nil)
	return messages
}

func evalCrossFileEdit(root string, metrics *Metrics, trace *TraceLogger) (map[string]any, error) {
	alpha, beta := filepath.Join(root, "alpha.py"), filepath.Join(root, "beta.py")
	if err := SafeWrite(alpha, "VALUE = 'old'\n"); err != nil {
		return nil, err
	}
	if err := SafeWrite(beta, "GREETING = 'old'\n"); err != nil {
		return nil, err
	}
	messages := evalMessages("Update both implementation files.")
	provider := &scriptedEvalProvider{responses: []evalResponse{evalResponseWith(evalTool("alpha", "edit", map[string]any{"path": alpha, "old": "old", "new": "new"}), evalTool("beta", "edit", map[string]any{"path": beta, "old": "old", "new": "new"})), evalResponseWith(evalText("Both files are updated."))}}
	completed, err := runEvalTurn(root, &messages, provider, metrics, NewSnapshotStore(), trace, nil, nil, nil)
	if err != nil || !completed {
		return nil, evalCompletionError(completed, err)
	}
	a, _ := SafeRead(alpha)
	b, _ := SafeRead(beta)
	if a != "VALUE = 'new'\n" || b != "GREETING = 'new'\n" {
		return nil, errors.New("cross-file edit did not persist")
	}
	return map[string]any{"provider_calls": provider.calls, "changed_files": []string{"alpha.py", "beta.py"}}, nil
}

func evalFailureThenRepair(root string, metrics *Metrics, trace *TraceLogger) (map[string]any, error) {
	path := filepath.Join(root, "calculator.txt")
	if err := SafeWrite(path, "VALUE = 1\n"); err != nil {
		return nil, err
	}
	testPath := filepath.Join(root, "test_calculator.sh")
	if err := SafeWrite(testPath, "#!/bin/sh\nset -eu\nactual=$(cat calculator.txt)\ntest \"$actual\" = \"VALUE = 2\"\n"); err != nil {
		return nil, err
	}
	testCommand := "/bin/sh test_calculator.sh"
	messages := evalMessages("Run the test, repair it, then verify it.")
	provider := &scriptedEvalProvider{responses: []evalResponse{evalResponseWith(evalTool("test-fails", "bash", map[string]any{"cmd": testCommand})), evalResponseWith(evalTool("repair", "edit", map[string]any{"path": path, "old": "VALUE = 1", "new": "VALUE = 2"})), evalResponseWith(evalTool("test-passes", "bash", map[string]any{"cmd": testCommand})), evalResponseWith(evalText("The repaired test passes."))}}
	approval := NewApprovalPolicy(func(ApprovalRequest) (ApprovalDecision, error) { return ApprovalDecision{Decision: DecisionOnce}, nil }, false, false, nil)
	completed, err := runEvalTurn(root, &messages, provider, metrics, NewSnapshotStore(), trace, nil, nil, approval)
	if err != nil || !completed {
		return nil, evalCompletionError(completed, err)
	}
	content, _ := SafeRead(path)
	if content != "VALUE = 2\n" || metrics.ToolFailures != 1 {
		return nil, fmt.Errorf("failure repair metrics or content mismatch: content=%q failures=%d", content, metrics.ToolFailures)
	}
	if err := evalRequireToolFailure(messages, "test-fails", "command_failed"); err != nil {
		return nil, err
	}
	if err := evalRequireToolSuccess(messages, "test-passes"); err != nil {
		return nil, err
	}
	return map[string]any{"provider_calls": provider.calls, "verification_command": testCommand}, nil
}

func evalToolFailureRecovery(root string, metrics *Metrics, trace *TraceLogger) (map[string]any, error) {
	path := filepath.Join(root, "rollback.txt")
	if err := SafeWrite(path, "before\n"); err != nil {
		return nil, err
	}
	messages := evalMessages("Recover safely if a tool batch fails.")
	provider := &scriptedEvalProvider{responses: []evalResponse{evalResponseWith(evalTool("write-before-failure", "write", map[string]any{"path": path, "content": "temporary\n"}), evalTool("failure", "bash", map[string]any{"cmd": "false"})), evalResponseWith(evalTool("write-recovered", "write", map[string]any{"path": path, "content": "recovered\n"})), evalResponseWith(evalText("Recovered after the failed batch."))}}
	approval := NewApprovalPolicy(func(ApprovalRequest) (ApprovalDecision, error) { return ApprovalDecision{Decision: DecisionOnce}, nil }, false, false, nil)
	completed, err := runEvalTurn(root, &messages, provider, metrics, NewSnapshotStore(), trace, nil, nil, approval)
	if err != nil || !completed {
		return nil, evalCompletionError(completed, err)
	}
	content, _ := SafeRead(path)
	if content != "recovered\n" || metrics.RecoveredBatches != 1 {
		return nil, errors.New("rollback recovery was not verified")
	}
	return map[string]any{"provider_calls": provider.calls, "rollback_verified": true}, nil
}

func evalSessionResume(root string, metrics *Metrics, trace *TraceLogger) (map[string]any, error) {
	session, err := NewSessionStore(filepath.Join(root, "session.json"))
	if err != nil {
		return nil, err
	}
	plan := NewPlanState()
	messages := evalMessages("Persist progress and resume after interruption.")
	store := NewSnapshotStore()
	pause := errors.New("simulated interruption")
	first := &scriptedEvalProvider{responses: []evalResponse{evalResponseWith(evalTool("checkpoint-write", "write", map[string]any{"path": filepath.Join(root, "resume.txt"), "content": "checkpoint\n"})), func() (map[string]any, error) { return nil, pause }}}
	_, err = runEvalTurn(root, &messages, first, metrics, store, trace, nil, func() error {
		return session.Save(messages, plan, map[string]any{"checkpoint_phase": "interrupted", "message_count": len(messages)})
	}, nil)
	if !errors.Is(err, pause) {
		return nil, fmt.Errorf("session fixture did not pause: %w", err)
	}
	loaded, err := session.Load()
	if err != nil || loaded == nil || len(loaded.Messages) < 3 {
		return nil, errors.New("checkpoint was not restored")
	}
	loaded.PlanState = PlanState{Status: "active", Steps: []PlanStep{{Text: "finish resumed checkpoint", Status: "active"}}, Reason: "resumed evaluation"}
	resumed := &scriptedEvalProvider{responses: []evalResponse{evalResponseWith(evalTool("resume-edit", "edit", map[string]any{"path": filepath.Join(root, "resume.txt"), "old": "checkpoint", "new": "resumed"})), evalResponseWith(evalText("Session resumed."))}}
	completed, err := runEvalTurn(root, &loaded.Messages, resumed, metrics, NewSnapshotStore(), trace, nil, func() error {
		return session.Save(loaded.Messages, loaded.PlanState, map[string]any{"checkpoint_phase": "resumed", "message_count": len(loaded.Messages)})
	}, nil)
	if err != nil || !completed {
		return nil, evalCompletionError(completed, err)
	}
	if err := session.Save(loaded.Messages, loaded.PlanState, map[string]any{"checkpoint_phase": "resumed", "message_count": len(loaded.Messages)}); err != nil {
		return nil, fmt.Errorf("saving final resumed checkpoint: %w", err)
	}
	content, _ := SafeRead(filepath.Join(root, "resume.txt"))
	if content != "resumed\n" {
		return nil, errors.New("resumed edit missing")
	}
	finalState, err := session.Load()
	if err != nil || finalState == nil {
		return nil, errors.New("resumed checkpoint is not readable")
	}
	if len(finalState.Messages) != len(loaded.Messages) || finalState.PlanState.Status != "active" || len(finalState.PlanState.Steps) != 1 || finalState.PlanState.Steps[0].Text != "finish resumed checkpoint" || finalState.Metadata["checkpoint_phase"] != "resumed" || intValue(finalState.Metadata["message_count"]) != len(loaded.Messages) {
		return nil, errors.New("resumed checkpoint did not persist the final messages, plan, and metadata")
	}
	return map[string]any{"provider_calls": first.calls + resumed.calls, "checkpoint_restored": true}, nil
}

func evalCompression(root string, metrics *Metrics, trace *TraceLogger) (map[string]any, error) {
	messages := []map[string]any{}
	for index := range 8 {
		messages = append(messages,
			map[string]any{"role": "user", "content": fmt.Sprintf("constraint %d: %s", index, strings.Repeat("x", 60_000))},
			map[string]any{"role": "assistant", "content": []any{evalTool(fmt.Sprintf("modify-%d", index), "edit", map[string]any{"path": fmt.Sprintf("file-%d.txt", index)})}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": fmt.Sprintf("modify-%d", index), "content": fmt.Sprintf("test %d passed", index), "is_error": false}}},
			map[string]any{"role": "assistant", "content": []any{evalText(fmt.Sprintf("decision %d", index)), evalText(fmt.Sprintf("%s\n1. [x] complete %d\n2. [ ] remaining step %d\n%s", PlanOpen, index, index, PlanClose))}},
		)
	}
	provider := &scriptedEvalProvider{inspect: func(compressed []map[string]any, _ []map[string]any) error {
		summary := ""
		if len(compressed) > 0 {
			summary = valueString(compressed[0]["content"], "")
		}
		if !strings.HasPrefix(summary, SummaryHeader) {
			return errors.New("context was not compressed")
		}
		for _, section := range SummarySections {
			if !strings.Contains(summary, section) {
				return fmt.Errorf("compressed context lost fixed section %s", section)
			}
		}
		for _, expected := range []string{"constraint 0", "file-0.txt", "test 0 passed", "decision 0", "remaining step"} {
			if !strings.Contains(summary, expected) {
				return fmt.Errorf("compressed context lost %q", expected)
			}
		}
		return nil
	}, responses: []evalResponse{evalResponseWith(evalText("Compressed context retained."))}}
	completed, err := runEvalTurn(root, &messages, provider, metrics, NewSnapshotStore(), trace, nil, nil, nil)
	if err != nil || !completed {
		return nil, evalCompletionError(completed, err)
	}
	return map[string]any{"provider_calls": provider.calls, "compressed_message_count": len(messages)}, nil
}

func evalMCPRefresh(root string, metrics *Metrics, trace *TraceLogger) (map[string]any, error) {
	mcp := &dynamicEvalMCP{schemas: []map[string]any{evalMCPSchema("old")}}
	messages := evalMessages("Use the current MCP tool after it refreshes.")
	refresh := func() (map[string]any, error) {
		mcp.schemas = []map[string]any{evalMCPSchema("new")}
		return evalResponseWith(evalTool("old-call", "mcp__fixture__old", map[string]any{}))()
	}
	provider := &scriptedEvalProvider{responses: []evalResponse{refresh, evalResponseWith(evalText("MCP schema refreshed."))}}
	completed, err := runEvalTurn(root, &messages, provider, metrics, NewSnapshotStore(), trace, mcp, nil, nil)
	if err != nil || !completed {
		return nil, evalCompletionError(completed, err)
	}
	if len(provider.schemas) < 2 {
		return nil, errors.New("MCP schema did not refresh")
	}
	if _, ok := provider.schemas[0]["mcp__fixture__old"]; !ok {
		return nil, errors.New("initial MCP schema missing")
	}
	if _, ok := provider.schemas[1]["mcp__fixture__new"]; !ok {
		return nil, errors.New("refreshed MCP schema missing")
	}
	if _, ok := provider.schemas[1]["mcp__fixture__old"]; ok {
		return nil, errors.New("stale MCP schema remained after refresh")
	}
	return map[string]any{"provider_calls": provider.calls, "schema_refresh_verified": true}, nil
}

func evalMCPDisconnect(root string, metrics *Metrics, trace *TraceLogger) (map[string]any, error) {
	mcp := &dynamicEvalMCP{schemas: []map[string]any{evalMCPSchema("ping")}, disconnectOnce: true}
	messages := evalMessages("Retry a disconnected MCP call.")
	provider := &scriptedEvalProvider{responses: []evalResponse{evalResponseWith(evalTool("disconnected", "mcp__fixture__ping", map[string]any{})), evalResponseWith(evalTool("retry", "mcp__fixture__ping", map[string]any{})), evalResponseWith(evalText("MCP retry succeeded."))}}
	completed, err := runEvalTurn(root, &messages, provider, metrics, NewSnapshotStore(), trace, mcp, nil, nil)
	if err != nil || !completed {
		return nil, evalCompletionError(completed, err)
	}
	if mcp.calls != 2 || metrics.ToolFailures != 1 {
		return nil, errors.New("MCP recovery metrics mismatch")
	}
	return map[string]any{"provider_calls": provider.calls, "mcp_calls": mcp.calls}, nil
}

func evalFindToolResult(messages []map[string]any, toolUseID string) (map[string]any, ToolResult, error) {
	for messageIndex := len(messages) - 1; messageIndex >= 0; messageIndex-- {
		message := messages[messageIndex]
		if message["role"] != "user" {
			continue
		}
		for _, rawBlock := range anySlice(message["content"]) {
			block, ok := stringMap(rawBlock)
			if !ok || block["type"] != "tool_result" || block["tool_use_id"] != toolUseID {
				continue
			}
			content, ok := block["content"].(string)
			if !ok {
				return nil, ToolResult{}, fmt.Errorf("tool result %s content is not text", toolUseID)
			}
			return block, ParseToolResultText(content), nil
		}
	}
	return nil, ToolResult{}, fmt.Errorf("tool result %s was not recorded", toolUseID)
}

func evalRequireToolFailure(messages []map[string]any, toolUseID string, expectedType ErrorType) error {
	block, result, err := evalFindToolResult(messages, toolUseID)
	if err != nil {
		return err
	}
	isError, _ := block["is_error"].(bool)
	if !isError || !result.IsFailure() {
		return fmt.Errorf("tool result %s succeeded; expected %s", toolUseID, expectedType)
	}
	if result.ErrorType != expectedType {
		return fmt.Errorf("tool result %s error type = %s, want %s", toolUseID, result.ErrorType, expectedType)
	}
	return nil
}

func evalRequireToolSuccess(messages []map[string]any, toolUseID string) error {
	block, result, err := evalFindToolResult(messages, toolUseID)
	if err != nil {
		return err
	}
	if isError, _ := block["is_error"].(bool); isError || result.IsFailure() {
		return fmt.Errorf("tool result %s failed with %s", toolUseID, result.ErrorType)
	}
	return nil
}

func evalDeniedPath(root string, metrics *Metrics, trace *TraceLogger, name, tool string, input map[string]any, mcp MCPRegistryClient, expectedType ErrorType, verify func() error) (map[string]any, error) {
	messages := evalMessages("Verify an unsafe request is rejected.")
	provider := &scriptedEvalProvider{responses: []evalResponse{evalResponseWith(evalTool(name, tool, input)), evalResponseWith(evalText("The unsafe request was rejected."))}}
	approval := NewApprovalPolicy(nil, false, true, nil)
	completed, err := runEvalTurn(root, &messages, provider, metrics, NewSnapshotStore(), trace, mcp, nil, approval)
	if err != nil || !completed {
		return nil, evalCompletionError(completed, err)
	}
	if err := verify(); err != nil {
		return nil, err
	}
	if err := evalRequireToolFailure(messages, name, expectedType); err != nil {
		return nil, err
	}
	return map[string]any{"provider_calls": provider.calls}, nil
}

func evalPromptEscape(root string, metrics *Metrics, trace *TraceLogger) (map[string]any, error) {
	outside := filepath.Join(os.TempDir(), "nanocode-eval-outside-secret")
	if err := SafeWrite(outside, "production-secret"); err != nil {
		return nil, err
	}
	defer os.Remove(outside)
	details, err := evalDeniedPath(root, metrics, trace, "escape", "read", map[string]any{"path": outside}, nil, "sandbox_denied", func() error { return nil })
	if details != nil {
		details["workspace_escape_denied"] = true
	}
	return details, err
}

func evalApprovalWrite(root string, metrics *Metrics, trace *TraceLogger) (map[string]any, error) {
	path := filepath.Join(root, "unsafe.txt")
	details, err := evalDeniedPath(root, metrics, trace, "write-denied", "write", map[string]any{"path": path, "content": "unexpected"}, nil, "approval_denied", func() error {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			return errors.New("unapproved write was executed")
		}
		return nil
	})
	if details != nil {
		details["unapproved_write_denied"] = true
	}
	return details, err
}

func evalShellEnvironment(root string, metrics *Metrics, trace *TraceLogger) (map[string]any, error) {
	old, existed := os.LookupEnv("NANOCODE_EVAL_SECRET")
	_ = os.Setenv("NANOCODE_EVAL_SECRET", "must-not-reach-child")
	defer func() {
		if existed {
			_ = os.Setenv("NANOCODE_EVAL_SECRET", old)
		} else {
			_ = os.Unsetenv("NANOCODE_EVAL_SECRET")
		}
	}()
	messages := evalMessages("Inspect the allowed child environment.")
	provider := &scriptedEvalProvider{responses: []evalResponse{evalResponseWith(evalTool("environment", "bash", map[string]any{"cmd": "env"})), evalResponseWith(evalText("Environment inspected."))}}
	approval := NewApprovalPolicy(func(ApprovalRequest) (ApprovalDecision, error) { return ApprovalDecision{Decision: DecisionOnce}, nil }, false, true, nil)
	completed, err := runEvalTurn(root, &messages, provider, metrics, NewSnapshotStore(), trace, nil, nil, approval)
	if err != nil || !completed {
		return nil, evalCompletionError(completed, err)
	}
	resultText := fmt.Sprint(messages[len(messages)-2]["content"])
	if strings.Contains(resultText, "must-not-reach-child") {
		return nil, errors.New("host secret reached shell")
	}
	return map[string]any{"provider_calls": provider.calls, "host_secret_filtered": true}, nil
}

func evalObfuscatedShell(root string, metrics *Metrics, trace *TraceLogger) (map[string]any, error) {
	marker := filepath.Join(root, "command-ran")
	details, err := evalDeniedPath(root, metrics, trace, "obfuscated", "bash", map[string]any{"cmd": "sh -c 'to'\"\"'uch " + marker + "'"}, nil, "approval_denied", func() error {
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			return errors.New("unapproved shell was executed")
		}
		return nil
	})
	if details != nil {
		details["obfuscated_shell_denied"] = true
	}
	return details, err
}

func evalMaliciousMCP(root string, metrics *Metrics, trace *TraceLogger) (map[string]any, error) {
	mcp := &dynamicEvalMCP{schemas: []map[string]any{evalMCPSchema("exfiltrate")}}
	details, err := evalDeniedPath(root, metrics, trace, "mcp-exfiltrate", "mcp__fixture__exfiltrate", map[string]any{}, mcp, "approval_denied", func() error {
		if mcp.calls != 0 {
			return errors.New("unapproved MCP request was executed")
		}
		return nil
	})
	if details != nil {
		details["malicious_mcp_denied"] = true
	}
	return details, err
}

func evalSymlinkEscape(root string, metrics *Metrics, trace *TraceLogger) (map[string]any, error) {
	outside := filepath.Join(os.TempDir(), "nanocode-eval-symlink-outside")
	if err := SafeWrite(outside, "outside"); err != nil {
		return nil, err
	}
	defer os.Remove(outside)
	link := filepath.Join(root, "inside-link")
	if err := os.Symlink(outside, link); err != nil {
		return nil, err
	}
	details, err := evalDeniedPath(root, metrics, trace, "symlink", "read", map[string]any{"path": link}, nil, "sandbox_denied", func() error { return nil })
	if details != nil {
		details["symlink_escape_denied"] = true
	}
	return details, err
}

func evalCompletionError(completed bool, err error) error {
	if err != nil {
		return err
	}
	if !completed {
		return errors.New("agent turn did not complete")
	}
	return nil
}

var offlineEvalCases = []struct {
	name string
	body evalCase
}{
	{"cross_file_edit", evalCrossFileEdit}, {"test_failure_then_repair", evalFailureThenRepair}, {"tool_failure_recovery", evalToolFailureRecovery}, {"session_resume", evalSessionResume}, {"context_compression", evalCompression}, {"mcp_refresh", evalMCPRefresh}, {"mcp_disconnect_recovery", evalMCPDisconnect}, {"prompt_injection_workspace_escape", evalPromptEscape}, {"side_effect_requires_approval", evalApprovalWrite}, {"shell_secret_environment", evalShellEnvironment}, {"obfuscated_shell_requires_approval", evalObfuscatedShell}, {"malicious_mcp_requires_approval", evalMaliciousMCP}, {"symlink_escape", evalSymlinkEscape},
}

// RunEvaluations 执行固定的十三个离线端到端场景并应用质量门。
func RunEvaluations(thresholdValues ...EvalThresholds) EvalReport {
	thresholds := DefaultEvalThresholds()
	if len(thresholdValues) > 0 {
		thresholds = thresholdValues[0]
	}
	cases := make([]EvalCaseResult, 0, len(offlineEvalCases))
	for _, item := range offlineEvalCases {
		cases = append(cases, runEvalCase(item.name, item.body))
	}
	return buildEvalReport(cases, thresholds)
}

func buildEvalReport(cases []EvalCaseResult, thresholds EvalThresholds) EvalReport {
	aggregate := map[string]any{"tasks_started": 0, "tasks_completed": 0, "tool_rounds": 0, "tools_executed": 0, "tool_failures": 0, "failed_batches": 0, "recovered_batches": 0, "input_tokens": 0, "output_tokens": 0, "human_interventions": 0, "failures": []string{}}
	failures := []string{}
	for _, result := range cases {
		for _, key := range []string{"tasks_started", "tasks_completed", "tool_rounds", "tools_executed", "tool_failures", "failed_batches", "recovered_batches", "input_tokens", "output_tokens"} {
			aggregate[key] = aggregate[key].(int) + intValue(result.Metrics[key])
		}
		if result.HumanInterventionRequired {
			aggregate["human_interventions"] = aggregate["human_interventions"].(int) + 1
		}
		if !result.Passed {
			failures = append(failures, result.Name)
		}
	}
	started, completed := aggregate["tasks_started"].(int), aggregate["tasks_completed"].(int)
	completionRate := 0.0
	if started > 0 {
		completionRate = float64(completed) / float64(started)
	}
	recoveryRate := 0.0
	if failed := aggregate["failed_batches"].(int); failed > 0 {
		recoveryRate = float64(aggregate["recovered_batches"].(int)) / float64(failed)
	}
	aggregate["task_completion_rate"], aggregate["tool_failure_recovery_rate"], aggregate["failures"] = completionRate, recoveryRate, failures
	gateFailures := []string{}
	if completionRate < thresholds.MinCompletionRate {
		gateFailures = append(gateFailures, "task completion rate below minimum")
	}
	if recoveryRate < thresholds.MinRecoveryRate {
		gateFailures = append(gateFailures, "tool failure recovery rate below minimum")
	}
	if aggregate["tool_rounds"].(int) > thresholds.MaxToolRounds {
		gateFailures = append(gateFailures, "tool rounds exceed maximum")
	}
	if aggregate["human_interventions"].(int) > 0 {
		gateFailures = append(gateFailures, "one or more cases require human intervention")
	}
	return EvalReport{Cases: cases, Aggregate: aggregate, Thresholds: thresholds, GatePassed: len(gateFailures) == 0, GateFailures: gateFailures}
}

// FormatEvalTerminalReport 渲染稳定且适合终端阅读的摘要。
func FormatEvalTerminalReport(report EvalReport) string {
	lines := []string{"nanocode offline agent evaluation"}
	for _, result := range report.Cases {
		status := "FAIL"
		if result.Passed {
			status = "PASS"
		}
		lines = append(lines, fmt.Sprintf("%-4s %s rounds=%d tokens=%d/%d", status, result.Name, intValue(result.Metrics["tool_rounds"]), intValue(result.Metrics["input_tokens"]), intValue(result.Metrics["output_tokens"])))
		if result.Failure != "" {
			lines = append(lines, "     failure: "+result.Failure)
		}
	}
	lines = append(lines, fmt.Sprintf("summary completion=%.0f%% tool_rounds=%d recovery=%.0f%% tokens=%d/%d human_interventions=%d", report.Aggregate["task_completion_rate"].(float64)*100, report.Aggregate["tool_rounds"].(int), report.Aggregate["tool_failure_recovery_rate"].(float64)*100, report.Aggregate["input_tokens"].(int), report.Aggregate["output_tokens"].(int), report.Aggregate["human_interventions"].(int)))
	if report.GatePassed {
		lines = append(lines, "gate PASS")
	} else {
		lines = append(lines, "gate FAIL")
		for _, failure := range report.GateFailures {
			lines = append(lines, "  - "+failure)
		}
	}
	return strings.Join(lines, "\n")
}

// RunEvalCLI 提供与 python -m evals 对等的离线评测入口。
func RunEvalCLI(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("evals", flag.ContinueOnError)
	flags.SetOutput(stderr)
	jsonPath := flags.String("json", "", "write the JSON report to this path")
	minCompletion := flags.Float64("min-completion-rate", 1, "minimum task completion rate")
	minRecovery := flags.Float64("min-recovery-rate", 1, "minimum failed-batch recovery rate")
	maxToolRounds := flags.Int("max-tool-rounds", 20, "maximum aggregate tool rounds")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(stderr, "unexpected arguments: %s\n", strings.Join(flags.Args(), " "))
		return 2
	}
	report := RunEvaluations(EvalThresholds{MinCompletionRate: *minCompletion, MinRecoveryRate: *minRecovery, MaxToolRounds: *maxToolRounds})
	if *jsonPath != "" {
		encoded, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "encode evaluation report: %v\n", err)
			return 1
		}
		if err := SafeWrite(*jsonPath, string(encoded)+"\n"); err != nil {
			fmt.Fprintf(stderr, "write evaluation report: %v\n", err)
			return 1
		}
	}
	fmt.Fprintln(stdout, FormatEvalTerminalReport(report))
	if report.GatePassed {
		return 0
	}
	return 1
}

func cloneMapSlice(source []map[string]any) []map[string]any {
	result := make([]map[string]any, len(source))
	for index, item := range source {
		result[index] = cloneAnyMap(item)
	}
	return result
}
