package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestEstimateTokensGrowsWithContent(t *testing.T) {
	tests := []struct {
		name     string
		messages []map[string]any
	}{
		{"short", []map[string]any{{"role": "user", "content": "hi"}}},
		{"long", []map[string]any{{"role": "user", "content": strings.Repeat("x", 400)}}},
	}
	short := EstimateTokens(tests[0].messages)
	long := EstimateTokens(tests[1].messages)
	if short >= long {
		t.Fatalf("short tokens = %d, long tokens = %d", short, long)
	}
}

func TestEstimateTokensUsesPythonJSONSpacingForBlocks(t *testing.T) {
	messages := []map[string]any{{
		"role":    "assistant",
		"content": []ContentBlock{{"type": "text", "text": "hello"}},
	}}
	// Python json.dumps(..., ensure_ascii=False) 的该内容长度为 35。
	if got := EstimateTokens(messages); got != 8 {
		t.Fatalf("EstimateTokens() = %d, want 8", got)
	}
}

func TestMaybeCompressKeepsRecentTurnsAndFixedSections(t *testing.T) {
	var messages []map[string]any
	for index := range 55 {
		messages = append(messages,
			map[string]any{"role": "user", "content": fmt.Sprintf("constraint %d", index)},
			map[string]any{"role": "assistant", "content": []ContentBlock{
				{"type": "text", "text": fmt.Sprintf("decision %d", index)},
				{"type": "tool_use", "name": "write", "input": map[string]any{"path": fmt.Sprintf("file%d.py", index)}},
			}},
		)
	}
	compressed := MaybeCompress(messages, CompressOptions{TokenBudget: 1000, KeepRecentTurns: 6})
	if len(compressed) >= len(messages) {
		t.Fatalf("compressed length = %d, original = %d", len(compressed), len(messages))
	}
	summary, ok := compressed[0]["content"].(string)
	if !ok || !strings.HasPrefix(summary, SummaryHeader) {
		t.Fatalf("summary = %#v", compressed[0]["content"])
	}
	for _, section := range SummarySections {
		if strings.Count(summary, section) != 1 {
			t.Fatalf("section %q count in summary = %d", section, strings.Count(summary, section))
		}
	}
	recent := fmt.Sprint(compressed[len(compressed)-12:])
	if !strings.Contains(recent, "constraint 54") {
		t.Fatalf("recent window lost latest constraint: %s", recent)
	}
}

func TestMaybeCompressReservesExternalBudget(t *testing.T) {
	var messages []map[string]any
	for index := range 8 {
		messages = append(messages,
			map[string]any{"role": "user", "content": fmt.Sprintf("constraint %d", index)},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "text", "text": "decision"},
				map[string]any{"type": "tool_use", "name": "write", "input": map[string]any{"path": fmt.Sprintf("file%d.py", index)}},
			}},
		)
	}
	compressed := MaybeCompress(messages, CompressOptions{
		TokenBudget:     1000,
		ReservedTokens:  800,
		KeepRecentTurns: 2,
	})
	if len(compressed) >= len(messages) {
		t.Fatalf("reserved budget did not trigger compression")
	}
}

func TestMaybeCompressMergesPreviousSummaryWithoutDuplicates(t *testing.T) {
	earlyConstraint := "早期约束：保持兼容 Python 3.10"
	earlyFile := "src/early.py"
	messages := []map[string]any{
		{"role": "user", "content": earlyConstraint},
		{"role": "assistant", "content": []ContentBlock{{"type": "tool_use", "name": "write", "input": map[string]any{"path": earlyFile}}}},
		{"role": "user", "content": "完成第一阶段实现"},
		{"role": "assistant", "content": []ContentBlock{{"type": "tool_use", "name": "write", "input": map[string]any{"path": "src/phase1.py"}}}},
		{"role": "user", "content": "运行第一轮测试"},
		{"role": "assistant", "content": []ContentBlock{{"type": "tool_use", "name": "write", "input": map[string]any{"path": "src/tests.py"}}}},
		{"role": "user", "content": earlyConstraint},
		{"role": "assistant", "content": []ContentBlock{{"type": "tool_use", "name": "write", "input": map[string]any{"path": earlyFile}}}},
		{"role": "user", "content": "继续最近的实现"},
		{"role": "assistant", "content": []ContentBlock{{"type": "tool_use", "name": "write", "input": map[string]any{"path": "src/latest.py"}}}},
	}
	first := MaybeCompress(messages, CompressOptions{Force: true, KeepRecentTurns: 2})
	second := MaybeCompress(first, CompressOptions{Force: true, KeepRecentTurns: 1})
	summary := second[0]["content"].(string)
	if strings.Count(summary, earlyConstraint) != 1 || strings.Count(summary, earlyFile) != 1 {
		t.Fatalf("summary did not stably deduplicate history:\n%s", summary)
	}
}

func TestMaybeCompressReplacesStaleRemainingSteps(t *testing.T) {
	first := MaybeCompress([]map[string]any{
		{"role": "user", "content": "start parser"},
		{"role": "assistant", "content": []ContentBlock{{"type": "text", "text": "[PLAN]\n1. implement parser\n[/PLAN]"}}},
		{"role": "user", "content": "continue"},
		{"role": "assistant", "content": []ContentBlock{{"type": "text", "text": "continuing"}}},
	}, CompressOptions{Force: true, KeepRecentTurns: 1})
	if !strings.Contains(first[0]["content"].(string), "implement parser") {
		t.Fatal("first summary lost remaining step")
	}

	secondInput := append(first,
		map[string]any{"role": "user", "content": "update parser plan"},
		map[string]any{"role": "assistant", "content": []ContentBlock{{"type": "text", "text": "[PLAN]\n1. [x] implement parser\n[/PLAN]"}}},
		map[string]any{"role": "user", "content": "finish"},
	)
	second := MaybeCompress(secondInput, CompressOptions{Force: true, KeepRecentTurns: 1})
	summary := second[0]["content"].(string)
	remaining := summary[strings.Index(summary, "[Remaining steps]"):]
	if strings.Contains(remaining, "implement parser") || !strings.Contains(remaining, "None recorded") {
		t.Fatalf("stale remaining step survived:\n%s", summary)
	}
}

func TestMaybeCompressLeavesSmallConversationUntouched(t *testing.T) {
	messages := []map[string]any{{"role": "user", "content": "hello"}}
	compressed := MaybeCompress(messages, CompressOptions{})
	if len(compressed) != 1 || &compressed[0] != &messages[0] {
		t.Fatalf("small conversation should remain unchanged")
	}
}
