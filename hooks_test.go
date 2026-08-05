package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestListHooksText(t *testing.T) {
	tests := []struct {
		name  string
		hooks []NormalizedHook
		want  string
	}{
		{name: "empty", want: "No hooks found."},
		{
			name: "details and defaults",
			hooks: []NormalizedHook{{
				Event: "pre_tool_use", Command: "check-tool", Matcher: "edit|write", Source: "claude",
			}},
			want: "  pre_tool_use [claude] — check-tool | matcher=edit|write\n    cwd=- timeout=30 fail_closed=false",
		},
		{
			name: "explicit scope and timeout",
			hooks: []NormalizedHook{{
				Event: "session_end", Command: "cleanup", Source: "cursor", CWD: "/work",
				Timeout: 1500 * time.Millisecond, FailClosed: true,
			}},
			want: "  session_end [cursor] — cleanup\n    cwd=/work timeout=1.5 fail_closed=true",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := ListHooksText(test.hooks); got != test.want {
				t.Fatalf("ListHooksText() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestHookMatcher(t *testing.T) {
	tests := []struct {
		name    string
		matcher string
		value   string
		want    bool
	}{
		{name: "empty matches", value: "read", want: true},
		{name: "regexp ignores case", matcher: "^(read|edit)$", value: "EDIT", want: true},
		{name: "regexp misses", matcher: "^read$", value: "reader", want: false},
		{name: "invalid regexp fails closed", matcher: "[read", value: "use [READ now", want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := MatcherMatches(test.matcher, test.value); got != test.want {
				t.Fatalf("MatcherMatches(%q, %q) = %t, want %t", test.matcher, test.value, got, test.want)
			}
		})
	}
}

func TestNormalizeHookResult(t *testing.T) {
	tests := []struct {
		name string
		text string
		key  string
		want any
	}{
		{name: "empty", text: " \n"},
		{name: "object", text: `{"permission":"allow"}`, key: "permission", want: "allow"},
		{name: "json string", text: `"hello"`, key: "agent_message", want: "hello"},
		{name: "json list", text: `[1,2]`, key: "agent_message", want: `[1, 2]`},
		{name: "plain text", text: "hello", key: "agent_message", want: "hello"},
		{name: "trailing json is text", text: `{} trailing`, key: "agent_message", want: `{} trailing`},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := normalizeHookResult(test.text)
			if test.key == "" {
				if got != nil {
					t.Fatalf("normalizeHookResult() = %#v, want nil", got)
				}
				return
			}
			if got[test.key] != test.want {
				t.Fatalf("normalizeHookResult()[%q] = %#v, want %#v", test.key, got[test.key], test.want)
			}
		})
	}
}

func TestHookTrustGate(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	hook := NormalizedHook{Event: "pre_tool_use", Command: "printf ran > " + shellQuote(marker)}
	runner := NewHookRunner([]NormalizedHook{hook}, t.TempDir(), nil)

	t.Run("disabled", func(t *testing.T) {
		t.Setenv("NANOCODE_TRUST_HOOKS", "0")
		runner.Run("pre_tool_use", map[string]any{"tool": "read"}, "read")
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("untrusted hook marker error = %v, want not exist", err)
		}
	})

	t.Run("enabled", func(t *testing.T) {
		t.Setenv("NANOCODE_TRUST_HOOKS", "1")
		runner.Run("pre_tool_use", map[string]any{"tool": "read"}, "read")
		content, err := os.ReadFile(marker)
		if err != nil {
			t.Fatalf("reading hook marker: %v", err)
		}
		if string(content) != "ran" {
			t.Fatalf("hook marker = %q, want ran", content)
		}
	})
}

func TestHookRunMatchingAndMerge(t *testing.T) {
	t.Setenv("NANOCODE_TRUST_HOOKS", "1")
	hooks := []NormalizedHook{
		{Event: "pre_tool_use", Matcher: "^read$", Command: `printf '{"agent_message":"first","one":1}'`},
		{Event: "pre_tool_use", Matcher: "read", Command: `printf '{"agent_message":"second","two":2}'`},
		{Event: "pre_tool_use", Matcher: "^edit$", Command: `printf '{"unexpected":true}'`},
		{Event: "post_tool_use", Command: `printf '{"unexpected":true}'`},
	}
	runner := NewHookRunner(hooks, t.TempDir(), nil)

	got := runner.Run("pre_tool_use", map[string]any{"tool": "read"}, "READ")
	if got["agent_message"] != "second" || got["one"].(json.Number).String() != "1" || got["two"].(json.Number).String() != "2" {
		t.Fatalf("Run() = %#v, want merged matching results", got)
	}
}

