package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

const BackendSubagent = "subagent"

// SubagentExecutor 是 spawn_agent 后端委派子 agent 的最小执行接口。
type SubagentExecutor interface {
	Run(context.Context, string) (ToolResult, error)
}

// SubagentProviderFactory 为每次子 agent 运行创建独立 provider。
type SubagentProviderFactory func() (ModelProvider, error)

// SpawnAgentTool 返回只读子 agent 工具定义。
func SpawnAgentTool() Tool {
	return Tool{
		Name:        "spawn_agent",
		Description: "Run an independent read-only sub-agent to investigate the workspace and report evidence",
		Params: []Param{{
			Name:        "prompt",
			Type:        "string",
			Description: "Investigation prompt for the read-only sub-agent",
		}},
		Category:     ToolCategoryRead,
		BackendKey:   BackendSubagent,
		ParallelSafe: true,
		SideEffects: SideEffectMetadata{
			External:    true,
			Network:     true,
			Description: "Starts an independent model-backed read-only investigation",
		},
	}
}

// SubagentToolBackend 将 spawn_agent 调用委派给子 agent 执行器。
type SubagentToolBackend struct {
	Executor SubagentExecutor
}

// NewSubagentToolBackend 创建子 agent 工具后端。
func NewSubagentToolBackend(executor SubagentExecutor) *SubagentToolBackend {
	return &SubagentToolBackend{Executor: executor}
}

// Supports 报告该后端是否处理 subagent 工具。
func (b SubagentToolBackend) Supports(tool Tool) bool { return tool.BackendKey == BackendSubagent }

// Execute 提取 prompt，并原样传递 registry 提供的 context。
func (b SubagentToolBackend) Execute(ctx context.Context, _ Tool, args map[string]any) (ToolResult, error) {
	if b.Executor == nil {
		return ToolResult{}, NewFatalError("subagent executor is unavailable", ErrorType("subagent_unavailable"), "Configure a subagent executor")
	}
	prompt, ok := args["prompt"].(string)
	if !ok {
		return ToolResult{}, NewFatalError("subagent prompt must be a string", ErrorType("parameter_error"), "Provide a string prompt")
	}
	return b.Executor.Run(ctx, prompt)
}

// SubagentRunnerOptions 描述一次只读子 agent 运行所需的独立依赖。
type SubagentRunnerOptions struct {
	CWD             string
	Skills          []NormalizedSkill
	Sandbox         *SandboxPolicy
	ApprovalPolicy  *ApprovalPolicy
	ProviderFactory SubagentProviderFactory
	Budget          RuntimeBudget
	Trace           *TraceLogger
}

// SubagentRunner 执行隔离的只读调查子 agent。
type SubagentRunner struct {
	Options SubagentRunnerOptions
}

const (
	defaultSubagentMaxToolRounds    = 8
	defaultSubagentMaxTokens        = 100_000
	defaultSubagentMaxDuration      = 5 * time.Minute
	defaultSubagentMaxNoProgress    = 2
	defaultSubagentMaxRepeatedCalls = 2
)

// DefaultSubagentBudget 返回小于主 agent 默认预算的子 agent 默认预算。
func DefaultSubagentBudget() RuntimeBudget {
	toolRounds, tokens := defaultSubagentMaxToolRounds, defaultSubagentMaxTokens
	duration := defaultSubagentMaxDuration
	noProgress, repeated := defaultSubagentMaxNoProgress, defaultSubagentMaxRepeatedCalls
	return RuntimeBudget{
		MaxToolRounds:        &toolRounds,
		MaxTokens:            &tokens,
		MaxDuration:          &duration,
		MaxNoProgressRounds:  &noProgress,
		MaxRepeatedToolCalls: &repeated,
	}
}

// NewSubagentRunner 创建只读子 agent runner。
func NewSubagentRunner(options SubagentRunnerOptions) *SubagentRunner {
	options.Skills = append([]NormalizedSkill(nil), options.Skills...)
	return &SubagentRunner{Options: options}
}

