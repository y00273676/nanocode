package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

const maxParallelTools = 8

// ToolBatchStore 是工具批次所需的最小快照生命周期。
type ToolBatchStore interface {
	BeginBatch()
	CommitBatch()
	DiscardBatch()
}

type rollbackBatchStore interface {
	RollbackBatch() error
}

// ToolBatchOptions 注入工具批次的 hooks、可观测性与取消能力。
type ToolBatchOptions struct {
	Hooks          *HookRunner
	Store          ToolBatchStore
	Metrics        *Metrics
	Trace          *TraceLogger
	Cancellation   *CancellationToken
	ResultObserver func([]ToolResult) error
	ResultPrinter  func(string, map[string]any, string)
	ResultWriter   io.Writer
	TaskID         string
	TurnID         string
}

type toolExecution struct {
	id     string
	name   string
	input  map[string]any
	result ToolResult
}

type normalizedToolBlock struct {
	id    string
	name  string
	input map[string]any
}

// RunToolBatch 只并行执行连续的安全工具，并按模型输入顺序返回结果。
func RunToolBatch(
	ctx context.Context,
	registry *ToolRegistry,
	toolBlocks []ContentBlock,
	options ToolBatchOptions,
) ([]map[string]any, error) {
	if len(toolBlocks) == 0 {
		return []map[string]any{}, nil
	}
	if registry == nil {
		return nil, errors.New("tool registry is unavailable")
	}
	if options.Store == nil {
		return nil, errors.New("snapshot store is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	blocks, err := normalizeToolBlocks(toolBlocks)
	if err != nil {
		return nil, err
	}

	options.Store.BeginBatch()
	batchOpen := true
	batchID := NewCorrelationID("batch")
	executed := make([]toolExecution, 0, len(blocks))
	rollbackSucceeded := false

	execute := func(block normalizedToolBlock) toolExecution {
		if ctx.Err() != nil || options.Cancellation != nil && options.Cancellation.Cancelled() {
			return toolExecution{
				id: block.id, name: block.name, input: block.input,
				result: FatalResult("cancelled", "Tool execution cancelled", "", nil, nil),
			}
		}
		if options.Trace != nil {
			options.Trace.ToolStart(options.TaskID, options.TurnID, batchID, block.name, block.id, block.input)
		}
		var onRetry RetryObserver
		if options.Trace != nil {
			onRetry = func(attempt int, delay time.Duration, retryError *RetryableError) {
				options.Trace.Retry(block.name, attempt, delay, retryError, Metadata{
					"task_id": emptyStringToNil(options.TaskID), "turn_id": emptyStringToNil(options.TurnID),
					"batch_id": batchID, "tool_use_id": block.id,
				})
			}
		}
		approvalContext := make(map[string]string)
		for key, value := range map[string]string{
			"task_id": options.TaskID, "turn_id": options.TurnID, "tool_use_id": block.id,
		} {
			if value != "" {
				approvalContext[key] = value
			}
		}
		result := registry.RunResultWithAudit(block.name, block.input, RegistryRunOptions{
			Hooks: options.Hooks, OnRetry: onRetry, ApprovalContext: approvalContext, Context: ctx,
		})
		if options.Trace != nil {
			options.Trace.ToolEnd(options.TaskID, options.TurnID, batchID, block.name, block.id, result)
		}
		return toolExecution{id: block.id, name: block.name, input: block.input, result: result}
	}

	runSafeGroup := func(group []normalizedToolBlock) []toolExecution {
		if len(group) == 0 {
			return nil
		}
		if len(group) == 1 {
			return []toolExecution{execute(group[0])}
		}
		results := make([]toolExecution, len(group))
		jobs := make(chan int)
		workers := min(len(group), maxParallelTools)
		var wait sync.WaitGroup
		wait.Add(workers)
		for range workers {
			go func() {
				defer wait.Done()
				for index := range jobs {
					results[index] = execute(group[index])
				}
			}()
		}
		for index := range group {
			jobs <- index
		}
		close(jobs)
		wait.Wait()
		return results
	}

	safeGroup := make([]normalizedToolBlock, 0)
	for _, block := range blocks {
		tool, found := registry.Get(block.name)
		if found && tool.ParallelSafe && options.Hooks == nil {
			safeGroup = append(safeGroup, block)
			continue
		}
		executed = append(executed, runSafeGroup(safeGroup)...)
		safeGroup = safeGroup[:0]
		executed = append(executed, execute(block))
	}
	executed = append(executed, runSafeGroup(safeGroup)...)
	metricResults := make([]ToolResult, len(executed))
	for index, execution := range executed {
		metricResults[index] = execution.result
	}

	failedIDs := make([]string, 0)
	for _, execution := range executed {
		if execution.result.IsFailure() {
			failedIDs = append(failedIDs, execution.id)
		}
	}
	if len(failedIDs) == 0 {
		options.Store.CommitBatch()
		batchOpen = false
	} else if rollback, ok := options.Store.(rollbackBatchStore); ok {
		if options.Trace != nil {
			options.Trace.Rollback("start", options.TaskID, options.TurnID, batchID, failedIDs, nil)
		}
		batchOpen = false
		if err := rollback.RollbackBatch(); err != nil {
			if options.Trace != nil {
				options.Trace.Rollback("failed", options.TaskID, options.TurnID, batchID, failedIDs, err)
			}
			recordBatchMetrics(options.Metrics, metricResults, false)
			if options.Cancellation != nil {
				options.Cancellation.Cancel()
			}
			return nil, err
		}
		rollbackSucceeded = true
		if options.Trace != nil {
			options.Trace.Rollback("completed", options.TaskID, options.TurnID, batchID, failedIDs, nil)
		}
		for index, execution := range executed {
			if execution.result.IsFailure() {
				continue
			}
			tool, found := registry.Get(execution.name)
			if !found || len(tool.SideEffects.WriteArgs) == 0 {
				continue
			}
			executed[index].result = FatalResult(
				"rolled_back",
				"Tool completed, but its file changes were rolled back because another tool in this batch failed.",
				"Fix the failed tool and retry the file change.",
				Metadata{"rolled_back": true},
				nil,
			)
		}
	} else {
		options.Store.DiscardBatch()
		batchOpen = false
		if options.Trace != nil {
			options.Trace.Rollback("discarded", options.TaskID, options.TurnID, batchID, failedIDs, nil)
		}
	}
	if batchOpen {
		options.Store.DiscardBatch()
	}

	toolResults := make([]map[string]any, len(executed))
	for index, execution := range executed {
		rendered, err := execution.result.ToModelText()
		if err != nil {
			return nil, err
		}
		if options.ResultPrinter != nil {
			options.ResultPrinter(execution.name, execution.input, rendered)
		} else {
			tool, _ := registry.Get(execution.name)
			PrintToolResultWithParams(execution.name, execution.input, tool.Params, rendered, options.ResultWriter)
		}
		messageBlock, err := execution.result.ToMessageBlock(execution.id)
		if err != nil {
			return nil, err
		}
		toolResults[index] = messageBlock
	}
	recordBatchMetrics(options.Metrics, metricResults, rollbackSucceeded)
	if options.ResultObserver != nil {
		if err := options.ResultObserver(metricResults); err != nil {
			return nil, err
		}
	}
	return toolResults, nil
}

func normalizeToolBlocks(blocks []ContentBlock) ([]normalizedToolBlock, error) {
	normalized := make([]normalizedToolBlock, len(blocks))
	seen := make(map[string]struct{}, len(blocks))
	for index, block := range blocks {
		id, idOK := block["id"].(string)
		name, nameOK := block["name"].(string)
		input, inputOK := block["input"].(map[string]any)
		if !idOK || id == "" || !nameOK || name == "" || !inputOK {
			return nil, fmt.Errorf("invalid tool_use block at index %d", index)
		}
		if _, duplicate := seen[id]; duplicate {
			return nil, fmt.Errorf("duplicate tool_use id: %s", id)
		}
		seen[id] = struct{}{}
		normalized[index] = normalizedToolBlock{id: id, name: name, input: input}
	}
	return normalized, nil
}

func recordBatchMetrics(metrics *Metrics, results []ToolResult, rollbackSucceeded bool) {
	if metrics == nil {
		return
	}
	metrics.RecordTools(results, rollbackSucceeded)
}

func emptyStringToNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// AgentTurnOptions 汇总一次 agent 内层循环所需依赖。
type AgentTurnOptions struct {
	Registry       *ToolRegistry
	Messages       *[]map[string]any
	SystemPrompt   string
	ToolsSchema    *[]map[string]any
	HookRunner     *HookRunner
	Store          ToolBatchStore
	Provider       ModelProvider
	CallAPI        func(context.Context, []map[string]any, string, []map[string]any) (map[string]any, error)
	RenderMarkdown func(string) string
	Writer         io.Writer
	ToolPrinter    func(string, map[string]any, string)
	PlanState      *PlanState
	Metrics        *Metrics
	Trace          *TraceLogger
	Checkpoint     func() error
	Runtime        *RuntimeController
	Cancellation   *CancellationToken
	TaskID         string
}

// RunAgentTurn 执行模型与工具循环，直到模型不再请求工具或预算终止。
func RunAgentTurn(ctx context.Context, options AgentTurnOptions) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if options.Registry == nil || options.Messages == nil || options.Store == nil {
		return false, errors.New("agent turn requires registry, messages, and snapshot store")
	}
	if options.Provider == nil && options.CallAPI == nil {
		return false, errors.New("no model provider configured")
	}
	if options.ToolsSchema == nil {
		empty := make([]map[string]any, 0)
		options.ToolsSchema = &empty
	}
	if options.RenderMarkdown == nil {
		options.RenderMarkdown = func(text string) string { return text }
	}
	if options.Writer == nil {
		options.Writer = os.Stdout
	}
	if options.ToolPrinter == nil {
		options.ToolPrinter = func(name string, input map[string]any, rendered string) {
			tool, _ := options.Registry.Get(name)
			PrintToolResultWithParams(name, input, tool.Params, rendered, options.Writer)
		}
	}
	if options.Runtime == nil {
		controller, err := DefaultRuntimeBudget().Controller()
		if err != nil {
			return false, err
		}
		options.Runtime = controller
	}
	ownedCancellation := options.Cancellation == nil
	if ownedCancellation {
		options.Cancellation = NewCancellationToken(ctx)
		defer options.Cancellation.Cancel()
	}
	stopOuterCancellation := context.AfterFunc(ctx, options.Cancellation.Cancel)
	defer stopOuterCancellation()
	turnContext := options.Cancellation.Context()

	stop := func(termination *Termination) (bool, error) {
		if options.Trace != nil && termination != nil {
			options.Trace.Record("runtime_terminated", Metadata(termination.ToMap()))
		}
		if options.Checkpoint != nil {
			if err := options.Checkpoint(); err != nil {
				return false, err
			}
		}
		return false, nil
	}

	for {
		turnID := ""
		if options.Trace != nil && options.TaskID != "" {
			turnID = options.Trace.TurnStart(options.TaskID)
		}
		if termination := options.Runtime.CheckBeforeModel(turnContext); termination != nil {
			return stop(termination)
		}
		schema, err := options.Registry.Schema(turnContext)
		if err != nil {
			return false, fmt.Errorf("refreshing tool schema: %w", err)
		}
		*options.ToolsSchema = schema
		reservedTokens := EstimateTokens([]map[string]any{
			{"role": "system", "content": options.SystemPrompt},
			{"role": "system", "content": schema},
		}) + defaultMaxTokens
		*options.Messages = MaybeCompress(*options.Messages, CompressOptions{ReservedTokens: reservedTokens})

		if options.Metrics != nil {
			options.Metrics.RecordAPI(false)
		}
		if options.Trace != nil {
			options.Trace.Record("model_request", Metadata{
				"task_id": emptyStringToNil(options.TaskID), "turn_id": emptyStringToNil(turnID),
				"message_count": len(*options.Messages), "tool_count": len(schema),
			})
		}
		if setter, ok := options.Provider.(interface{ SetRetryObserver(RetryObserver) }); ok {
			setter.SetRetryObserver(func(attempt int, delay time.Duration, retryError *RetryableError) {
				if options.Trace != nil {
					options.Trace.Retry("model", attempt, delay, retryError, Metadata{
						"task_id": emptyStringToNil(options.TaskID), "turn_id": emptyStringToNil(turnID),
					})
				}
			})
		}

		streamed := false
		var streamMu sync.Mutex
		onText := func(text string) {
			streamMu.Lock()
			defer streamMu.Unlock()
			streamed = true
			fmt.Fprintf(options.Writer, "%s%s%s", Cyan, options.RenderMarkdown(text), Reset)
		}
		var response map[string]any
		if options.Provider != nil {
			response, err = options.Provider.Complete(turnContext, *options.Messages, options.SystemPrompt, schema, onText)
		} else {
			response, err = options.CallAPI(turnContext, *options.Messages, options.SystemPrompt, schema)
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || options.Cancellation.Cancelled() {
				options.Cancellation.Cancel()
				return stop(options.Runtime.CheckBeforeModel(turnContext))
			}
			if options.Trace != nil {
				options.Trace.Record("model_error", Metadata{
					"task_id": emptyStringToNil(options.TaskID), "turn_id": emptyStringToNil(turnID),
					"error_summary": PayloadSummary(err.Error()), "retryable": isRetryableError(err),
				})
				if options.TaskID != "" && turnID != "" {
					options.Trace.TurnEnd(options.TaskID, turnID, false)
				}
			}
			if isRetryableError(err) {
				if options.Metrics != nil {
					options.Metrics.APIFailures++
				}
				fmt.Fprintf(options.Writer, "%s⏺ API failed after %d retries: %v%s\n", Red, MaxRetries, err, Reset)
				return false, nil
			}
			return false, err
		}

		contentBlocks, err := validModelContent(response)
		if err != nil {
			return false, err
		}
		usage, _ := response["usage"].(map[string]any)
		if options.Trace != nil {
			options.Trace.Record("model_response", Metadata{
				"task_id": emptyStringToNil(options.TaskID), "turn_id": emptyStringToNil(turnID),
				"stop_reason": response["stop_reason"], "usage": usage, "content_blocks": len(contentBlocks),
			})
		}
		if options.Metrics != nil {
			options.Metrics.RecordUsage(usage)
		}
		options.Runtime.RecordUsage(usage)

		toolBlocks := make([]ContentBlock, 0)
		streamMu.Lock()
		wasStreamed := streamed
		streamMu.Unlock()
		if !wasStreamed {
			for _, block := range contentBlocks {
				if block["type"] == "text" {
					fmt.Fprintf(options.Writer, "\n%s⏺%s %s\n", Cyan, Reset, options.RenderMarkdown(block["text"].(string)))
				}
			}
		} else if len(contentBlocks) > 0 {
			fmt.Fprintln(options.Writer)
		}
		for _, block := range contentBlocks {
			if block["type"] == "tool_use" {
				toolBlocks = append(toolBlocks, block)
			}
		}
		if len(toolBlocks) > 0 {
			if termination := options.Runtime.CheckBeforeModel(turnContext); termination != nil {
				return stop(termination)
			}
			if termination := options.Runtime.CheckBeforeTools(toolBlocks); termination != nil {
				return stop(termination)
			}
		}

		toolResults, err := RunToolBatch(turnContext, options.Registry, toolBlocks, ToolBatchOptions{
			Hooks: options.HookRunner, Store: options.Store, Metrics: options.Metrics, Trace: options.Trace,
			Cancellation: options.Cancellation, ResultPrinter: options.ToolPrinter,
			ResultObserver: func(results []ToolResult) error {
				if len(results) == 0 {
					return nil
				}
				_, err := options.Runtime.RecordToolResults(results)
				return err
			},
			TaskID: options.TaskID, TurnID: turnID,
		})
		if err != nil {
			return false, err
		}
		*options.Messages = append(*options.Messages, map[string]any{"role": "assistant", "content": contentBlocks})
		if options.PlanState != nil {
			UpdatePlanState(options.PlanState, *options.Messages)
		}
		if len(toolResults) == 0 {
			if options.Trace != nil && options.TaskID != "" && turnID != "" {
				options.Trace.TurnEnd(options.TaskID, turnID, true)
			}
			return true, nil
		}
		*options.Messages = append(*options.Messages, map[string]any{"role": "user", "content": toolResults})
		if nudge, ok := AfterToolNudge(toolResults, *options.Messages, options.PlanState); ok {
			*options.Messages = append(*options.Messages, map[string]any{"role": "user", "content": nudge})
		}
		if options.Checkpoint != nil {
			if err := options.Checkpoint(); err != nil {
				return false, err
			}
		}
		if options.Trace != nil && options.TaskID != "" && turnID != "" {
			options.Trace.TurnEnd(options.TaskID, turnID, true)
		}
		if termination := options.Runtime.CheckBeforeModel(turnContext); termination != nil {
			return stop(termination)
		}
	}
}

func validModelContent(response map[string]any) ([]ContentBlock, error) {
	raw, exists := response["content"]
	if !exists {
		return []ContentBlock{}, nil
	}
	items := anySlice(raw)
	if items == nil {
		return nil, errors.New("model response content must be a list")
	}
	valid := make([]ContentBlock, 0, len(items))
	for _, item := range items {
		block, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch block["type"] {
		case "text":
			if _, ok := block["text"].(string); ok {
				valid = append(valid, ContentBlock(cloneObject(block)))
			}
		case "tool_use":
			_, idOK := block["id"].(string)
			_, nameOK := block["name"].(string)
			_, inputOK := block["input"].(map[string]any)
			if idOK && nameOK && inputOK {
				valid = append(valid, ContentBlock(cloneObject(block)))
			}
		}
	}
	return valid, nil
}

func isRetryableError(err error) bool {
	var retryable *RetryableError
	return errors.As(err, &retryable)
}

// PrepareAndAppendUserMessage 注入 plan-first 提示并追加用户消息。
func PrepareAndAppendUserMessage(messages *[]map[string]any, userInput string, planState *PlanState) {
	if messages == nil {
		return
	}
	prepared := PrepareUserTurn(userInput, *messages, planState)
	*messages = append(*messages, map[string]any{"role": "user", "content": prepared})
}
