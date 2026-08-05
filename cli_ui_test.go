package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

type cliTestProvider struct {
	model string
	usage UsageStats
}

func (provider cliTestProvider) Complete(context.Context, []map[string]any, string, []map[string]any, TextCallback) (map[string]any, error) {
	return map[string]any{}, nil
}

func (provider cliTestProvider) ModelName() string      { return provider.model }
func (provider cliTestProvider) UsageStats() UsageStats { return provider.usage }

func TestSeparatorAndRenderMarkdown(t *testing.T) {
	t.Setenv("COLUMNS", "5")
	if got, want := Separator(), Dim+"─────"+Reset; got != want {
		t.Fatalf("Separator() = %q, want %q", got, want)
	}
	tests := []struct {
		name string
		text string
		want string
	}{
		{name: "bold", text: "a **bold** value", want: "a " + Bold + "bold" + Reset + " value"},
		{name: "multiple", text: "**one** and **two**", want: Bold + "one" + Reset + " and " + Bold + "two" + Reset},
		{name: "unclosed", text: "a **value", want: "a **value"},
		{name: "multiline", text: "**one\ntwo**", want: "**one\ntwo**"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := RenderMarkdown(test.text); got != test.want {
				t.Fatalf("RenderMarkdown() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestPrintToolResultUsesInjectedWriter(t *testing.T) {
	var output bytes.Buffer
	PrintToolResult("READ_FILE", map[string]any{"path": strings.Repeat("界", 60)}, "first line\nsecond line", &output)
	wantHeader := "\n" + Green + "⏺ Read_file" + Reset + "(" + Dim + strings.Repeat("界", 50) + Reset + ")\n"
	if !strings.HasPrefix(output.String(), wantHeader) {
		t.Fatalf("PrintToolResult() output = %q", output.String())
	}
	if !strings.Contains(output.String(), Dim+"⎿  first line ... +1 lines"+Reset) {
		t.Fatalf("PrintToolResult() missing preview: %q", output.String())
	}
}

func TestPrintToolResultUsesPythonCompatiblePreview(t *testing.T) {
	var output bytes.Buffer
	PrintToolResultWithParams("demo", map[string]any{
		"later": "ignored",
		"first": []any{true, nil, map[string]any{"name": "O'Reilly"}},
	}, []Param{{Name: "first"}, {Name: "later"}}, "ok", &output)
	want := Green + "⏺ Demo" + Reset + "(" + Dim + "[True, None, {'name': 'O\\'Reilly'}]" + Reset + ")"
	if !strings.Contains(output.String(), want) {
		t.Fatalf("PrintToolResultWithParams() output = %q, want preview %q", output.String(), want)
	}
}

func TestPrintStatusUsesGoProviderAndMCPAPIs(t *testing.T) {
	var output bytes.Buffer
	cfg := NanocodeConfig{
		Providers: []string{"cursor", "codex"},
		Skills:    []NormalizedSkill{{ID: "one"}},
		Hooks:     []NormalizedHook{{Event: "pre_tool_use"}},
	}
	mcp := NewMCPManager(nil, nil, nil)
	mcp.clientOrder = []string{"first", "second"}
	provider := cliTestProvider{model: "test-model", usage: UsageStats{Requests: 2, InputTokens: 3, OutputTokens: 4}}
	metrics := &Metrics{APIRequests: 1, ToolRounds: 2}

	PrintStatus(cfg, mcp, []string{"broken"}, nil, provider, metrics, &output)
	text := output.String()
	for _, expected := range []string{
		Bold + "nanocode" + Reset,
		"test-model (Anthropic)",
		"providers: cursor, codex | skills: 1 | hooks: 1 | mcp: 2 | sandbox: off | os-isolation: none (disabled)",
		"usage: requests=2 input=3 output=4",
		"metrics: api=1/0 failed, tool_rounds=2",
		Red + "⏺ MCP broken" + Reset,
	} {
		if !strings.Contains(text, expected) {
			t.Fatalf("PrintStatus() output %q does not contain %q", text, expected)
		}
	}
}

func TestPrintStatusDetectsOpenRouter(t *testing.T) {
	var output bytes.Buffer
	provider := &MessagesAPIProvider{Model: "router-model", OpenRouter: true}
	PrintStatus(NanocodeConfig{}, nil, nil, nil, provider, nil, &output)
	if !strings.Contains(output.String(), "router-model (OpenRouter)") {
		t.Fatalf("PrintStatus() output = %q", output.String())
	}
}
