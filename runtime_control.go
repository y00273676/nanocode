package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultMaxToolRounds      = 50
	DefaultMaxTokens          = 1_000_000
	DefaultMaxDurationSeconds = 3600.0
)

// TerminationReason 是一次 agent turn 主动停止的机器可读原因。
type TerminationReason string

const (
	TerminationCancelled        TerminationReason = "cancelled"
	TerminationToolRoundLimit   TerminationReason = "tool_round_limit"
	TerminationTokenLimit       TerminationReason = "token_limit"
	TerminationCostLimit        TerminationReason = "cost_limit"
	TerminationTimeLimit        TerminationReason = "time_limit"
	TerminationNoProgress       TerminationReason = "no_progress"
	TerminationRepeatedToolCall TerminationReason = "repeated_tool_call"
)

const (
	TerminationReasonCancelled        = TerminationCancelled
	TerminationReasonToolRoundLimit   = TerminationToolRoundLimit
	TerminationReasonTokenLimit       = TerminationTokenLimit
	TerminationReasonCostLimit        = TerminationCostLimit
	TerminationReasonTimeLimit        = TerminationTimeLimit
	TerminationReasonNoProgress       = TerminationNoProgress
	TerminationReasonRepeatedToolCall = TerminationRepeatedToolCall
)

// Termination 保存终止原因及当时的运行状态。
type Termination struct {
	Reason   TerminationReason `json:"reason"`
	Message  string            `json:"message"`
	Metadata Metadata          `json:"metadata"`
}

// ToMap 返回独立的协议对象。
func (t Termination) ToMap() map[string]any {
	metadata := cloneMetadata(t.Metadata)
	if metadata == nil {
		metadata = Metadata{}
	}
	return map[string]any{"reason": string(t.Reason), "message": t.Message, "metadata": metadata}
}

// RuntimeBudget 是单个 agent turn 的资源上限；nil 表示不限制。
type RuntimeBudget struct {
	MaxToolRounds        *int
	MaxTokens            *int
	MaxCostUSD           *float64
	MaxDuration          *time.Duration
	MaxNoProgressRounds  *int
	MaxRepeatedToolCalls *int
}

// DefaultRuntimeBudget 返回交互 CLI 的默认预算。
func DefaultRuntimeBudget() RuntimeBudget {
	toolRounds, tokens := DefaultMaxToolRounds, DefaultMaxTokens
	duration := time.Duration(DefaultMaxDurationSeconds * float64(time.Second))
	noProgress, repeated := 3, 3
	return RuntimeBudget{
		MaxToolRounds:        &toolRounds,
		MaxTokens:            &tokens,
		MaxDuration:          &duration,
		MaxNoProgressRounds:  &noProgress,
		MaxRepeatedToolCalls: &repeated,
	}
}

// RuntimeBudgetFromEnv 从环境变量读取预算。
func RuntimeBudgetFromEnv() (RuntimeBudget, error) {
	budget := DefaultRuntimeBudget()
	var err error
	if budget.MaxToolRounds, err = envIntLimit("NANOCODE_MAX_TOOL_ROUNDS", budget.MaxToolRounds); err != nil {
		return RuntimeBudget{}, err
	}
	if budget.MaxTokens, err = envIntLimit("NANOCODE_MAX_TOKENS", budget.MaxTokens); err != nil {
		return RuntimeBudget{}, err
	}
	if budget.MaxCostUSD, err = envFloatLimit("NANOCODE_MAX_COST_USD", nil); err != nil {
		return RuntimeBudget{}, err
	}
	seconds, err := envFloatLimit("NANOCODE_MAX_DURATION_SECONDS", floatPointer(DefaultMaxDurationSeconds))
	if err != nil {
		return RuntimeBudget{}, err
	}
	if seconds == nil {
		budget.MaxDuration = nil
	} else {
		duration := time.Duration(*seconds * float64(time.Second))
		budget.MaxDuration = &duration
	}
	if budget.MaxNoProgressRounds, err = envIntLimit("NANOCODE_MAX_NO_PROGRESS_ROUNDS", budget.MaxNoProgressRounds); err != nil {
		return RuntimeBudget{}, err
	}
	if budget.MaxRepeatedToolCalls, err = envIntLimit("NANOCODE_MAX_REPEATED_TOOL_CALLS", budget.MaxRepeatedToolCalls); err != nil {
		return RuntimeBudget{}, err
	}
	if err := budget.Validate(); err != nil {
		return RuntimeBudget{}, err
	}
	return budget, nil
}