// Run 为一次调查创建完全独立的子 agent 状态，并静默执行其内层循环。
func (r *SubagentRunner) Run(ctx context.Context, prompt string) (ToolResult, error) {
	if r == nil {
		return FatalResult(ErrorType("subagent_unavailable"), "subagent runner is unavailable", "Configure a subagent runner", nil, nil), nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	options := r.Options
	metrics := &Metrics{}
	metrics.RecordTaskStart()
	store := NewSnapshotStore()
	cancellation := NewCancellationToken(ctx)
	var runtime *RuntimeController
	completed := false
	finalized := false
	taskID := ""
	if options.Trace != nil {
		taskID = options.Trace.TaskStart(prompt)
	}
	defer func() {
		if !finalized {
			metrics.RecordTaskAbandoned()
			finalized = true
		}
		if options.Trace != nil && taskID != "" {
			options.Trace.TaskEnd(taskID, completed)
		}
		cancellation.Cancel()
	}()

	finish := func(ok bool) {
		if finalized {
			return
		}
		if ok {
			metrics.RecordTaskCompleted()
		} else {
			metrics.RecordTaskAbandoned()
		}
		completed = ok
		finalized = true
	}
	metadata := func() Metadata {
		var termination *Termination
		if runtime != nil {
			termination = runtime.Termination()
		}
		return subagentMetadata(metrics, termination)
	}
	fail := func(errorType ErrorType, message, suggestion string, retryable bool) (ToolResult, error) {
		finish(false)
		result := ToolResult{
			OK:         false,
			Content:    message,
			ErrorType:  errorType,
			Retryable:  retryable,
			Suggestion: suggestion,
			Metadata:   metadata(),
		}
		if options.Trace != nil && taskID != "" {
			options.Trace.Record("subagent_failure", Metadata{
				"task_id":       taskID,
				"error_type":    string(errorType),
				"error_summary": PayloadSummary(message),
			})
		}
		return result, nil
	}

	if strings.TrimSpace(prompt) == "" {
		return fail(ErrorType("subagent_empty_prompt"), "subagent prompt must not be empty", "Provide an investigation prompt", false)
	}

	budget := options.Budget
	if isZeroRuntimeBudget(budget) {
		budget = DefaultSubagentBudget()
	} else {
		budget = cloneRuntimeBudget(budget)
	}
	var err error
	runtime, err = NewRuntimeController(budget)
	if err != nil {
		return fail(ErrorType("subagent_budget_invalid"), "invalid subagent budget: "+err.Error(), "Use positive runtime limits", false)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fail(ErrorType("cancelled"), "subagent context cancelled: "+ctxErr.Error(), "Retry after the parent task is active", false)
	}

	factory := options.ProviderFactory
	if factory == nil {
		factory = MakeDefaultProvider
	}
	provider, err := factory()
	if err != nil {
		return fail(ErrorType("subagent_provider_error"), "creating subagent provider: "+err.Error(), "Check provider configuration and retry", isRetryableError(err))
	}
	if provider == nil {
		return fail(ErrorType("subagent_provider_error"), "subagent provider factory returned nil", "Configure a usable provider", false)
	}
	trackedProvider := &subagentProviderProxy{provider: provider}

	allowedTools := make([]Tool, 0, 3)
	for _, tool := range MakeBuiltinTools(store, options.Sandbox, cancellation) {
		switch tool.Name {
		case "read", "glob", "grep":
			allowedTools = append(allowedTools, tool)
		}
	}
	registry := NewToolRegistry(options.ApprovalPolicy)
	registry.RegisterBuiltins(allowedTools)
	registry.RegisterSkills(options.Skills)

	messages := []map[string]any{{"role": "user", "content": prompt}}
	toolsSchema := []map[string]any(nil)
	_, runErr := RunAgentTurn(ctx, AgentTurnOptions{
		Registry:     registry,
		Messages:     &messages,
		SystemPrompt: subagentSystemPrompt(options.CWD, options.Skills),
		ToolsSchema:  &toolsSchema,
		Store:        store,
		Provider:     trackedProvider,
		Writer:       io.Discard,
		ToolPrinter:  func(string, map[string]any, string) {},
		RenderMarkdown: func(text string) string {
			return text
		},
		Metrics:      metrics,
		Trace:        options.Trace,
		Runtime:      runtime,
		Cancellation: cancellation,
		TaskID:       taskID,
	})

	termination := runtime.Termination()
	if ctxErr := ctx.Err(); ctxErr != nil || errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) || termination != nil && termination.Reason == TerminationCancelled {
		message := "subagent context cancelled"
		if ctxErr != nil {
			message += ": " + ctxErr.Error()
		} else if runErr != nil {
			message += ": " + runErr.Error()
		}
		return fail(ErrorType("cancelled"), message, "Retry after the parent task is active", false)
	}
	if termination != nil {
		return fail(ErrorType(termination.Reason), termination.Message, "Narrow the investigation or increase the child budget", false)
	}
	if runErr != nil {
		cause := trackedProvider.LastError()
		errorType := ErrorType("subagent_runtime_error")
		if cause != nil {
			errorType = ErrorType("subagent_provider_error")
			runErr = cause
		}
		return fail(errorType, "subagent run failed: "+runErr.Error(), "Inspect the failure and retry", isRetryableError(runErr))
	}
	if cause := trackedProvider.LastError(); cause != nil {
		return fail(ErrorType("subagent_provider_error"), "subagent provider failed: "+cause.Error(), "Check provider configuration and retry", isRetryableError(cause))
	}
	if strings.TrimSpace(lastAssistantText(messages)) == "" {
		return fail(ErrorType("subagent_empty_result"), "subagent returned no final text", "Ask for a concise evidence-based summary", false)
	}

	finish(true)
	return SuccessResult(lastAssistantText(messages), metadata(), nil), nil
}