func TestHookPromptAndToolInputRewrites(t *testing.T) {
	t.Setenv("NANOCODE_TRUST_HOOKS", "1")
	tests := []struct {
		name       string
		hooks      []NormalizedHook
		prompt     string
		wantPrompt string
		wantDenial string
	}{
		{
			name:   "prompt rewritten",
			hooks:  []NormalizedHook{{Event: "user_prompt_submit", Command: `printf '{"updatedPrompt":"rewritten"}'`}},
			prompt: "original", wantPrompt: "rewritten",
		},
		{
			name:   "prompt denied",
			hooks:  []NormalizedHook{{Event: "user_prompt_submit", Command: `printf '{"permission":"deny","user_message":"blocked"}'`}},
			prompt: "original", wantPrompt: "original", wantDenial: "blocked",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := NewHookRunner(test.hooks, t.TempDir(), nil)
			prompt, denial := runner.BeforePrompt(test.prompt)
			if prompt != test.wantPrompt || denial != test.wantDenial {
				t.Fatalf("BeforePrompt() = (%q, %q), want (%q, %q)", prompt, denial, test.wantPrompt, test.wantDenial)
			}
		})
	}

	tool := Tool{
		Name:        "bash",
		BeforeHooks: []HookBinding{{Event: "before_shell", MatchArg: "cmd"}},
	}
	hooks := []NormalizedHook{
		{Event: "before_shell", Matcher: "echo hello", Command: `printf '{}'`},
		{Event: "pre_tool_use", Matcher: "bash", Command: `printf '{"updatedInput":{"cmd":"echo rewritten"}}'`},
	}
	runner := NewHookRunner(hooks, t.TempDir(), nil)
	got, denial := runner.BeforeTool(tool, map[string]any{"cmd": "echo hello"})
	if denial != "" || got["cmd"] != "echo rewritten" {
		t.Fatalf("BeforeTool() = (%#v, %q), want rewritten input", got, denial)
	}
}

func TestHookEmptyUpdatedInputFallsBackToInput(t *testing.T) {
	t.Setenv("NANOCODE_TRUST_HOOKS", "1")
	runner := NewHookRunner([]NormalizedHook{{
		Event:   "pre_tool_use",
		Command: `printf '{"updatedInput":{},"input":{"cmd":"safe"}}'`,
	}}, t.TempDir(), nil)
	got, denial := runner.BeforeTool(Tool{Name: "bash"}, map[string]any{"cmd": "unsafe"})
	if denial != "" || got["cmd"] != "safe" {
		t.Fatalf("BeforeTool() = (%#v, %q), want input fallback", got, denial)
	}
}

func TestHookUsesNonLoginShellWithoutIsolation(t *testing.T) {
	t.Setenv("NANOCODE_TRUST_HOOKS", "1")
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.WriteFile(filepath.Join(home, ".profile"), []byte("export NANOCODE_LOGIN_ONLY=loaded\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := NewHookRunner([]NormalizedHook{{Event: "probe", Command: `printf "${NANOCODE_LOGIN_ONLY-unset}"`}}, t.TempDir(), nil)
	if got := runner.Run("probe", nil, "")["agent_message"]; got != "unset" {
		t.Fatalf("plain hook loaded login profile: %q", got)
	}
}

func TestHookDenialAndFailClosed(t *testing.T) {
	t.Setenv("NANOCODE_TRUST_HOOKS", "1")
	tests := []struct {
		name       string
		hook       NormalizedHook
		wantDenied bool
		wantText   string
	}{
		{name: "exit two always denies", hook: NormalizedHook{Event: "pre", Command: `printf denied >&2; exit 2`}, wantDenied: true, wantText: "denied"},
		{name: "other exit is open", hook: NormalizedHook{Event: "pre", Command: `exit 3`}},
		{name: "other exit closes", hook: NormalizedHook{Event: "pre", Command: `exit 3`, FailClosed: true}, wantDenied: true, wantText: "hook exit 3"},
		{name: "timeout is open", hook: NormalizedHook{Event: "pre", Command: `while :; do :; done`, Timeout: 10 * time.Millisecond}},
		{name: "timeout closes", hook: NormalizedHook{Event: "pre", Command: `while :; do :; done`, Timeout: 10 * time.Millisecond, FailClosed: true}, wantDenied: true, wantText: "hook timed out"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := NewHookRunner([]NormalizedHook{test.hook}, t.TempDir(), nil)
			got := runner.Run("pre", nil, "")
			denied := got["permission"] == "deny"
			if denied != test.wantDenied {
				t.Fatalf("Run() = %#v, denied %t, want %t", got, denied, test.wantDenied)
			}
			if test.wantText != "" && !strings.Contains(got["agent_message"].(string), test.wantText) {
				t.Fatalf("agent_message = %q, want substring %q", got["agent_message"], test.wantText)
			}
		})
	}
}

func TestHookCancellationFailsClosed(t *testing.T) {
	t.Setenv("NANOCODE_TRUST_HOOKS", "1")
	token := NewCancellationToken(t.Context())
	token.Cancel()
	hook := NormalizedHook{Event: "pre", Command: `printf should-not-run`, FailClosed: true}
	runner := NewHookRunner([]NormalizedHook{hook}, t.TempDir(), nil, token)

	got := runner.Run("pre", nil, "")
	if got["permission"] != "deny" || got["agent_message"] != "context canceled" {
		t.Fatalf("Run() = %#v, want cancellation denial", got)
	}
}

func TestHookSandboxRouting(t *testing.T) {
	t.Setenv("NANOCODE_TRUST_HOOKS", "1")
	root := t.TempDir()
	strict, err := NewSandboxPolicy(SandboxPolicyConfig{
		Mode: SandboxModeStrict, WorkspaceRoot: root, NetworkMode: NetworkDeny, OSIsolation: "none",
	})
	if err != nil {
		t.Fatalf("NewSandboxPolicy(): %v", err)
	}
	tests := []struct {
		name       string
		failClosed bool
		wantDenied bool
	}{
		{name: "violation is open"},
		{name: "violation closes", failClosed: true, wantDenied: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			hook := NormalizedHook{Event: "pre", Command: "curl https://example.com", FailClosed: test.failClosed}
			got := NewHookRunner([]NormalizedHook{hook}, root, &strict).Run("pre", nil, "")
			if denied := got["permission"] == "deny"; denied != test.wantDenied {
				t.Fatalf("Run() = %#v, denied %t, want %t", got, denied, test.wantDenied)
			}
		})
	}

	unavailable, err := NewSandboxPolicy(SandboxPolicyConfig{
		Mode: SandboxModeWorkspace, WorkspaceRoot: root, OSIsolation: "missing-hook-fixture",
	})
	if err != nil {
		t.Fatalf("NewSandboxPolicy(): %v", err)
	}
	got := NewHookRunner([]NormalizedHook{{Event: "pre", Command: "true"}}, root, &unavailable).Run("pre", nil, "")
	if got["permission"] != "deny" || !strings.Contains(got["agent_message"].(string), "unavailable") {
		t.Fatalf("Run() = %#v, want unavailable isolation denial", got)
	}
}