// Validate 检查所有已启用上限。
func (b RuntimeBudget) Validate() error {
	for name, value := range map[string]*int{"max_tool_rounds": b.MaxToolRounds, "max_tokens": b.MaxTokens, "max_no_progress_rounds": b.MaxNoProgressRounds, "max_repeated_tool_calls": b.MaxRepeatedToolCalls} {
		if value != nil && *value < 1 {
			return fmt.Errorf("%s must be at least 1", name)
		}
	}
	if b.MaxCostUSD != nil && *b.MaxCostUSD <= 0 {
		return fmt.Errorf("max_cost_usd must be positive")
	}
	if b.MaxDuration != nil && *b.MaxDuration <= 0 {
		return fmt.Errorf("max_duration_seconds must be positive")
	}
	return nil
}

// CancellationToken 在 context 与已登记子进程间传播取消。
type CancellationToken struct {
	mu         sync.Mutex
	parent     context.Context
	ctx        context.Context
	cancel     context.CancelFunc
	cancelled  bool
	processes  map[*os.Process]struct{}
	generation uint64
}

// NewCancellationToken 创建可复用的取消令牌。
func NewCancellationToken(parents ...context.Context) *CancellationToken {
	parent := context.Background()
	if len(parents) > 0 && parents[0] != nil {
		parent = parents[0]
	}
	ctx, cancel := context.WithCancel(parent)
	t := &CancellationToken{parent: parent, ctx: ctx, cancel: cancel, processes: make(map[*os.Process]struct{})}
	go t.watch(ctx, 0)
	return t
}

func (t *CancellationToken) watch(ctx context.Context, generation uint64) {
	<-ctx.Done()
	t.cancelGeneration(generation)
}

func (t *CancellationToken) cancelGeneration(generation uint64) {
	t.mu.Lock()
	if t.generation != generation || t.cancelled {
		t.mu.Unlock()
		return
	}
	t.cancelled = true
	processes := make([]*os.Process, 0, len(t.processes))
	for process := range t.processes {
		processes = append(processes, process)
	}
	t.mu.Unlock()
	for _, process := range processes {
		_ = terminateProcessGroup(process)
	}
}

// Context 返回当前任务的取消上下文。
func (t *CancellationToken) Context() context.Context { t.mu.Lock(); defer t.mu.Unlock(); return t.ctx }

// Cancel 通知协作者停止并终止已登记进程。
func (t *CancellationToken) Cancel() {
	t.mu.Lock()
	cancel, generation := t.cancel, t.generation
	t.mu.Unlock()
	cancel()
	t.cancelGeneration(generation)
}

// Cancelled 报告当前任务是否已取消。
func (t *CancellationToken) Cancelled() bool { t.mu.Lock(); defer t.mu.Unlock(); return t.cancelled }

// Reset 在所有子进程清理后复用令牌。
func (t *CancellationToken) Reset() error {
	t.mu.Lock()
	if len(t.processes) != 0 {
		t.mu.Unlock()
		return fmt.Errorf("cannot reset cancellation token with active processes")
	}
	oldCancel := t.cancel
	t.generation++
	generation := t.generation
	t.ctx, t.cancel = context.WithCancel(t.parent)
	t.cancelled = false
	ctx := t.ctx
	t.mu.Unlock()
	oldCancel()
	go t.watch(ctx, generation)
	return nil
}

