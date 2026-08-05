package main

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
)

func lastAssistantText(messages []map[string]any) string {
	for index := len(messages) - 1; index >= 0; index-- {
		message := messages[index]
		if message["role"] != "assistant" {
			continue
		}
		var text strings.Builder
		for _, rawBlock := range anySlice(message["content"]) {
			block, ok := rawBlock.(map[string]any)
			if !ok || block["type"] != "text" {
				continue
			}
			if value, ok := block["text"].(string); ok {
				text.WriteString(value)
			}
		}
		return text.String()
	}
	return ""
}

type nonInteractiveResult struct {
	OK          bool           `json:"ok"`
	Result      string         `json:"result"`
	TaskID      *string        `json:"task_id"`
	Metrics     map[string]any `json:"metrics"`
	MCPErrors   []string       `json:"mcp_errors"`
	Termination any            `json:"termination"`
	Error       any            `json:"error"`
	ExitCode    int            `json:"exit_code"`
}

// RunNonInteractive 执行一次不会读取 stdin 的 agent 生命周期。
func RunNonInteractive(ctx context.Context, prompt, cwd string) (result nonInteractiveResult, exitCode int) {
	metrics := &Metrics{}
	result = nonInteractiveResult{Result: "", Metrics: metrics.ToMap(), MCPErrors: []string{}}
	if ctx == nil {
		ctx = context.Background()
	}
	cancellation := NewCancellationToken(ctx)
	defer cancellation.Cancel()
	sandbox, err := SandboxPolicyFromEnv(cwd)
	if err != nil {
		return nonInteractiveFailure(result, exitInternalError, err)
	}
	provider, err := MakeDefaultProvider()
	if err != nil {
		return nonInteractiveFailure(result, exitInternalError, err)
	}
	budget, err := RuntimeBudgetFromEnv()
	if err != nil {
		return nonInteractiveFailure(result, exitInternalError, err)
	}
	runtime, err := budget.Controller()
	if err != nil {
		return nonInteractiveFailure(result, exitInternalError, err)
	}
	cfg := LoadAll(cwd)
	trace := TraceLoggerFromEnv(cwd, "")
	trace.Record("session_start", Metadata{"cwd": cwd, "sandbox": sandbox.Mode, "non_interactive": true})
	defer trace.Record("session_end", Metadata{"metrics": metrics.ToMap()})
	approval := NewApprovalPolicy(nil, false, envFlag("NANOCODE_APPROVAL_FAIL_CLOSED", true), trace.RecordApprovalEvent)
	var mcp *MCPManager
	if len(cfg.MCPServers) > 0 {
		mcp = NewMCPManager(cfg.MCPServers, &sandbox, func(request ApprovalRequest) (ApprovalDecision, error) { return approval.DecideRequest(request), nil })
		result.MCPErrors = mcp.StartAll(ctx)
		defer mcp.Shutdown(context.Background())
	}
	var hooks *HookRunner
	if len(cfg.Hooks) > 0 {
		hooks = NewHookRunner(cfg.Hooks, cwd, &sandbox, cancellation)
		hooks.SessionStart()
		defer hooks.SessionEnd()
	}
	store := NewSnapshotStore()
	subagent := NewSubagentRunner(SubagentRunnerOptions{
		CWD: cwd, Skills: cfg.Skills, Sandbox: &sandbox, ApprovalPolicy: approval,
		ProviderFactory: MakeDefaultProvider, Trace: trace,
	})
	registryOptions := RegistryOptions{
		Skills: cfg.Skills, Store: store, Sandbox: &sandbox, ApprovalPolicy: approval,
		Cancellation: cancellation, Subagent: subagent,
	}
	if mcp != nil {
		registryOptions.MCP = mcp
	}
	registry, err := MakeRegistry(registryOptions)
	if err != nil {
		return nonInteractiveFailure(result, exitInternalError, err)
	}
	messages := make([]map[string]any, 0, 1)
	PrepareAndAppendUserMessage(&messages, prompt, nil)
	taskID := trace.TaskStart(prompt)
	result.TaskID = &taskID
	metrics.RecordTaskStart()
	completed, runErr := RunAgentTurn(ctx, AgentTurnOptions{Registry: registry, Messages: &messages, SystemPrompt: BuildSystemPrompt(cwd, cfg.Skills), HookRunner: hooks, Store: store, Provider: provider, RenderMarkdown: func(text string) string { return text }, Writer: io.Discard, Metrics: metrics, Trace: trace, Runtime: runtime, Cancellation: cancellation, TaskID: taskID})
	if completed {
		metrics.RecordTaskCompleted()
	} else {
		metrics.RecordTaskAbandoned()
	}
	trace.TaskEnd(taskID, completed)
	result.OK, result.Result, result.Metrics = completed && runErr == nil, lastAssistantText(messages), metrics.ToMap()
	if termination := runtime.Termination(); termination != nil {
		result.Termination = termination.ToMap()
	}
	if runErr != nil {
		return nonInteractiveFailure(result, exitInternalError, runErr)
	}
	if result.OK {
		result.ExitCode = exitOK
		return result, exitOK
	}
	result.ExitCode = exitTaskFailed
	return result, exitTaskFailed
}

func nonInteractiveFailure(result nonInteractiveResult, code int, err error) (nonInteractiveResult, int) {
	result.OK = false
	result.Error = map[string]string{"type": stableErrorType(err), "message": err.Error()}
	result.ExitCode = code
	return result, code
}

func stableErrorType(err error) string {
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if err == nil {
		return ""
	}
	typeOf := reflect.TypeOf(err)
	for typeOf.Kind() == reflect.Pointer {
		typeOf = typeOf.Elem()
	}
	if typeOf.Name() != "" {
		return typeOf.Name()
	}
	return typeOf.String()
}

// runNonInteractiveIsolated 保护机器 JSON stdout，不让依赖或子进程的 fd 1 输出混入结果。
func runNonInteractiveIsolated(ctx context.Context, prompt, cwd string) (result nonInteractiveResult, code int) {
	restoreStdout, err := captureProcessStdout()
	if err != nil {
		result = nonInteractiveResult{Result: "", Metrics: (&Metrics{}).ToMap(), MCPErrors: []string{}}
		return nonInteractiveFailure(result, exitInternalError, err)
	}
	defer func() {
		if restoreErr := restoreStdout(); restoreErr != nil {
			result, code = nonInteractiveFailure(result, exitInternalError, restoreErr)
		}
	}()
	return RunNonInteractive(ctx, prompt, cwd)
}