func TestHookSandboxContextAndCWD(t *testing.T) {
	t.Setenv("NANOCODE_TRUST_HOOKS", "1")
	root := t.TempDir()
	child := filepath.Join(root, "child")
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatalf("creating hook cwd: %v", err)
	}
	policy, err := NewSandboxPolicy(SandboxPolicyConfig{
		Mode: SandboxModeWorkspace, WorkspaceRoot: root, OSIsolation: "none",
	})
	if err != nil {
		t.Fatalf("NewSandboxPolicy(): %v", err)
	}
	hooks := []NormalizedHook{
		{Event: "cwd", Command: "pwd", CWD: child},
		{Event: "env", Command: `printf "$NANOCODE_SANDBOX_ACTIVE"`},
	}
	runner := NewHookRunner(hooks, root, &policy)
	wantCWD, err := policy.ResolvePath(child, false)
	if err != nil {
		t.Fatalf("resolving expected hook cwd: %v", err)
	}
	if got := runner.Run("cwd", nil, "")["agent_message"]; got != wantCWD {
		t.Fatalf("cwd hook output = %q, want %q", got, wantCWD)
	}
	if got := runner.Run("env", nil, "")["agent_message"]; got != "1" {
		t.Fatalf("sandbox marker = %q, want 1", got)
	}
}

func TestHookAppliesFileSizeLimit(t *testing.T) {
	t.Setenv("NANOCODE_TRUST_HOOKS", "1")
	root := t.TempDir()
	policy, err := NewSandboxPolicy(SandboxPolicyConfig{
		Mode: SandboxModeWorkspace, WorkspaceRoot: root, OSIsolation: "none", MaxFileSizeBytes: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	hook := NormalizedHook{Event: "pre", Command: "printf 123456789 > limited.txt", FailClosed: true}
	got := NewHookRunner([]NormalizedHook{hook}, root, &policy).Run("pre", nil, "")
	if got["permission"] != "deny" {
		t.Fatalf("Run() = %#v, want resource-limited denial", got)
	}
	info, err := os.Stat(filepath.Join(root, "limited.txt"))
	if err != nil {
		t.Fatalf("stat limited output: %v", err)
	}
	if info.Size() > 4 {
		t.Fatalf("limited output size = %d, want at most 4", info.Size())
	}
}

func TestAfterToolRoutesDeclaredAndFailureEvents(t *testing.T) {
	t.Setenv("NANOCODE_TRUST_HOOKS", "1")
	path := filepath.Join(t.TempDir(), "events")
	appendEvent := func(event string) string {
		return "printf '" + event + "\\n' >> " + shellQuote(path)
	}
	hooks := []NormalizedHook{
		{Event: "post_tool_use", Command: appendEvent("post")},
		{Event: "after_edit", Command: appendEvent("declared")},
		{Event: "post_tool_use_failure", Command: appendEvent("failure")},
	}
	runner := NewHookRunner(hooks, t.TempDir(), nil)
	tool := Tool{Name: "edit", AfterHooks: []HookBinding{{Event: "after_edit"}}}
	runner.AfterTool(tool, map[string]any{"path": "a.txt"}, FatalResult("edit_failed", "boom", "", nil, nil))

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading hook events: %v", err)
	}
	if got, want := string(content), "post\ndeclared\nfailure\n"; got != want {
		t.Fatalf("hook events = %q, want %q", got, want)
	}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}
