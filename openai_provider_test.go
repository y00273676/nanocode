package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestAnthropicToOpenAIMessages(t *testing.T) {
	messages := []map[string]any{
		{"role": "user", "content": "hello"},
		{"role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": "sure"},
			map[string]any{"type": "tool_use", "id": "call_1", "name": "bash", "input": map[string]any{"cmd": "ls"}},
		}},
		{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "call_1", "content": "file.go"},
			map[string]any{"type": "text", "text": "done?"},
		}},
	}
	result := anthropicToOpenAIMessages(messages, "you are helpful")
	if len(result) != 5 {
		t.Fatalf("len = %d, want 5: %#v", len(result), result)
	}
	if result[0]["role"] != "system" || result[0]["content"] != "you are helpful" {
		t.Fatalf("system message = %#v", result[0])
	}
	if result[1]["role"] != "user" || result[1]["content"] != "hello" {
		t.Fatalf("user text message = %#v", result[1])
	}
	asst := result[2]
	if asst["role"] != "assistant" || asst["content"] != "sure" {
		t.Fatalf("assistant message = %#v", asst)
	}
	calls, ok := asst["tool_calls"].([]map[string]any)
	if !ok || len(calls) != 1 {
		t.Fatalf("tool_calls = %#v", asst["tool_calls"])
	}
	if calls[0]["id"] != "call_1" || calls[0]["type"] != "function" {
		t.Fatalf("tool_call = %#v", calls[0])
	}
	function, _ := calls[0]["function"].(map[string]any)
	if function["name"] != "bash" || function["arguments"] != `{"cmd":"ls"}` {
		t.Fatalf("function = %#v", function)
	}
	tool := result[3]
	if tool["role"] != "tool" || tool["tool_call_id"] != "call_1" || tool["content"] != "file.go" {
		t.Fatalf("tool result message = %#v", tool)
	}
	if result[4]["role"] != "user" || result[4]["content"] != "done?" {
		t.Fatalf("trailing user text = %#v", result[4])
	}
}

func TestAnthropicToOpenAIMessagesDropsEmptySystem(t *testing.T) {
	messages := []map[string]any{{"role": "user", "content": "hi"}}
	result := anthropicToOpenAIMessages(messages, "  ")
	if len(result) != 1 || result[0]["role"] != "user" {
		t.Fatalf("empty system should be dropped: %#v", result)
	}
}

func TestStringifyToolResult(t *testing.T) {
	if got := stringifyToolResult("plain"); got != "plain" {
		t.Fatalf("string content = %q", got)
	}
	blocks := []any{map[string]any{"type": "text", "text": "a"}, map[string]any{"type": "text", "text": "b"}}
	if got := stringifyToolResult(blocks); got != "ab" {
		t.Fatalf("block content = %q", got)
	}
}

func TestAnthropicToOpenAITools(t *testing.T) {
	tools := []map[string]any{
		{"name": "bash", "description": "run", "input_schema": map[string]any{"type": "object"}},
	}
	result := anthropicToOpenAITools(tools)
	if len(result) != 1 {
		t.Fatalf("len = %d", len(result))
	}
	if result[0]["type"] != "function" {
		t.Fatalf("type = %#v", result[0]["type"])
	}
	function, _ := result[0]["function"].(map[string]any)
	if function["name"] != "bash" || function["description"] != "run" {
		t.Fatalf("function = %#v", function)
	}
	if function["parameters"] == nil {
		t.Fatal("parameters missing")
	}
	if anthropicToOpenAITools(nil) != nil || anthropicToOpenAITools([]map[string]any{}) != nil {
		t.Fatal("empty tools must return nil")
	}
}

