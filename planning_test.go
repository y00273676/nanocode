package main

import (
	"strings"
	"testing"
)

func TestIsComplexTask(t *testing.T) {
	tests := []struct {
		name string
		text string
		want bool
	}{
		{"short simple", "what files are here?", false},
		{"explicit Chinese steps", "请按步骤完成这个详细的项目修复任务，并且记录所有验证结果", true},
		{"several actions", "创建项目、写测试、运行测试、修复失败测试、然后提交", true},
		{"single long action", "please create a small file containing a friendly greeting for me", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := IsComplexTask(test.text); got != test.want {
				t.Fatalf("IsComplexTask() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestParseAndFormatPlan(t *testing.T) {
	tests := []struct {
		name       string
		text       string
		wantStatus string
		wantSteps  []PlanStep
	}{
		{"missing", "no plan", "abandoned", nil},
		{"empty", "[PLAN]\nnotes only\n[/PLAN]", "active", nil},
		{"mixed", "[PLAN]\n1. [x] inspect\n2. [→] implement\n- test\n[/PLAN]", "active", []PlanStep{{"inspect", "completed"}, {"implement", "active"}, {"test", "pending"}}},
		{"complete", "[PLAN]\n1. [X] inspect\n* [x] test\n[/PLAN]", "completed", []PlanStep{{"inspect", "completed"}, {"test", "completed"}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := ParsePlan(test.text)
			if got.Status != test.wantStatus || len(got.Steps) != len(test.wantSteps) {
				t.Fatalf("ParsePlan() = %#v", got)
			}
			for index := range test.wantSteps {
				if got.Steps[index] != test.wantSteps[index] {
					t.Fatalf("step %d = %#v, want %#v", index, got.Steps[index], test.wantSteps[index])
				}
			}
		})
	}

	formatted := FormatPlan(ParsePlan("[PLAN]\n1. [x] inspect\n2. [→] implement\n3. test\n[/PLAN]"))
	if !strings.Contains(formatted, "2. [→] implement") {
		t.Fatalf("FormatPlan() = %q", formatted)
	}
}

func TestPlanningStateLifecycle(t *testing.T) {
	complexTask := "创建项目、写测试、运行测试、修复失败测试、然后提交"
	messages := []map[string]any{{
		"role":    "assistant",
		"content": []ContentBlock{{"type": "text", "text": "[PLAN]\n1. implement\n[/PLAN]"}},
	}}
	if prepared := PrepareUserTurn(complexTask, messages, nil); strings.Contains(prepared, PlanFirstSuffix) {
		t.Fatal("active history plan should block a new plan")
	}

	tests := []struct {
		name       string
		status     string
		wantSuffix bool
		wantNudge  bool
	}{
		{"active", "active", false, true},
		{"completed", "completed", true, false},
		{"abandoned", "abandoned", true, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := PlanState{Status: test.status}
			prepared := PrepareUserTurn(complexTask, messages, &state)
			if strings.Contains(prepared, PlanFirstSuffix) != test.wantSuffix {
				t.Fatalf("PrepareUserTurn() = %q", prepared)
			}
			_, ok := AfterToolNudge([]map[string]any{{"content": "ok"}}, messages, &state)
			if ok != test.wantNudge {
				t.Fatalf("AfterToolNudge() present = %v, want %v", ok, test.wantNudge)
			}
		})
	}
}

func TestUpdatePlanStateUsesOnlyCurrentResponse(t *testing.T) {
	state := PlanState{Status: "completed", Reason: "completed by user"}
	messages := []map[string]any{
		{"role": "assistant", "content": "[PLAN]\n1. old work\n[/PLAN]"},
		{"role": "user", "content": "continue"},
		{"role": "assistant", "content": "done without a new plan"},
	}
	UpdatePlanState(&state, messages)
	if state.Status != "completed" || state.Reason != "completed by user" {
		t.Fatalf("state = %#v", state)
	}

	messages[len(messages)-1]["content"] = []any{
		map[string]any{"type": "text", "text": "[PLAN]\n1. new work\n[/PLAN]"},
	}
	UpdatePlanState(&state, messages)
	if state.Status != "active" || len(state.Steps) != 1 || state.Steps[0].Text != "new work" {
		t.Fatalf("state = %#v", state)
	}
}

func TestAfterToolNudgeDetectsStructuredFailure(t *testing.T) {
	messages := []map[string]any{{"role": "assistant", "content": "[PLAN]\n1. implement\n[/PLAN]"}}
	failure, err := FatalResult("edit_failed", "not found", "", nil, nil).ToModelText()
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		results []map[string]any
		want    string
	}{
		{"success", []map[string]any{{"content": "ok"}}, ContinueNudge},
		{"failure", []map[string]any{{"content": failure}}, FailureNudge},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := AfterToolNudge(test.results, messages, nil)
			if !ok || got != test.want {
				t.Fatalf("AfterToolNudge() = %q, %v", got, ok)
			}
		})
	}
}

func TestPlanStateMapNormalization(t *testing.T) {
	state := PlanStateFromMap(map[string]any{
		"status": "unknown",
		"steps": []any{
			map[string]any{"text": "keep", "status": "active"},
			map[string]any{"text": "normalize", "status": "unknown"},
			map[string]any{"text": ""},
		},
		"reason": "manual",
	})
	if state.Status != "abandoned" || len(state.Steps) != 2 || state.Steps[1].Status != "pending" {
		t.Fatalf("PlanStateFromMap() = %#v", state)
	}
}
