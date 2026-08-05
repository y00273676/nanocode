package main

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestEnabledProviders(t *testing.T) {
	tests := []struct {
		name       string
		configured bool
		value      string
		want       []string
	}{
		{name: "default", want: []string{"cursor", "claude", "codex"}},
		{name: "ordered and trimmed", configured: true, value: " codex, cursor ,,unknown ", want: []string{"codex", "cursor", "unknown"}},
		{name: "explicit empty disables all", configured: true, value: "", want: []string{}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.configured {
				t.Setenv("NANOCODE_PROVIDERS", test.value)
			} else {
				original, exists := os.LookupEnv("NANOCODE_PROVIDERS")
				if err := os.Unsetenv("NANOCODE_PROVIDERS"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if exists {
						_ = os.Setenv("NANOCODE_PROVIDERS", original)
					} else {
						_ = os.Unsetenv("NANOCODE_PROVIDERS")
					}
				})
			}
			if got := EnabledProviders(); !slices.Equal(got, test.want) {
				t.Fatalf("EnabledProviders() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestDefaultAdapterRegistryOrder(t *testing.T) {
	registry := DefaultAdapterRegistry()
	names := make([]string, 0, len(registry))
	for _, registration := range registry {
		names = append(names, registration.Name)
	}
	if want := []string{"cursor", "claude", "codex"}; !slices.Equal(names, want) {
		t.Fatalf("registry order = %v, want %v", names, want)
	}
}

func TestAdapterPaths(t *testing.T) {
	home := t.TempDir()
	project := t.TempDir()
	t.Setenv("HOME", home)

	tests := []struct {
		name          string
		adapter       ConfigAdapter
		wantSkillDirs []string
		wantHooks     []string
		wantMCP       []string
		flat          bool
	}{
		{
			name: "cursor", adapter: CursorAdapter{}, flat: true,
			wantSkillDirs: []string{filepath.Join(home, ".cursor", "skills"), filepath.Join(project, ".cursor", "skills")},
			wantHooks:     []string{filepath.Join(home, ".cursor", "hooks.json"), filepath.Join(project, ".cursor", "hooks.json")},
			wantMCP:       []string{filepath.Join(home, ".cursor", "mcp.json"), filepath.Join(project, ".cursor", "mcp.json")},
		},
		{
			name: "claude", adapter: ClaudeAdapter{},
			wantSkillDirs: []string{filepath.Join(home, ".claude", "skills"), filepath.Join(project, ".claude", "skills")},
			wantHooks:     []string{filepath.Join(home, ".claude", "settings.json"), filepath.Join(project, ".claude", "settings.json"), filepath.Join(project, "hooks", "hooks.json")},
			wantMCP:       []string{filepath.Join(home, ".claude", ".mcp.json"), filepath.Join(home, ".claude", "mcp.json"), filepath.Join(project, ".mcp.json")},
		},
		{
			name: "codex", adapter: CodexAdapter{},
			wantSkillDirs: []string{filepath.Join(home, ".agents", "skills"), filepath.Join(project, ".agents", "skills")},
			wantHooks:     []string{filepath.Join(home, ".codex", "hooks.json"), filepath.Join(project, ".codex", "hooks.json"), filepath.Join(project, "hooks", "hooks.json")},
			wantMCP:       []string{filepath.Join(home, ".codex", "mcp.json"), filepath.Join(project, ".codex", "mcp.json")},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dirs := test.adapter.SkillDirs(project)
			gotDirs := make([]string, 0, len(dirs))
			for _, dir := range dirs {
				gotDirs = append(gotDirs, dir.Path)
			}
			if !slices.Equal(gotDirs, test.wantSkillDirs) {
				t.Fatalf("SkillDirs() = %v, want %v", gotDirs, test.wantSkillDirs)
			}
			hooks := test.adapter.HooksConfigPaths(project)
			gotHooks := make([]string, 0, len(hooks))
			for _, hook := range hooks {
				gotHooks = append(gotHooks, hook.Path)
				if hook.CWD != project {
					t.Fatalf("hook cwd = %q, want %q", hook.CWD, project)
				}
			}
			if !slices.Equal(gotHooks, test.wantHooks) {
				t.Fatalf("HooksConfigPaths() = %v, want %v", gotHooks, test.wantHooks)
			}
			if got := test.adapter.MCPConfigPaths(project); !slices.Equal(got, test.wantMCP) {
				t.Fatalf("MCPConfigPaths() = %v, want %v", got, test.wantMCP)
			}
			if got := test.adapter.HooksFlat(); got != test.flat {
				t.Fatalf("HooksFlat() = %v, want %v", got, test.flat)
			}
		})
	}
}

func TestNormalizeEventName(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{input: "PreToolUse", want: "pre_tool_use"},
		{input: "post_tool_use_failure", want: "post_tool_use_failure"},
		{input: "PermissionRequest", want: "before_mcp"},
		{input: "Custom_Event", want: "custom_event"},
	}
	for _, test := range tests {
		t.Run(test.input, func(t *testing.T) {
			if got := NormalizeEventName(test.input); got != test.want {
				t.Fatalf("NormalizeEventName(%q) = %q, want %q", test.input, got, test.want)
			}
		})
	}
}

func TestMatcherMatches(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		value   string
		want    bool
	}{
		{name: "empty", value: "anything", want: true},
		{name: "case insensitive regex", pattern: `^read|write$`, value: "READ file", want: true},
		{name: "regex miss", pattern: `^bash$`, value: "shell bash", want: false},
		{name: "invalid regex fails closed", pattern: `[abc`, value: "prefix [ABC suffix", want: false},
		{name: "invalid regex fallback miss", pattern: `[abc`, value: "abc", want: false},
		{name: "unsupported python regex fails closed", pattern: `(?=read)read`, value: "read", want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := MatcherMatches(test.pattern, test.value); got != test.want {
				t.Fatalf("MatcherMatches(%q, %q) = %v, want %v", test.pattern, test.value, got, test.want)
			}
		})
	}
}