func TestStopReasonFromOpenAI(t *testing.T) {
	cases := map[string]string{
		"stop":           "end_turn",
		"tool_calls":     "tool_use",
		"function_call":  "tool_use",
		"length":         "max_tokens",
		"content_filter": "content_filter",
		"":               "",
	}
	for input, want := range cases {
		if got := stopReasonFromOpenAI(input); got != want {
			t.Errorf("stopReasonFromOpenAI(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestOpenAIResponseToAnthropicText(t *testing.T) {
	response := map[string]any{
		"choices": []any{map[string]any{
			"message":       map[string]any{"content": "hi"},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{"prompt_tokens": 5.0, "completion_tokens": 3.0},
	}
	result := openAIResponseToAnthropic(response, "gpt-4o")
	content := result["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content len = %d", len(content))
	}
	block, _ := content[0].(map[string]any)
	if block["type"] != "text" || block["text"] != "hi" {
		t.Fatalf("text block = %#v", block)
	}
	if result["stop_reason"] != "end_turn" {
		t.Fatalf("stop_reason = %#v", result["stop_reason"])
	}
	if result["model"] != "gpt-4o" {
		t.Fatalf("model = %#v", result["model"])
	}
}

func TestOpenAIResponseToAnthropicToolCalls(t *testing.T) {
	response := map[string]any{
		"choices": []any{map[string]any{
			"message": map[string]any{"tool_calls": []any{map[string]any{
				"id":       "call_1",
				"function": map[string]any{"name": "bash", "arguments": `{"cmd":"ls"}`},
			}}},
			"finish_reason": "tool_calls",
		}},
	}
	result := openAIResponseToAnthropic(response, "gpt-4o")
	content := result["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content len = %d", len(content))
	}
	block, _ := content[0].(map[string]any)
	if block["type"] != "tool_use" || block["id"] != "call_1" || block["name"] != "bash" {
		t.Fatalf("tool_use block = %#v", block)
	}
	input, _ := block["input"].(map[string]any)
	if input["cmd"] != "ls" {
		t.Fatalf("input = %#v", input)
	}
	if result["stop_reason"] != "tool_use" {
		t.Fatalf("stop_reason = %#v", result["stop_reason"])
	}
}

func TestConsumeOpenAIStreamAssemblesTextAndToolUse(t *testing.T) {
	chunks := []string{
		`{"choices":[{"delta":{"content":"hel"}}]}`,
		`{"choices":[{"delta":{"content":"lo"}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"bash","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"cmd\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls\"}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"usage":{"prompt_tokens":2.0,"completion_tokens":5.0}}`,
		"[DONE]",
	}
	var builder strings.Builder
	for _, chunk := range chunks {
		builder.WriteString("data: " + chunk + "\n\n")
	}
	provider := NewOpenAIChatProvider("http://example.test", "key", "gpt-4o", time.Second)
	var texts []string
	result, err := provider.consumeOpenAIStream(context.Background(), strings.NewReader(builder.String()), func(s string) {
		texts = append(texts, s)
	})
	if err != nil {
		t.Fatalf("consumeOpenAIStream error: %v", err)
	}
	if joined := strings.Join(texts, ""); joined != "hello" {
		t.Fatalf("streamed text = %q, want hello", joined)
	}
	content := anySlice(result["content"])
	if len(content) != 2 {
		t.Fatalf("content blocks = %d, want 2: %#v", len(content), content)
	}
	textBlock, _ := content[0].(map[string]any)
	if textBlock["type"] != "text" || textBlock["text"] != "hello" {
		t.Fatalf("text block = %#v", textBlock)
	}
	toolBlock, _ := content[1].(map[string]any)
	if toolBlock["type"] != "tool_use" || toolBlock["id"] != "call_1" || toolBlock["name"] != "bash" {
		t.Fatalf("tool_use block = %#v", toolBlock)
	}
	input, _ := toolBlock["input"].(map[string]any)
	if input["cmd"] != "ls" {
		t.Fatalf("streamed tool input = %#v", input)
	}
	if result["stop_reason"] != "tool_use" {
		t.Fatalf("stop_reason = %#v", result["stop_reason"])
	}
	usage, _ := result["usage"].(map[string]any)
	if len(usage) == 0 {
		t.Fatal("stream usage was not merged")
	}
	// 结果必须能被 agent loop 的 validModelContent 接受。
	if _, err := validModelContent(result); err != nil {
		t.Fatalf("validModelContent rejected streamed result: %v", err)
	}
}

func TestMakeDefaultProviderPrefersOpenAI(t *testing.T) {
	t.Setenv("NANOCODE_CONFIG_FILE", "")
	t.Setenv("OPENAI_API_KEY", "sk-test")
	t.Setenv("OPENAI_API_URL", "https://example.test/v1/chat/completions")
	t.Setenv("OPENAI_MODEL", "gpt-test")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	provider, err := MakeDefaultProvider()
	if err != nil {
		t.Fatalf("MakeDefaultProvider error: %v", err)
	}
	if _, ok := provider.(*OpenAIChatProvider); !ok {
		t.Fatalf("provider = %T, want *OpenAIChatProvider", provider)
	}
}

func TestMakeDefaultProviderEnablesOpenAIByURLOnly(t *testing.T) {
	t.Setenv("NANOCODE_CONFIG_FILE", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_API_URL", "http://localhost:11434/v1/chat/completions")
	t.Setenv("OPENAI_MODEL", "llama3.2")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	provider, err := MakeDefaultProvider()
	if err != nil {
		t.Fatalf("MakeDefaultProvider error: %v", err)
	}
	if _, ok := provider.(*OpenAIChatProvider); !ok {
		t.Fatalf("provider = %T, want *OpenAIChatProvider for URL-only config", provider)
	}
}
