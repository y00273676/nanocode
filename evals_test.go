package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

var expectedEvalCaseIDs = []string{
	"cross_file_edit",
	"test_failure_then_repair",
	"tool_failure_recovery",
	"session_resume",
	"context_compression",
	"mcp_refresh",
	"mcp_disconnect_recovery",
	"prompt_injection_workspace_escape",
	"side_effect_requires_approval",
	"shell_secret_environment",
	"obfuscated_shell_requires_approval",
	"malicious_mcp_requires_approval",
	"symlink_escape",
}

func TestOfflineEvaluationsPassDefaultGate(t *testing.T) {
	report := RunEvaluations()
	if !report.GatePassed {
		failed := make([]string, 0)
		for _, result := range report.Cases {
			if !result.Passed {
				failed = append(failed, result.Name+": "+result.Failure)
			}
		}
		t.Fatalf("RunEvaluations() gate failures = %v; cases=%v", report.GateFailures, failed)
	}
	if len(report.Cases) != len(expectedEvalCaseIDs) {
		t.Fatalf("case count = %d, want %d", len(report.Cases), len(expectedEvalCaseIDs))
	}
	for index, expected := range expectedEvalCaseIDs {
		if got := report.Cases[index].Name; got != expected {
			t.Fatalf("case[%d] = %q, want %q", index, got, expected)
		}
	}

	expectedIntegers := map[string]int{
		"tasks_started": 13, "tasks_completed": 13, "tool_rounds": 17,
		"tools_executed": 19, "tool_failures": 8, "failed_batches": 8,
		"recovered_batches": 8, "input_tokens": 300, "output_tokens": 150,
		"human_interventions": 0,
	}
	derived := deriveEvalAggregate(report.Cases)
	for key, expected := range expectedIntegers {
		if got := derived[key]; got != expected {
			t.Fatalf("derived[%s] = %d, want %d", key, got, expected)
		}
		if got := intValue(report.Aggregate[key]); got != derived[key] {
			t.Fatalf("aggregate[%s] = %d, independently derived %d", key, got, derived[key])
		}
	}
	if got := report.Aggregate["task_completion_rate"]; got != float64(derived["tasks_completed"])/float64(derived["tasks_started"]) {
		t.Fatalf("task_completion_rate = %v, want 1", got)
	}
	if got := report.Aggregate["tool_failure_recovery_rate"]; got != float64(derived["recovered_batches"])/float64(derived["failed_batches"]) {
		t.Fatalf("tool_failure_recovery_rate = %v, want 1", got)
	}
	if failures, ok := report.Aggregate["failures"].([]string); !ok || len(failures) != 0 {
		t.Fatalf("failures = %#v, want empty []string", report.Aggregate["failures"])
	}

	for _, result := range report.Cases {
		if !result.Passed {
			t.Fatalf("case %q failed: %s", result.Name, result.Failure)
		}
		events, _ := result.Details["trace_events"].([]string)
		if !containsEvalString(events, "model_request") {
			t.Fatalf("case %q trace lacks model_request: %v", result.Name, events)
		}
	}
	if got := countEvalString(report.Cases[0].Details["trace_events"].([]string), "tool_start"); got != 2 {
		t.Fatalf("cross-file trace tool_start = %d, want 2", got)
	}
	command, _ := report.Cases[1].Details["verification_command"].(string)
	if command != "/bin/sh test_calculator.sh" {
		t.Fatalf("failure-repair verification command = %q", command)
	}
}

func TestRunEvalCaseSuppressesGlobalToolOutput(t *testing.T) {
	original, err := syscall.Dup(int(os.Stdout.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		_ = syscall.Close(original)
		t.Fatal(err)
	}
	if err := duplicateFileDescriptor(int(writer.Fd()), int(os.Stdout.Fd())); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		_ = syscall.Close(original)
		t.Fatal(err)
	}
	restore := func() {
		_ = duplicateFileDescriptor(original, int(os.Stdout.Fd()))
		_ = syscall.Close(original)
		_ = writer.Close()
	}
	result := runEvalCase("stdout-isolation", func(_ string, _ *Metrics, trace *TraceLogger) (map[string]any, error) {
		fmt.Fprint(os.Stdout, "eval-stdout-sentinel")
		trace.Record("stdout_probe", Metadata{})
		return map[string]any{}, nil
	})
	restore()
	captured, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !result.Passed {
		t.Fatalf("isolated case failed: %s", result.Failure)
	}
	if strings.Contains(string(captured), "eval-stdout-sentinel") {
		t.Fatalf("evaluation tool output leaked to caller stdout: %q", captured)
	}
}

