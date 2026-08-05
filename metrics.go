package main

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// Metrics 记录一次 nanocode 会话的可观测执行指标。
type Metrics struct {
	APIRequests      int `json:"api_requests"`
	APIFailures      int `json:"api_failures"`
	ToolRounds       int `json:"tool_rounds"`
	ToolsExecuted    int `json:"tools_executed"`
	ToolFailures     int `json:"tool_failures"`
	FailedBatches    int `json:"failed_batches"`
	RecoveredBatches int `json:"recovered_batches"`
	TasksStarted     int `json:"tasks_started"`
	TasksCompleted   int `json:"tasks_completed"`
	TasksAbandoned   int `json:"tasks_abandoned"`
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
}

// RecordTaskStart 记录一个新任务。
func (metrics *Metrics) RecordTaskStart() { metrics.TasksStarted++ }

// RecordTaskCompleted 记录一个已完成任务。
func (metrics *Metrics) RecordTaskCompleted() { metrics.TasksCompleted++ }

// RecordTaskAbandoned 记录一个已放弃任务。
func (metrics *Metrics) RecordTaskAbandoned() { metrics.TasksAbandoned++ }

// RecordUsage 累加 Messages 或 OpenAI 兼容的 token usage 字段。
func (metrics *Metrics) RecordUsage(usage map[string]any) {
	if len(usage) == 0 {
		return
	}
	metrics.InputTokens += usageValue(usage, "input_tokens", "prompt_tokens")
	metrics.OutputTokens += usageValue(usage, "output_tokens", "completion_tokens")
}

// RecordAPI 记录一次 API 请求及其失败状态。
func (metrics *Metrics) RecordAPI(failed bool) {
	metrics.APIRequests++
	if failed {
		metrics.APIFailures++
	}
}

// RecordTools 记录一个工具批次及回滚恢复结果。
func (metrics *Metrics) RecordTools(results []ToolResult, rollbackSucceeded bool) {
	metrics.ToolRounds++
	metrics.ToolsExecuted += len(results)
	failed := false
	for _, result := range results {
		if !result.IsFailure() {
			continue
		}
		metrics.ToolFailures++
		failed = true
	}
	if !failed {
		return
	}
	metrics.FailedBatches++
	if rollbackSucceeded {
		metrics.RecoveredBatches++
	}
}

// CompletionRate 返回已完成任务占已开始任务的比例。
func (metrics Metrics) CompletionRate() float64 {
	if metrics.TasksStarted == 0 {
		return 0
	}
	return float64(metrics.TasksCompleted) / float64(metrics.TasksStarted)
}

// RecoveryRate 返回回滚恢复成功的失败批次比例。
func (metrics Metrics) RecoveryRate() float64 {
	if metrics.FailedBatches == 0 {
		return 0
	}
	return float64(metrics.RecoveredBatches) / float64(metrics.FailedBatches)
}

// Summary 生成稳定顺序的单行指标摘要。
func (metrics Metrics) Summary() string {
	return fmt.Sprintf(
		"api=%d/%d failed, tool_rounds=%d, tools=%d, tool_failures=%d, failed_batches=%d, recovered=%d, recovery_rate=%.0f%%, completion=%.0f%%, tokens=%d/%d",
		metrics.APIRequests,
		metrics.APIFailures,
		metrics.ToolRounds,
		metrics.ToolsExecuted,
		metrics.ToolFailures,
		metrics.FailedBatches,
		metrics.RecoveredBatches,
		metrics.RecoveryRate()*100,
		metrics.CompletionRate()*100,
		metrics.InputTokens,
		metrics.OutputTokens,
	)
}

// ToMap 转换为会话 JSON 边界的开放对象。
func (metrics Metrics) ToMap() map[string]any {
	return map[string]any{
		"api_requests":      metrics.APIRequests,
		"api_failures":      metrics.APIFailures,
		"tool_rounds":       metrics.ToolRounds,
		"tools_executed":    metrics.ToolsExecuted,
		"tool_failures":     metrics.ToolFailures,
		"failed_batches":    metrics.FailedBatches,
		"recovered_batches": metrics.RecoveredBatches,
		"tasks_started":     metrics.TasksStarted,
		"tasks_completed":   metrics.TasksCompleted,
		"tasks_abandoned":   metrics.TasksAbandoned,
		"input_tokens":      metrics.InputTokens,
		"output_tokens":     metrics.OutputTokens,
		"completion_rate":   metrics.CompletionRate(),
		"recovery_rate":     metrics.RecoveryRate(),
	}
}

func usageValue(usage map[string]any, primary string, fallback string) int {
	value, present := usage[primary]
	if !present {
		value = usage[fallback]
	}
	return intValue(value)
}

func intValue(value any) int {
	switch number := value.(type) {
	case int:
		return number
	case int8:
		return int(number)
	case int16:
		return int(number)
	case int32:
		return int(number)
	case int64:
		return int(number)
	case uint:
		return int(number)
	case uint8:
		return int(number)
	case uint16:
		return int(number)
	case uint32:
		return int(number)
	case uint64:
		return int(number)
	case float32:
		return int(number)
	case float64:
		return int(number)
	case json.Number:
		if integer, err := number.Int64(); err == nil {
			return int(integer)
		}
		floating, _ := number.Float64()
		return int(floating)
	case string:
		integer, _ := strconv.Atoi(number)
		return integer
	case bool:
		if number {
			return 1
		}
	}
	return 0
}