// RegisterProcess 登记子进程；已取消时会立即终止它。
func (t *CancellationToken) RegisterProcess(process *os.Process) bool {
	if process == nil {
		return false
	}
	t.mu.Lock()
	t.processes[process] = struct{}{}
	cancelled := t.cancelled || t.ctx.Err() != nil
	if cancelled {
		t.cancelled = true
	}
	t.mu.Unlock()
	if cancelled {
		_ = terminateProcessGroup(process)
	}
	return !cancelled
}

// UnregisterProcess 在进程回收后移除登记。
func (t *CancellationToken) UnregisterProcess(process *os.Process) {
	t.mu.Lock()
	delete(t.processes, process)
	t.mu.Unlock()
}

// RuntimeController 累计 usage 并在安全边界决定是否终止。
type RuntimeController struct {
	mu                                    sync.Mutex
	budget                                RuntimeBudget
	clock                                 func() time.Time
	startedAt                             time.Time
	toolRounds, inputTokens, outputTokens int
	costUSD                               float64
	termination                           *Termination
	lastToolBatch                         string
	repeatedToolBatches                   int
	lastResultBatch                       string
	noProgressRounds                      int
}

// NewRuntimeController 创建一次独立 turn 的运行状态。
func NewRuntimeController(budget RuntimeBudget, clocks ...func() time.Time) (*RuntimeController, error) {
	if err := budget.Validate(); err != nil {
		return nil, err
	}
	clock := time.Now
	if len(clocks) > 0 && clocks[0] != nil {
		clock = clocks[0]
	}
	return &RuntimeController{budget: budget, clock: clock, startedAt: clock()}, nil
}

// Controller 用该预算创建运行状态。
func (b RuntimeBudget) Controller() (*RuntimeController, error) { return NewRuntimeController(b) }

// TotalTokens 返回累计输入与输出 token 数。
func (r *RuntimeController) TotalTokens() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inputTokens + r.outputTokens
}

// ToolRounds 返回已完成工具批次数。
func (r *RuntimeController) ToolRounds() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.toolRounds
}

// Termination 返回当前终止决定的副本。
func (r *RuntimeController) Termination() *Termination {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneTermination(r.termination)
}

// RecordUsage 累计 provider usage。
func (r *RuntimeController) RecordUsage(usage map[string]any) {
	if len(usage) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inputTokens += int(firstNumber(usage, "input_tokens", "prompt_tokens"))
	r.outputTokens += int(firstNumber(usage, "output_tokens", "completion_tokens"))
	for _, key := range []string{"cost_usd", "total_cost_usd", "cost"} {
		if value, ok := numeric(usage[key]); ok {
			r.costUSD += value
			break
		}
	}
}

// CheckBeforeModel 在 API 调用前检查 context、时长和 usage。
func (r *RuntimeController) CheckBeforeModel(ctx context.Context) *Termination {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx != nil {
		select {
		case <-ctx.Done():
			return r.stop(TerminationCancelled, "Task cancelled", nil)
		default:
		}
	}
	if r.budget.MaxDuration != nil {
		elapsed := r.clock().Sub(r.startedAt)
		if elapsed >= *r.budget.MaxDuration {
			return r.stop(TerminationTimeLimit, "Runtime duration limit reached", Metadata{"elapsed_seconds": elapsed.Seconds(), "limit": r.budget.MaxDuration.Seconds()})
		}
	}
	total := r.inputTokens + r.outputTokens
	if r.budget.MaxTokens != nil && total >= *r.budget.MaxTokens {
		return r.stop(TerminationTokenLimit, "Token budget reached", Metadata{"tokens": total, "limit": *r.budget.MaxTokens})
	}
	if r.budget.MaxCostUSD != nil && r.costUSD >= *r.budget.MaxCostUSD {
		return r.stop(TerminationCostLimit, "Cost budget reached", Metadata{"cost_usd": r.costUSD, "limit": *r.budget.MaxCostUSD})
	}
	return cloneTermination(r.termination)
}

