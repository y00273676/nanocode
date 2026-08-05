package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
)

func TestToolResultMessageContentPriority(t *testing.T) {
	result := SuccessResult(
		"summary",
		nil,
		[]ContentBlock{{"type": "text", "text": "detail"}},
	)
	content, err := result.ToMessageContent()
	if err != nil {
		t.Fatal(err)
	}
	blocks, ok := content.([]ContentBlock)
	if !ok || len(blocks) != 1 || blocks[0]["text"] != "detail" {
		t.Fatalf("message content = %#v", content)
	}
	text, err := result.ToModelText()
	if err != nil || text != "summary" {
		t.Fatalf("model text = %q, %v", text, err)
	}
}

func TestToolResultMessageBlockErrorPresence(t *testing.T) {
	tests := []struct {
		name      string
		result    ToolResult
		wantError bool
	}{
		{"success", SuccessResult("ok", nil, nil), false},
		{"failure", FatalResult("denied", "no", "", nil, nil), true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			block, err := test.result.ToMessageBlock("tool-1")
			if err != nil {
				t.Fatal(err)
			}
			_, present := block["is_error"]
			if present != test.wantError {
				t.Fatalf("is_error presence = %v, want %v", present, test.wantError)
			}
		})
	}
}

func TestToolResultModelTextMatchesPythonJSONFormatting(t *testing.T) {
	success := SuccessResult("output", Metadata{
		"os_isolation": "none (disabled)", "output_chars": 6, "truncated": false,
		"cancelled": false, "timed_out": false, "exit_code": 0,
	}, nil)
	text, err := success.ToModelText()
	if err != nil {
		t.Fatal(err)
	}
	wantSuccess := "output\n(metadata: {\"exit_code\": 0, \"timed_out\": false, \"cancelled\": false, \"truncated\": false, \"output_chars\": 6, \"os_isolation\": \"none (disabled)\"})"
	if text != wantSuccess {
		t.Fatalf("success model text = %q, want %q", text, wantSuccess)
	}

	failure := FatalResult("sandbox_denied", "denied", "retry", Metadata{"rolled_back": true}, nil)
	text, err = failure.ToModelText()
	if err != nil {
		t.Fatal(err)
	}
	wantFailure := `{"error": true, "retryable": false, "type": "sandbox_denied", "message": "denied", "suggestion": "retry", "metadata": {"rolled_back": true}}`
	if text != wantFailure {
		t.Fatalf("failure model text = %q, want %q", text, wantFailure)
	}
}

func TestMarshalPythonJSONUnicodeFloatsAndUnsupportedValues(t *testing.T) {
	encoded, err := marshalPythonJSON(Metadata{
		"separator": "a\u2028b\u2029c", "whole": 1.0, "nan": math.NaN(), "infinity": math.Inf(1),
	})
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, expected := range []string{"a\u2028b\u2029c", `"whole": 1.0`, `"nan": NaN`, `"infinity": Infinity`} {
		if !strings.Contains(text, expected) {
			t.Fatalf("Python JSON %q lacks %q", text, expected)
		}
	}
	if _, err := marshalPythonJSON(Metadata{"unsupported": struct{}{}}); err == nil {
		t.Fatal("struct metadata unexpectedly serialized")
	}
}

func TestPythonJSONTruthy(t *testing.T) {
	tests := []struct {
		name  string
		value any
		want  bool
	}{
		{name: "null", value: nil},
		{name: "false", value: false},
		{name: "true", value: true, want: true},
		{name: "zero", value: json.Number("-0.0")},
		{name: "positive number", value: json.Number("2"), want: true},
		{name: "negative number", value: float64(-2), want: true},
		{name: "nan", value: math.NaN(), want: true},
		{name: "empty string", value: ""},
		{name: "nonempty string", value: "false", want: true},
		{name: "empty list", value: []any{}},
		{name: "nonempty list", value: []any{nil}, want: true},
		{name: "empty object", value: map[string]any{}},
		{name: "nonempty object", value: map[string]any{"value": nil}, want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := pythonJSONTruthy(test.value); got != test.want {
				t.Fatalf("pythonJSONTruthy(%#v) = %t, want %t", test.value, got, test.want)
			}
		})
	}
}

func TestRetryExhaustedPreservesObservedCounts(t *testing.T) {
	for _, attempts := range []int{1, 5} {
		result := RetryExhaustedResult("down", attempts)
		text, err := result.ToModelText()
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(text), &payload); err != nil {
			t.Fatal(err)
		}
		if payload["retries"] != float64(3) {
			t.Fatalf("retries = %v", payload["retries"])
		}
		metadata := payload["metadata"].(map[string]any)
		if metadata["attempts"] != float64(attempts) {
			t.Fatalf("attempts = %v, want %d", metadata["attempts"], attempts)
		}
	}
}

func TestParseToolResultText(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantOK    bool
		wantType  ErrorType
		wantRetry bool
	}{
		{"empty", "", true, "", false},
		{"legacy", "error: old", false, "legacy_error", false},
		{"json", `{"error":true,"message":"bad"}`, false, "error", false},
		{"explicit empty fields", `{"error":true,"message":"","type":""}`, false, "", false},
		{"malformed types fail closed", `{"error":true,"retryable":"false"}`, false, "error", false},
		{"invalid json", `{bad`, true, "", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := ParseToolResultText(test.input)
			if got.OK != test.wantOK || got.ErrorType != test.wantType || got.Retryable != test.wantRetry {
				t.Fatalf("ParseToolResultText() = %#v", got)
			}
		})
	}
}

func TestParseToolResultTextPreservesExplicitEmptyFields(t *testing.T) {
	result := ParseToolResultText(`{"error":true,"message":"","type":""}`)
	if result.Content != "" || result.ErrorType != "" {
		t.Fatalf("explicit empty fields became content=%q type=%q", result.Content, result.ErrorType)
	}
}

func TestFormatToolErrorUsesWrappedTypes(t *testing.T) {
	fatal := fmt.Errorf("outer: %w", NewFatalError("bad", "permission", "ask"))
	result := FormatToolError(fatal)
	if result.ErrorType != "permission" || result.Content != "bad" || result.Suggestion != "ask" {
		t.Fatalf("fatal result = %#v", result)
	}

	retry := fmt.Errorf("outer: %w", NewRetryableError("down", "network", "", 0, false))
	result = FormatToolError(retry)
	if result.ErrorType != ErrorTypeRetryExhausted || result.Content != "down" {
		t.Fatalf("retry result = %#v", result)
	}

	var classified ClassifiedError
	if !errors.As(fatal, &classified) || classified.ToolErrorType() != "permission" {
		t.Fatalf("wrapped fatal did not expose classified error")
	}
}