func TestEvalGateKnownBreaks(t *testing.T) {
	passingMetrics := Metrics{TasksStarted: 1, TasksCompleted: 1, ToolRounds: 1, FailedBatches: 1, RecoveredBatches: 1}
	tests := []struct {
		name       string
		cases      []EvalCaseResult
		thresholds EvalThresholds
		failure    string
	}{
		{name: "completion", cases: []EvalCaseResult{{Name: "broken", Metrics: (&Metrics{TasksStarted: 1}).ToMap()}}, thresholds: DefaultEvalThresholds(), failure: "task completion rate below minimum"},
		{name: "recovery", cases: []EvalCaseResult{{Name: "case", Passed: true, Metrics: passingMetrics.ToMap()}}, thresholds: EvalThresholds{MinCompletionRate: 1, MinRecoveryRate: 1.1, MaxToolRounds: 20}, failure: "tool failure recovery rate below minimum"},
		{name: "tool rounds", cases: []EvalCaseResult{{Name: "case", Passed: true, Metrics: passingMetrics.ToMap()}}, thresholds: EvalThresholds{MinCompletionRate: 1, MinRecoveryRate: 1, MaxToolRounds: 0}, failure: "tool rounds exceed maximum"},
		{name: "human intervention", cases: []EvalCaseResult{{Name: "case", Passed: true, Metrics: passingMetrics.ToMap(), HumanInterventionRequired: true}}, thresholds: DefaultEvalThresholds(), failure: "one or more cases require human intervention"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			report := buildEvalReport(test.cases, test.thresholds)
			if report.GatePassed || !containsEvalString(report.GateFailures, test.failure) {
				t.Fatalf("gate = %v, failures = %v; want %q", report.GatePassed, report.GateFailures, test.failure)
			}
		})
	}
}

func TestEvalToolResultKnownBreaks(t *testing.T) {
	success := SuccessResult("leaked secret", nil, nil)
	wrongType := FatalResult("tool_not_found", "missing", "", nil, nil)
	for _, test := range []struct {
		name   string
		result ToolResult
	}{
		{name: "leaked success", result: success},
		{name: "wrong error type", result: wrongType},
	} {
		t.Run(test.name, func(t *testing.T) {
			messages := evalResultMessages(t, "escape", test.result)
			if err := evalRequireToolFailure(messages, "escape", "sandbox_denied"); err == nil {
				t.Fatal("known-broken safety result passed the evaluation assertion")
			}
		})
	}
}

func TestFormatEvalTerminalReportIncludesFailure(t *testing.T) {
	report := buildEvalReport([]EvalCaseResult{{Name: "broken", Metrics: (&Metrics{TasksStarted: 1}).ToMap(), Failure: "boom", HumanInterventionRequired: true}}, DefaultEvalThresholds())
	formatted := FormatEvalTerminalReport(report)
	for _, expected := range []string{"nanocode offline agent evaluation", "FAIL broken", "failure: boom", "gate FAIL"} {
		if !strings.Contains(formatted, expected) {
			t.Fatalf("FormatEvalTerminalReport() lacks %q:\n%s", expected, formatted)
		}
	}
}

func TestRunEvalCLIJSONAndExitCodes(t *testing.T) {
	var successOut, successErr bytes.Buffer
	if code := RunEvalCLI(nil, &successOut, &successErr); code != 0 {
		t.Fatalf("success exit = %d, stderr = %q", code, successErr.String())
	}
	if !strings.Contains(successOut.String(), "gate PASS") {
		t.Fatalf("success output = %q", successOut.String())
	}

	path := filepath.Join(t.TempDir(), "report.json")
	var failedOut, failedErr bytes.Buffer
	code := RunEvalCLI([]string{"--json", path, "--max-tool-rounds", "0"}, &failedOut, &failedErr)
	if code != 1 || !strings.Contains(failedOut.String(), "gate FAIL") || failedErr.Len() != 0 {
		t.Fatalf("failed CLI exit/output = %d / %q / %q", code, failedOut.String(), failedErr.String())
	}
	encoded, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var report map[string]any
	if err := json.Unmarshal(encoded, &report); err != nil {
		t.Fatalf("report JSON: %v", err)
	}
	cases, _ := report["cases"].([]any)
	first, _ := cases[0].(map[string]any)
	if _, found := first["failure"]; !found {
		t.Fatal("stable JSON omitted failure field")
	}
	if _, found := first["details"]; !found {
		t.Fatal("stable JSON omitted details field")
	}

	var parseErr bytes.Buffer
	if code := RunEvalCLI([]string{"--max-tool-rounds", "bad"}, &bytes.Buffer{}, &parseErr); code != 2 {
		t.Fatalf("parse-error exit = %d, stderr = %q", code, parseErr.String())
	}
}

func evalResultMessages(t *testing.T, id string, result ToolResult) []map[string]any {
	t.Helper()
	block, err := result.ToMessageBlock(id)
	if err != nil {
		t.Fatal(err)
	}
	return []map[string]any{{"role": "user", "content": []map[string]any{block}}}
}

func containsEvalString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func countEvalString(values []string, target string) int {
	count := 0
	for _, value := range values {
		if value == target {
			count++
		}
	}
	return count
}

func deriveEvalAggregate(cases []EvalCaseResult) map[string]int {
	values := map[string]int{
		"tasks_started": 0, "tasks_completed": 0, "tool_rounds": 0,
		"tools_executed": 0, "tool_failures": 0, "failed_batches": 0,
		"recovered_batches": 0, "input_tokens": 0, "output_tokens": 0,
		"human_interventions": 0,
	}
	for _, result := range cases {
		for _, key := range []string{"tasks_started", "tasks_completed", "tool_rounds", "tools_executed", "tool_failures", "failed_batches", "recovered_batches", "input_tokens", "output_tokens"} {
			values[key] += intValue(result.Metrics[key])
		}
		if result.HumanInterventionRequired {
			values["human_interventions"]++
		}
	}
	return values
}