func TestDiscoverSkillsFixtures(t *testing.T) {
	root := t.TempDir()
	userSkills := filepath.Join(root, "user")
	projectSkills := filepath.Join(root, "project")
	skippedSkills := filepath.Join(root, "skills-cursor", "ignored")
	writeFixture(t, filepath.Join(userSkills, "same", "SKILL.md"), "---\nname: User Skill\n---\n# User description\n")
	writeFixture(t, filepath.Join(projectSkills, "same", "SKILL.md"), "---\nname: Project Skill\n---\n# Project description\n")
	writeFixture(t, filepath.Join(projectSkills, "fallback", "SKILL.md"), "# Fallback description\nbody\n")
	writeFixture(t, filepath.Join(skippedSkills, "SKILL.md"), "# ignored\n")

	adapter := fixtureAdapter{
		source: "cursor",
		skillDirs: []SkillDir{
			{Source: "cursor", Path: userSkills},
			{Source: "cursor", Path: projectSkills},
			{Source: "cursor", Path: filepath.Dir(skippedSkills)},
		},
		skip: []string{"skills-cursor"},
	}
	got := DiscoverSkills(adapter, root)
	if len(got) != 2 {
		t.Fatalf("DiscoverSkills() = %#v, want 2 skills", got)
	}
	if got[0].ID != "same" || got[0].Name != "User Skill" || got[0].Description != "User description" {
		t.Fatalf("first skill = %#v", got[0])
	}
	if got[1].ID != "fallback" || got[1].Name != "fallback" || got[1].Description != "Fallback description" {
		t.Fatalf("fallback skill = %#v", got[1])
	}
}

