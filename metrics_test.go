package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMetricsRecordUsage(t *testing.T) {
	tests := []struct {
		name   string
		usage  map[string]any
		input  int
		output int
	}{
		{"messages names", map[string]any{"input_tokens": 10, "output_tokens": 4}, 10, 4},
		{"openai fallback", map[string]any{"prompt_tokens": json.Number("8"), "completion_tokens": float64(3)}, 8, 3},
		{"primary wins", map[string]any{"input_tokens": 2, "prompt_tokens": 99, "output_tokens": 1, "completion_tokens": 99}, 2, 1},
		{"unrelated usage", map[string]any{"cost_usd": 0.25}, 0, 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var metrics Metrics
			metrics.RecordUsage(test.usage)
			if metrics.InputTokens != test.input || metrics.OutputTokens != test.output {
				t.Fatalf("tokens = %d/%d, want %d/%d", metrics.InputTokens, metrics.OutputTokens, test.input, test.output)
			}
		})
	}
}

func TestMetricsRecordToolsAndRecovery(t *testing.T) {
	tests := []struct {
		name              string
		results           []ToolResult
		rollbackSucceeded bool
		failed            int
		failedBatches     int
		recovered         int
	}{
		{"success", []ToolResult{SuccessResult("ok", nil, nil)}, false, 0, 0, 0},
		{"two failures counted in one batch", []ToolResult{FatalResult("first", "bad", "", nil, nil), FatalResult("second", "bad", "", nil, nil)}, false, 2, 1, 0},
		{"rollback recovery", []ToolResult{FatalResult("failed", "bad", "", nil, nil)}, true, 1, 1, 1},
		{"empty batch", nil, true, 0, 0, 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var metrics Metrics
			metrics.RecordTools(test.results, test.rollbackSucceeded)
			if metrics.ToolRounds != 1 || metrics.ToolsExecuted != len(test.results) || metrics.ToolFailures != test.failed || metrics.FailedBatches != test.failedBatches || metrics.RecoveredBatches != test.recovered {
				t.Fatalf("metrics = %#v", metrics)
			}
		})
	}
}

func TestMetricsRatesSummaryAndMap(t *testing.T) {
	var metrics Metrics
	for range 2 {
		metrics.RecordTaskStart()
	}
	metrics.RecordTaskCompleted()
	metrics.RecordTaskAbandoned()
	metrics.RecordAPI(false)
	metrics.RecordAPI(true)
	metrics.RecordTools([]ToolResult{FatalResult("failed", "bad", "", nil, nil)}, true)
	metrics.RecordTools([]ToolResult{FatalResult("failed", "bad", "", nil, nil)}, false)
	metrics.RecordUsage(map[string]any{"input_tokens": 12, "output_tokens": 5})

	if metrics.CompletionRate() != 0.5 || metrics.RecoveryRate() != 0.5 {
		t.Fatalf("rates = %v/%v", metrics.CompletionRate(), metrics.RecoveryRate())
	}
	summary := metrics.Summary()
	for _, fragment := range []string{"api=2/1 failed", "failed_batches=2", "recovery_rate=50%", "completion=50%", "tokens=12/5"} {
		if !strings.Contains(summary, fragment) {
			t.Fatalf("summary %q missing %q", summary, fragment)
		}
	}
	exported := metrics.ToMap()
	if exported["recovery_rate"] != 0.5 || exported["completion_rate"] != 0.5 || exported["tasks_abandoned"] != 1 {
		t.Fatalf("ToMap() = %#v", exported)
	}
}

func TestMetricsZeroValueRates(t *testing.T) {
	var metrics Metrics
	if metrics.CompletionRate() != 0 || metrics.RecoveryRate() != 0 {
		t.Fatalf("zero rates = %v/%v", metrics.CompletionRate(), metrics.RecoveryRate())
	}
}
