package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuiltinToolBackendUsesToolAndRegisteredHandlers(t *testing.T) {
	backend := NewBuiltinToolBackend([]Tool{{
		Name: "saved", Handler: func(map[string]any) (ToolResult, error) {
			return SuccessResult("saved", nil, nil), nil
		},
	}})

	result, err := backend.Execute(t.Context(), Tool{Name: "saved", BackendKey: BackendBuiltin}, nil)
	if err != nil || result.Content != "saved" {
		t.Fatalf("saved handler = %#v, %v", result, err)
	}
	result, err = backend.Execute(t.Context(), Tool{Name: "direct", Handler: func(map[string]any) (ToolResult, error) {
		return SuccessResult("direct", nil, nil), nil
	}}, nil)
	if err != nil || result.Content != "direct" {
		t.Fatalf("direct handler = %#v, %v", result, err)
	}
	_, err = backend.Execute(t.Context(), Tool{Name: "missing", BackendKey: BackendBuiltin}, nil)
	var fatal *FatalError
	if !errors.As(err, &fatal) {
		t.Fatalf("missing handler error = %v, want FatalError", err)
	}
}

func TestSkillToolBackend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "SKILL.md")
	if err := os.WriteFile(path, []byte("# skill\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	backend := NewSkillToolBackend([]NormalizedSkill{
		{ID: "go", Name: "Go", Source: "codex", Path: path},
		{ID: "golang", Name: "Golang", Source: "claude", Path: path},
	})
	listed, err := backend.Execute(t.Context(), Tool{Name: "list_skills", BackendKey: BackendSkill}, nil)
	if err != nil || !strings.Contains(listed.Content, "go | Go") {
		t.Fatalf("list = %#v, %v", listed, err)
	}
	loaded, err := backend.Execute(t.Context(), Tool{Name: "load_skill", BackendKey: BackendSkill}, map[string]any{"skill": "go"})
	if err != nil || loaded.Content != "# skill\n" {
		t.Fatalf("load = %#v, %v", loaded, err)
	}
	_, err = backend.Execute(t.Context(), Tool{Name: "load_skill", BackendKey: BackendSkill}, map[string]any{"skill": "missing"})
	var fatal *FatalError
	if !errors.As(err, &fatal) || fatal.Cause == nil || fatal.Cause.ToolErrorType() != ErrorType("skill_not_found") {
		t.Fatalf("missing skill = %v", err)
	}
	_, err = backend.Execute(t.Context(), Tool{Name: "load_skill", BackendKey: BackendSkill}, map[string]any{"skill": "go"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = backend.Execute(t.Context(), Tool{Name: "unknown", BackendKey: BackendSkill}, nil)
	if !errors.As(err, &fatal) {
		t.Fatalf("unknown tool = %v", err)
	}
}

type backendMCPFake struct {
	name string
	args map[string]any
}

func (fake *backendMCPFake) CallResult(_ context.Context, name string, args map[string]any) (ToolResult, error) {
	fake.name, fake.args = name, cloneAnyMap(args)
	return SuccessResult("mcp", nil, nil), nil
}

func TestMCPToolBackendDelegatesAndFailsClosed(t *testing.T) {
	fake := &backendMCPFake{}
	backend := NewMCPToolBackend(fake)
	result, err := backend.Execute(t.Context(), Tool{Name: "mcp__x__read", BackendKey: BackendMCP}, map[string]any{"path": "a"})
	if err != nil || result.Content != "mcp" || fake.name != "mcp__x__read" || fake.args["path"] != "a" {
		t.Fatalf("MCP execute = %#v, %v, %#v", result, err, fake)
	}
	_, err = NewMCPToolBackend(nil).Execute(t.Context(), Tool{BackendKey: BackendMCP}, nil)
	var fatal *FatalError
	if !errors.As(err, &fatal) {
		t.Fatalf("nil MCP executor = %v", err)
	}
}