func TestLoadHooksFixtures(t *testing.T) {
	root := t.TempDir()
	flatPath := filepath.Join(root, "cursor-hooks.json")
	nestedPath := filepath.Join(root, "claude-hooks.json")
	writeFixture(t, flatPath, `{
  "hooks": {
    "PostToolUse": {"command":"post", "timeout":2, "failClosed":true},
    "PreToolUse": [
      {"command":"disabled", "enabled":false},
      {"command":"pre", "matcher":"Read"}
    ]
  }
}`)
	writeFixture(t, nestedPath, `{
  "hooks": {
    "PreToolUse": [
      {"matcher":"bash", "hooks":[
        {"type":"prompt", "command":"skip"},
        {"type":"command", "command":"parent-match"},
        {"command":"child-match", "matcher":"write", "fail_closed":1}
      ]},
      {"command":"direct"}
    ]
  }
}`)

	tests := []struct {
		name    string
		adapter fixtureAdapter
		want    []NormalizedHook
	}{
		{
			name:    "flat",
			adapter: fixtureAdapter{source: "cursor", flat: true, hookPaths: []HookConfigPath{{Path: flatPath, CWD: root}}},
			want: []NormalizedHook{
				{Event: "post_tool_use", Command: "post", Timeout: 2 * time.Second, FailClosed: true, Source: "cursor", CWD: root},
				{Event: "pre_tool_use", Command: "pre", Matcher: "Read", Source: "cursor", CWD: root},
			},
		},
		{
			name:    "nested",
			adapter: fixtureAdapter{source: "claude", hookPaths: []HookConfigPath{{Path: nestedPath, CWD: root}}},
			want: []NormalizedHook{
				{Event: "pre_tool_use", Command: "parent-match", Matcher: "bash", Source: "claude", CWD: root},
				{Event: "pre_tool_use", Command: "child-match", Matcher: "write", FailClosed: true, Source: "claude", CWD: root},
				{Event: "pre_tool_use", Command: "direct", Source: "claude", CWD: root},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := LoadHooks(test.adapter, root)
			if len(got) != len(test.want) {
				t.Fatalf("LoadHooks() = %#v, want %#v", got, test.want)
			}
			for index := range got {
				if got[index] != test.want[index] {
					t.Fatalf("LoadHooks()[%d] = %#v, want %#v", index, got[index], test.want[index])
				}
			}
		})
	}
}

func TestLoadMCPServersFixtures(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "mcp.json")
	writeFixture(t, path, `{
  "mcpServers": {
    "remote": {"url":"https://example.test/mcp", "headers":{"X-Count":2}, "timeout":1.5},
    "local": {"command":"serve", "args":["--stdio"], "env":{"DEBUG":true, "COUNT":3}, "timeout":0},
    "ignored": "invalid"
  }
}`)
	adapter := fixtureAdapter{source: "codex", mcpPaths: []string{path}}
	got := LoadMCPServers(adapter, root)
	if len(got) != 2 {
		t.Fatalf("LoadMCPServers() = %#v, want 2 servers", got)
	}
	if got[0].Name != "remote" || got[0].URL != "https://example.test/mcp" || got[0].Timeout != 1500*time.Millisecond || !maps.Equal(got[0].Headers, map[string]string{"X-Count": "2"}) {
		t.Fatalf("remote server = %#v", got[0])
	}
	if got[1].Name != "local" || got[1].Command != "serve" || !slices.Equal(got[1].Args, []string{"--stdio"}) || !maps.Equal(got[1].Env, map[string]string{"DEBUG": "True", "COUNT": "3"}) || got[1].Timeout != 30*time.Second {
		t.Fatalf("local server = %#v", got[1])
	}
}

func TestMCPInvalidArgsAndTrailingJSONFailClosed(t *testing.T) {
	if _, err := parseMCPServersJSON([]byte(`{"mcpServers":{"bad":{"args":[1,true,"x"]}}}`), "test"); err == nil {
		t.Fatal("non-string MCP args were accepted")
	}
	if _, err := parseMCPServersJSON([]byte(`{"mcpServers":{}} garbage`), "test"); err == nil {
		t.Fatal("trailing MCP config content was accepted")
	}
	if _, err := parseHooksJSON([]byte(`{"hooks":{}} garbage`), "test", t.TempDir(), true); err == nil {
		t.Fatal("trailing hook config content was accepted")
	}
}

