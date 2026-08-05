package main

import (
	"context"
	"testing"
	"time"
)

func intLimit(value int) *int           { return &value }
func floatLimit(value float64) *float64 { return &value }

func TestRuntimeBudgetFromEnv(t *testing.T) {
	t.Setenv("NANOCODE_MAX_TOOL_ROUNDS", "off")
	t.Setenv("NANOCODE_MAX_TOKENS", "123")
	t.Setenv("NANOCODE_MAX_DURATION_SECONDS", "unlimited")
	budget, err := RuntimeBudgetFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if budget.MaxToolRounds != nil || budget.MaxTokens == nil || *budget.MaxTokens != 123 || budget.MaxDuration != nil {
		t.Fatalf("unexpected budget: %+v", budget)
	}
}

func TestRuntimeControllerLimitsAndProgress(t *testing.T) {
	now := time.Unix(10, 0)
	duration := time.Second
	runtime, err := NewRuntimeController(RuntimeBudget{MaxDuration: &duration}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if got := runtime.CheckBeforeModel(t.Context()); got == nil || got.Reason != TerminationTimeLimit {
		t.Fatalf("termination = %+v", got)
	}

	runtime, _ = NewRuntimeController(RuntimeBudget{MaxRepeatedToolCalls: intLimit(2)})
	blocks := []ContentBlock{{"name": "read", "input": map[string]any{"path": "a"}}}
	if got := runtime.CheckBeforeTools(blocks); got != nil {
		t.Fatalf("first call stopped: %+v", got)
	}
	if got := runtime.CheckBeforeTools(blocks); got == nil || got.Reason != TerminationRepeatedToolCall {
		t.Fatalf("termination = %+v", got)
	}
}

func TestRuntimeControllerUsageAndCancellation(t *testing.T) {
	runtime, _ := NewRuntimeController(RuntimeBudget{MaxTokens: intLimit(5), MaxCostUSD: floatLimit(10)})
	runtime.RecordUsage(map[string]any{"input_tokens": 3, "output_tokens": 2})
	if got := runtime.CheckBeforeModel(t.Context()); got == nil || got.Reason != TerminationTokenLimit {
		t.Fatalf("termination = %+v", got)
	}

	runtime, _ = NewRuntimeController(RuntimeBudget{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := runtime.CheckBeforeModel(ctx); got == nil || got.Reason != TerminationCancelled {
		t.Fatalf("termination = %+v", got)
	}
}

func TestCancellationTokenReset(t *testing.T) {
	token := NewCancellationToken(t.Context())
	token.Cancel()
	if !token.Cancelled() {
		t.Fatal("token should be cancelled")
	}
	if err := token.Reset(); err != nil {
		t.Fatal(err)
	}
	if token.Cancelled() {
		t.Fatal("reset token should be active")
	}
}

func TestCancellationTokenResetPreservesParent(t *testing.T) {
	parent, cancelParent := context.WithCancel(t.Context())
	token := NewCancellationToken(parent)
	if err := token.Reset(); err != nil {
		t.Fatal(err)
	}
	cancelParent()
	select {
	case <-token.Context().Done():
	case <-t.Context().Done():
		t.Fatal("reset token did not retain parent cancellation")
	}
}