// CheckBeforeTools 在副作用前阻止超限或重复工具批次。
func (r *RuntimeController) CheckBeforeTools(blocks []ContentBlock) *Termination {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(blocks) == 0 {
		return cloneTermination(r.termination)
	}
	if r.budget.MaxToolRounds != nil && r.toolRounds >= *r.budget.MaxToolRounds {
		return r.stop(TerminationToolRoundLimit, "Tool round limit reached", Metadata{"tool_rounds": r.toolRounds, "limit": *r.budget.MaxToolRounds})
	}
	signature := canonicalJSON(toolSignature(blocks))
	repeats := 1
	if signature == r.lastToolBatch {
		repeats = r.repeatedToolBatches + 1
	}
	if r.budget.MaxRepeatedToolCalls != nil && repeats >= *r.budget.MaxRepeatedToolCalls {
		return r.stop(TerminationRepeatedToolCall, "Repeated identical tool call batch detected", Metadata{"repeats": repeats, "limit": *r.budget.MaxRepeatedToolCalls})
	}
	r.lastToolBatch, r.repeatedToolBatches = signature, repeats
	return nil
}

// RecordToolResults 统计工具轮次并识别不变结果。
func (r *RuntimeController) RecordToolResults(results []ToolResult) (*Termination, error) {
	rendered := make([]string, len(results))
	for index, result := range results {
		text, err := result.ToModelText()
		if err != nil {
			return nil, err
		}
		rendered[index] = text
	}
	signature := canonicalJSON(rendered)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.toolRounds++
	if signature == r.lastResultBatch {
		r.noProgressRounds++
	} else {
		r.lastResultBatch, r.noProgressRounds = signature, 0
	}
	if r.budget.MaxNoProgressRounds != nil && r.noProgressRounds >= *r.budget.MaxNoProgressRounds {
		return r.stop(TerminationNoProgress, "No progress across consecutive tool rounds", Metadata{"no_progress_rounds": r.noProgressRounds, "limit": *r.budget.MaxNoProgressRounds}), nil
	}
	return cloneTermination(r.termination), nil
}

func (r *RuntimeController) stop(reason TerminationReason, message string, metadata Metadata) *Termination {
	if r.termination == nil {
		stored := cloneMetadata(metadata)
		if stored == nil {
			stored = Metadata{}
		}
		r.termination = &Termination{Reason: reason, Message: message, Metadata: stored}
	}
	return cloneTermination(r.termination)
}

func cloneTermination(value *Termination) *Termination {
	if value == nil {
		return nil
	}
	copy := *value
	copy.Metadata = cloneMetadata(value.Metadata)
	if copy.Metadata == nil && value.Metadata != nil {
		copy.Metadata = Metadata{}
	}
	return &copy
}
func toolSignature(blocks []ContentBlock) []map[string]any {
	result := make([]map[string]any, len(blocks))
	for i, block := range blocks {
		input := block["input"]
		if input == nil {
			input = map[string]any{}
		}
		result[i] = map[string]any{"name": block["name"], "input": input}
	}
	return result
}
func canonicalJSON(value any) string {
	var output bytes.Buffer
	encoder := json.NewEncoder(&output)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return strings.TrimSuffix(output.String(), "\n")
}
func firstNumber(values map[string]any, primary, fallback string) float64 {
	if value, exists := values[primary]; exists {
		number, _ := numeric(value)
		return number
	}
	number, _ := numeric(values[fallback])
	return number
}
func numeric(value any) (float64, bool) {
	switch v := value.(type) {
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case float64:
		return v, true
	case json.Number:
		n, err := v.Float64()
		return n, err == nil
	default:
		return 0, false
	}
}
func floatPointer(value float64) *float64 { return &value }
func disabled(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "off", "none", "unlimited":
		return true
	}
	return false
}
func envIntLimit(name string, fallback *int) (*int, error) {
	raw, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	if disabled(raw) {
		return nil, nil
	}
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", name, err)
	}
	return &value, nil
}
func envFloatLimit(name string, fallback *float64) (*float64, error) {
	raw, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	if disabled(raw) {
		return nil, nil
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", name, err)
	}
	return &value, nil
}