func TestMergeKeepsFirstPositionAndLastValue(t *testing.T) {
	skills := mergeSkills([]NormalizedSkill{
		{ID: "one", Source: "cursor", Name: "old"},
		{ID: "two", Source: "cursor", Name: "two"},
		{ID: "one", Source: "cursor", Name: "new"},
		{ID: "one", Source: "claude", Name: "claude"},
	})
	if len(skills) != 3 || skills[0].Name != "new" || skills[1].ID != "two" || skills[2].Source != "claude" {
		t.Fatalf("mergeSkills() = %#v", skills)
	}
	servers := mergeMCPServers([]NormalizedMCPServer{
		{Name: "one", Source: "cursor"},
		{Name: "two", Source: "cursor"},
		{Name: "one", Source: "codex"},
	})
	if len(servers) != 2 || servers[0].Source != "codex" || servers[1].Name != "two" {
		t.Fatalf("mergeMCPServers() = %#v", servers)
	}
}

func TestLoadAllProviderOrderAndUnknownProvider(t *testing.T) {
	root := t.TempDir()
	firstMCP := filepath.Join(root, "first-mcp.json")
	secondMCP := filepath.Join(root, "second-mcp.json")
	firstHooks := filepath.Join(root, "first-hooks.json")
	secondHooks := filepath.Join(root, "second-hooks.json")
	writeFixture(t, firstMCP, `{"mcpServers":{"shared":{"command":"first"}}}`)
	writeFixture(t, secondMCP, `{"mcpServers":{"shared":{"command":"second"}}}`)
	writeFixture(t, firstHooks, `{"hooks":{"PreToolUse":{"command":"first"}}}`)
	writeFixture(t, secondHooks, `{"hooks":{"PreToolUse":{"command":"second"}}}`)
	t.Setenv("NANOCODE_PROVIDERS", "first,unknown,second")

	config := loadAllWithRegistry(root, []AdapterRegistration{
		{Name: "first", Adapter: fixtureAdapter{source: "first", flat: true, hookPaths: []HookConfigPath{{Path: firstHooks, CWD: root}}, mcpPaths: []string{firstMCP}}},
		{Name: "second", Adapter: fixtureAdapter{source: "second", flat: true, hookPaths: []HookConfigPath{{Path: secondHooks, CWD: root}}, mcpPaths: []string{secondMCP}}},
	})
	if !slices.Equal(config.Providers, []string{"first", "unknown", "second"}) {
		t.Fatalf("providers = %v", config.Providers)
	}
	if len(config.Hooks) != 2 || config.Hooks[0].Command != "first" || config.Hooks[1].Command != "second" {
		t.Fatalf("hooks = %#v", config.Hooks)
	}
	if len(config.MCPServers) != 1 || config.MCPServers[0].Command != "second" {
		t.Fatalf("mcp servers = %#v", config.MCPServers)
	}
}

type fixtureAdapter struct {
	source    string
	skillDirs []SkillDir
	hookPaths []HookConfigPath
	mcpPaths  []string
	skip      []string
	flat      bool
}

func (a fixtureAdapter) Source() string                           { return a.source }
func (a fixtureAdapter) SkillDirs(string) []SkillDir              { return a.skillDirs }
func (a fixtureAdapter) HooksConfigPaths(string) []HookConfigPath { return a.hookPaths }
func (a fixtureAdapter) MCPConfigPaths(string) []string           { return a.mcpPaths }
func (a fixtureAdapter) SkillSkipSubstrings() []string            { return a.skip }
func (a fixtureAdapter) HooksFlat() bool                          { return a.flat }

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