func subagentMetadata(metrics *Metrics, termination *Termination) Metadata {
	metadata := Metadata{"metrics": metrics.ToMap(), "termination": nil}
	if termination != nil {
		metadata["termination"] = termination.ToMap()
	}
	return metadata
}

func subagentSystemPrompt(cwd string, skills []NormalizedSkill) string {
	if strings.TrimSpace(cwd) == "" {
		cwd, _ = os.Getwd()
		if cwd == "" {
			cwd = "."
		}
	}
	parts := []string{
		"You are a read-only investigation sub-agent for nanocode.",
		"Working directory: " + cwd,
		"Investigate the user's prompt and return concise, evidence-based findings for the parent agent.",
		"You may inspect files and use only read, glob, grep, and the available skills tools.",
	}
	if instructions := LoadInstructions(cwd); instructions != "" {
		parts = append(parts, "## Project instructions\n"+instructions)
	}
	if catalog := FormatSkillsCatalog(skills); catalog != "" {
		parts = append(parts, "## Skills\n"+catalog)
	}
	parts = append(parts,
		"Read-only restriction: never write, edit, patch, delete, rename, undo, or otherwise modify files; never run bash or other shell commands; never call MCP, network tools, or spawn another agent.",
		"Do not claim that a change was made. Report what you observed, including relevant paths and concise excerpts when useful.",
	)
	return strings.Join(parts, "\n\n")
}

func isZeroRuntimeBudget(budget RuntimeBudget) bool {
	return budget.MaxToolRounds == nil && budget.MaxTokens == nil && budget.MaxCostUSD == nil &&
		budget.MaxDuration == nil && budget.MaxNoProgressRounds == nil && budget.MaxRepeatedToolCalls == nil
}

func cloneRuntimeBudget(budget RuntimeBudget) RuntimeBudget {
	cloneInt := func(value *int) *int {
		if value == nil {
			return nil
		}
		copy := *value
		return &copy
	}
	cloneFloat := func(value *float64) *float64 {
		if value == nil {
			return nil
		}
		copy := *value
		return &copy
	}
	cloneDuration := func(value *time.Duration) *time.Duration {
		if value == nil {
			return nil
		}
		copy := *value
		return &copy
	}
	return RuntimeBudget{
		MaxToolRounds:        cloneInt(budget.MaxToolRounds),
		MaxTokens:            cloneInt(budget.MaxTokens),
		MaxCostUSD:           cloneFloat(budget.MaxCostUSD),
		MaxDuration:          cloneDuration(budget.MaxDuration),
		MaxNoProgressRounds:  cloneInt(budget.MaxNoProgressRounds),
		MaxRepeatedToolCalls: cloneInt(budget.MaxRepeatedToolCalls),
	}
}

type subagentProviderProxy struct {
	provider ModelProvider

	mu      sync.Mutex
	lastErr error
}

func (p *subagentProviderProxy) Complete(ctx context.Context, messages []map[string]any, systemPrompt string, toolsSchema []map[string]any, onText TextCallback) (map[string]any, error) {
	response, err := p.provider.Complete(ctx, messages, systemPrompt, toolsSchema, onText)
	p.mu.Lock()
	p.lastErr = err
	p.mu.Unlock()
	return response, err
}

func (p *subagentProviderProxy) ModelName() string { return p.provider.ModelName() }

func (p *subagentProviderProxy) UsageStats() UsageStats { return p.provider.UsageStats() }

func (p *subagentProviderProxy) SetRetryObserver(observer RetryObserver) {
	if setter, ok := p.provider.(interface{ SetRetryObserver(RetryObserver) }); ok {
		setter.SetRetryObserver(observer)
	}
}

func (p *subagentProviderProxy) LastError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastErr
}

var _ SubagentExecutor = (*SubagentRunner)(nil)
var _ ToolBackend = SubagentToolBackend{}
