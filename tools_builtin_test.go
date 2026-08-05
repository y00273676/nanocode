package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBuiltinToolDefinitions(t *testing.T) {
	tools := MakeBuiltinTools(NewSnapshotStore(), nil, nil)
	wantNames := []string{"read", "write", "edit", "glob", "grep", "bash", "undo", "diff", "patch"}
	if len(tools) != len(wantNames) {
		t.Fatalf("tool count = %d, want %d", len(tools), len(wantNames))
	}
	for index, want := range wantNames {
		if tools[index].Name != want {
			t.Fatalf("tool %d = %q, want %q", index, tools[index].Name, want)
		}
		if tools[index].BackendKey != BackendBuiltin || tools[index].Handler == nil {
			t.Fatalf("tool %q backend/handler = %q/%v", want, tools[index].BackendKey, tools[index].Handler != nil)
		}
	}

	tests := []struct {
		name         string
		parallel     bool
		readArgs     []string
		writeArgs    []string
		beforeEvent  string
		afterEvent   string
		matchLiteral string
		matchArg     string
	}{
		{"read", true, []string{"path"}, nil, "before_read", "", "Read", ""},
		{"write", false, nil, []string{"path"}, "before_read", "after_edit", "Read", ""},
		{"edit", false, []string{"path"}, []string{"path"}, "before_read", "after_edit", "Read", ""},
		{"glob", true, []string{"path"}, nil, "", "", "", ""},
		{"grep", true, []string{"path"}, nil, "", "", "", ""},
		{"bash", false, nil, nil, "before_shell", "after_shell", "", "cmd"},
		{"undo", false, nil, nil, "", "", "", ""},
		{"diff", true, []string{"path"}, nil, "", "", "", ""},
		{"patch", false, []string{"path"}, []string{"path"}, "before_read", "after_edit", "Read", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tool := builtinTool(t, tools, test.name)
			if tool.ParallelSafe != test.parallel || strings.Join(tool.SideEffects.ReadArgs, ",") != strings.Join(test.readArgs, ",") || strings.Join(tool.SideEffects.WriteArgs, ",") != strings.Join(test.writeArgs, ",") {
				t.Fatalf("tool metadata = %#v", tool)
			}
			if test.beforeEvent != "" {
				binding := tool.BeforeHooks[0]
				if binding.Event != test.beforeEvent || binding.MatchLiteral != test.matchLiteral || binding.MatchArg != test.matchArg {
					t.Fatalf("before hook = %#v", binding)
				}
			}
			if test.afterEvent != "" && tool.AfterHooks[0].Event != test.afterEvent {
				t.Fatalf("after hook = %#v", tool.AfterHooks[0])
			}
		})
	}
}

func TestBuiltinSchemasAndDefaults(t *testing.T) {
	tools := MakeBuiltinTools(NewSnapshotStore(), nil, nil)
	tests := []struct {
		name         string
		args         map[string]any
		defaultName  string
		defaultValue any
	}{
		{"read", map[string]any{"path": "a"}, "offset", 0},
		{"edit", map[string]any{"path": "a", "old": "a", "new": "b"}, "all", false},
		{"glob", map[string]any{"pat": "*"}, "path", "."},
		{"grep", map[string]any{"pat": "x"}, "path", "."},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tool := builtinTool(t, tools, test.name)
			validated, err := tool.ValidateArgs(test.args)
			if err != nil {
				t.Fatal(err)
			}
			if validated[test.defaultName] != test.defaultValue {
				t.Fatalf("default %s = %#v, want %#v", test.defaultName, validated[test.defaultName], test.defaultValue)
			}
			properties := tool.Schema()["input_schema"].(map[string]any)["properties"].(map[string]any)
			if _, present := properties[test.defaultName].(map[string]any)["default"]; present {
				t.Fatalf("default leaked into schema for %s", test.defaultName)
			}
		})
	}
}

func TestBuiltinReadPythonSliceAndLineNumbers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lines.txt")
	if err := SafeWrite(path, "one\ntwo\nthree\n"); err != nil {
		t.Fatal(err)
	}
	read := builtinTool(t, MakeBuiltinTools(NewSnapshotStore(), nil, nil), "read")
	tests := []struct {
		name   string
		args   map[string]any
		output string
	}{
		{"range", map[string]any{"path": path, "offset": json.Number("1"), "limit": json.Number("2")}, "   2| two\n   3| three\n"},
		{"negative follows Python slice", map[string]any{"path": path, "offset": json.Number("-2"), "limit": json.Number("1")}, "  -1| two\n"},
		{"negative omitted limit", map[string]any{"path": path, "offset": json.Number("-1")}, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := invokeBuiltin(t, read, test.args)
			if !result.OK || result.Content != test.output {
				t.Fatalf("read result = %#v, want %q", result, test.output)
			}
		})
	}
}

func TestBuiltinWriteEditPatchDiffAndUndo(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "demo.txt")
	if err := SafeWrite(path, "before before\n"); err != nil {
		t.Fatal(err)
	}
	store := NewSnapshotStore()
	tools := MakeBuiltinTools(store, nil, nil)

	store.BeginBatch()
	ambiguous := invokeBuiltin(t, builtinTool(t, tools, "edit"), map[string]any{"path": path, "old": "before", "new": "after"})
	if ambiguous.OK || ambiguous.ErrorType != "edit_failed" || !strings.Contains(ambiguous.Content, "appears 2 times") {
		t.Fatalf("ambiguous edit = %#v", ambiguous)
	}
	edited := invokeBuiltin(t, builtinTool(t, tools, "edit"), map[string]any{"path": path, "old": "before", "new": "after", "all": true})
	if !edited.OK {
		t.Fatalf("edit = %#v", edited)
	}
	store.CommitBatch()

	diff := invokeBuiltin(t, builtinTool(t, tools, "diff"), map[string]any{"path": path})
	if !diff.OK || !strings.Contains(diff.Content, "-before before") || !strings.Contains(diff.Content, "+after after") {
		t.Fatalf("diff = %#v", diff)
	}

	store.BeginBatch()
	patched := invokeBuiltin(t, builtinTool(t, tools, "patch"), map[string]any{
		"path":  path,
		"hunks": "@@ -1,1 +1,1 @@\n-after after\n+patched\n",
	})
	if !patched.OK {
		t.Fatalf("patch = %#v", patched)
	}
	store.CommitBatch()
	if content, err := SafeRead(path); err != nil || content != "patched\n" {
		t.Fatalf("patched content = %q, %v", content, err)
	}
	undone := invokeBuiltin(t, builtinTool(t, tools, "undo"), map[string]any{})
	if !undone.OK {
		t.Fatalf("undo = %#v", undone)
	}
	if content, err := SafeRead(path); err != nil || content != "after after\n" {
		t.Fatalf("undo content = %q, %v", content, err)
	}

	newPath := filepath.Join(root, "new.txt")
	written := invokeBuiltin(t, builtinTool(t, tools, "write"), map[string]any{"path": newPath, "content": "new"})
	if !written.OK {
		t.Fatalf("write = %#v", written)
	}
}

func TestBuiltinMutationStopsWhenSnapshotFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "demo.txt")
	if err := SafeWrite(path, "before"); err != nil {
		t.Fatal(err)
	}
	wantErr := errors.New("snapshot unavailable")
	recorder := &failingSnapshotRecorder{err: wantErr}
	write := builtinTool(t, MakeBuiltinTools(recorder, nil, nil), "write")
	validated, err := write.ValidateArgs(map[string]any{"path": path, "content": "after"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = write.Invoke(validated)
	if !errors.Is(err, wantErr) {
		t.Fatalf("write error = %v, want snapshot error", err)
	}
	if content, err := SafeRead(path); err != nil || content != "before" {
		t.Fatalf("content after failed snapshot = %q, %v", content, err)
	}
}

func TestBuiltinGlobRecursiveAndGrepLimit(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SafeWrite(filepath.Join(root, "top.txt"), "match   \n"); err != nil {
		t.Fatal(err)
	}
	var lines strings.Builder
	for range 60 {
		lines.WriteString("match\n")
	}
	if err := SafeWrite(filepath.Join(nested, "deep.txt"), lines.String()); err != nil {
		t.Fatal(err)
	}
	tools := MakeBuiltinTools(NewSnapshotStore(), nil, nil)
	globbed := invokeBuiltin(t, builtinTool(t, tools, "glob"), map[string]any{"path": root, "pat": "**/*.txt"})
	if !globbed.OK || !strings.Contains(globbed.Content, "top.txt") || !strings.Contains(globbed.Content, "deep.txt") {
		t.Fatalf("glob = %#v", globbed)
	}
	grepped := invokeBuiltin(t, builtinTool(t, tools, "grep"), map[string]any{"path": root, "pat": "match"})
	if !grepped.OK {
		t.Fatalf("grep = %#v", grepped)
	}
	hits := strings.Split(grepped.Content, "\n")
	if len(hits) != 50 {
		t.Fatalf("grep hits = %d, want 50", len(hits))
	}
	for _, hit := range hits {
		if strings.HasSuffix(hit, " ") {
			t.Fatalf("grep did not rstrip hit %q", hit)
		}
	}
}

func TestBuiltinReadRejectsInvalidUTF8AndGrepSkipsIt(t *testing.T) {
	root := t.TempDir()
	invalid := filepath.Join(root, "invalid.txt")
	if err := os.WriteFile(invalid, []byte{'m', 'a', 't', 'c', 'h', 0xff}, 0o600); err != nil {
		t.Fatal(err)
	}
	valid := filepath.Join(root, "valid.txt")
	if err := SafeWrite(valid, "match\n"); err != nil {
		t.Fatal(err)
	}
	registry, err := MakeRegistry(RegistryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	read := registry.RunResult("read", map[string]any{"path": invalid})
	if read.OK || read.ErrorType != ErrorTypeInternal || !strings.Contains(read.Content, "invalid UTF-8") {
		t.Fatalf("invalid UTF-8 read = %#v", read)
	}
	grep := registry.RunResult("grep", map[string]any{"path": root, "pat": "match"})
	if !grep.OK || grep.Content != valid+":1:match" {
		t.Fatalf("grep with invalid UTF-8 peer = %#v", grep)
	}
}

func TestBuiltinGlobMatchesHiddenNamesPerPatternSegment(t *testing.T) {
	root := t.TempDir()
	visible := filepath.Join(root, "visible")
	hidden := filepath.Join(root, ".hidden")
	for _, directory := range []string{visible, hidden} {
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{
		filepath.Join(root, ".top"),
		filepath.Join(visible, ".inner"),
		filepath.Join(hidden, ".nested"),
		filepath.Join(hidden, "shown"),
	} {
		if err := SafeWrite(path, path); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		pattern string
		want    []string
	}{
		{"*", []string{visible}},
		{"*/.inner", []string{filepath.Join(visible, ".inner")}},
		{".hidden/*", []string{filepath.Join(hidden, "shown")}},
		{".hidden/.*", []string{filepath.Join(hidden, ".nested")}},
	}
	for _, test := range tests {
		t.Run(test.pattern, func(t *testing.T) {
			matches, err := builtinRecursiveGlob(filepath.Join(root, test.pattern), nil)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(matches)
			slices.Sort(test.want)
			if !slices.Equal(matches, test.want) {
				t.Fatalf("glob %q = %#v, want %#v", test.pattern, matches, test.want)
			}
		})
	}
}

func TestBuiltinRecursiveGlobFollowsDirectorySymlinksWithoutCycles(t *testing.T) {
	root := t.TempDir()
	realDirectory := filepath.Join(root, "real")
	if err := os.Mkdir(realDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(realDirectory, "nested.txt")
	if err := SafeWrite(file, "nested"); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(realDirectory, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(root, filepath.Join(realDirectory, "back")); err != nil {
		t.Skipf("symlink cycles unavailable: %v", err)
	}

	matches, err := builtinRecursiveGlob(filepath.Join(root, "**", "*.txt"), nil)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(matches)
	want := []string{filepath.Join(link, "nested.txt"), file}
	slices.Sort(want)
	if !slices.Equal(matches, want) {
		t.Fatalf("symlink glob = %#v, want %#v", matches, want)
	}
}

func TestBuiltinRecursiveGlobDoesNotScanSandboxEscapingDirectorySymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := SafeWrite(secret, "secret"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	policy, err := NewSandboxPolicy(SandboxPolicyConfig{Mode: SandboxModeWorkspace, WorkspaceRoot: root, OSIsolation: "none"})
	if err != nil {
		t.Fatal(err)
	}
	glob := builtinTool(t, MakeBuiltinTools(NewSnapshotStore(), &policy, nil), "glob")
	result := invokeBuiltin(t, glob, map[string]any{"path": ".", "pat": "**/*.txt"})
	if !result.OK || result.Content != "none" {
		t.Fatalf("sandbox recursive glob = %#v", result)
	}
}

func TestBuiltinRecursiveGlobTrailingSeparatorMatchesDirectoriesAndRoot(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	deeper := filepath.Join(nested, "deeper")
	if err := os.MkdirAll(deeper, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SafeWrite(filepath.Join(root, "file.txt"), "file"); err != nil {
		t.Fatal(err)
	}
	pattern := filepath.Join(root, "**") + string(filepath.Separator)
	matches, err := builtinRecursiveGlob(pattern, nil)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(matches)
	want := []string{
		root + string(filepath.Separator),
		nested + string(filepath.Separator),
		deeper + string(filepath.Separator),
	}
	slices.Sort(want)
	if !slices.Equal(matches, want) {
		t.Fatalf("directory-only glob = %#v, want %#v", matches, want)
	}
}

func TestBuiltinGrepRejectsUnsupportedPythonRegexStably(t *testing.T) {
	registry, err := MakeRegistry(RegistryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tests := []string{"(?<=foo)bar", `(a)\1`, "foo(?=bar)"}
	for _, pattern := range tests {
		t.Run(pattern, func(t *testing.T) {
			result := registry.RunResult("grep", map[string]any{"path": t.TempDir(), "pat": pattern})
			if result.OK || result.ErrorType != ErrorType("unsupported_regex") || result.Suggestion != "Use an RE2-compatible regular expression" {
				t.Fatalf("grep result = %#v", result)
			}
		})
	}
}

func TestBuiltinSandboxHidesEscapingGlobSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "secret.txt")
	if err := SafeWrite(target, "secret"); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "escape.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	policy, err := NewSandboxPolicy(SandboxPolicyConfig{Mode: SandboxModeWorkspace, WorkspaceRoot: root, OSIsolation: "none"})
	if err != nil {
		t.Fatal(err)
	}
	glob := builtinTool(t, MakeBuiltinTools(NewSnapshotStore(), &policy, nil), "glob")
	result := invokeBuiltin(t, glob, map[string]any{"path": ".", "pat": "*.txt"})
	if !result.OK || result.Content != "none" {
		t.Fatalf("sandbox glob = %#v", result)
	}
}

func TestBuiltinBashResults(t *testing.T) {
	root := t.TempDir()
	policy, err := NewSandboxPolicy(SandboxPolicyConfig{
		Mode: SandboxModeWorkspace, WorkspaceRoot: root, OSIsolation: "none",
		CommandTimeout: time.Second, MaxOutputChars: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	bash := builtinTool(t, MakeBuiltinTools(NewSnapshotStore(), &policy, nil), "bash")
	tests := []struct {
		name      string
		command   string
		wantOK    bool
		wantType  ErrorType
		wantText  string
		truncated bool
	}{
		{"success with rune truncation", "printf '你好世界'", true, "", "你好世", true},
		{"nonzero", "printf err; exit 7", false, "command_failed", "exit code 7", false},
		{"empty", "true", true, "", "(empty)", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := invokeBuiltin(t, bash, map[string]any{"cmd": test.command})
			if result.OK != test.wantOK || result.ErrorType != test.wantType || !strings.Contains(result.Content, test.wantText) || result.Metadata["truncated"] != test.truncated {
				t.Fatalf("bash result = %#v", result)
			}
			if result.Metadata["output_chars"] != len([]rune(result.Content)) {
				t.Fatalf("output_chars = %#v, content chars = %d", result.Metadata["output_chars"], len([]rune(result.Content)))
			}
		})
	}
}

func TestBuiltinBashAppliesFileSizeLimit(t *testing.T) {
	root := t.TempDir()
	policy, err := NewSandboxPolicy(SandboxPolicyConfig{
		Mode: SandboxModeWorkspace, WorkspaceRoot: root, OSIsolation: "none",
		CommandTimeout: time.Second, MaxOutputChars: 100, MaxFileSizeBytes: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	bash := builtinTool(t, MakeBuiltinTools(NewSnapshotStore(), &policy, nil), "bash")
	result := invokeBuiltin(t, bash, map[string]any{"cmd": "printf 123456789 > limited.txt"})
	if result.OK || result.ErrorType != "command_failed" {
		t.Fatalf("bash result = %#v, want resource-limited failure", result)
	}
	info, err := os.Stat(filepath.Join(root, "limited.txt"))
	if err != nil {
		t.Fatalf("stat limited output: %v", err)
	}
	if info.Size() > 4 {
		t.Fatalf("limited output size = %d, want at most 4", info.Size())
	}
}

func TestBuiltinBashTimeoutAndPreCancellation(t *testing.T) {
	root := t.TempDir()
	policy, err := NewSandboxPolicy(SandboxPolicyConfig{
		Mode: SandboxModeWorkspace, WorkspaceRoot: root, OSIsolation: "none",
		CommandTimeout: 20 * time.Millisecond, MaxOutputChars: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	bash := builtinTool(t, MakeBuiltinTools(NewSnapshotStore(), &policy, nil), "bash")
	started := time.Now()
	timedOut := invokeBuiltin(t, bash, map[string]any{"cmd": "sleep 5"})
	if timedOut.ErrorType != "command_timeout" || !strings.Contains(timedOut.Content, "timed out after 0.02s") || time.Since(started) > time.Second {
		t.Fatalf("timeout result = %#v, elapsed = %s", timedOut, time.Since(started))
	}

	token := NewCancellationToken()
	token.Cancel()
	cancelledBash := builtinTool(t, MakeBuiltinTools(NewSnapshotStore(), &policy, token), "bash")
	cancelled := invokeBuiltin(t, cancelledBash, map[string]any{"cmd": "sleep 5"})
	if cancelled.ErrorType != "cancelled" || cancelled.Suggestion != "Start a new task when ready." || cancelled.Metadata["cancelled"] != true {
		t.Fatalf("cancelled result = %#v", cancelled)
	}
}

func builtinTool(t *testing.T, tools []Tool, name string) Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("tool %q not found", name)
	return Tool{}
}

func invokeBuiltin(t *testing.T, tool Tool, args map[string]any) ToolResult {
	t.Helper()
	validated, err := tool.ValidateArgs(args)
	if err != nil {
		t.Fatal(err)
	}
	result, err := tool.Invoke(validated)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

type failingSnapshotRecorder struct{ err error }

func (*failingSnapshotRecorder) BeginBatch()                     {}
func (*failingSnapshotRecorder) CommitBatch()                    {}
func (*failingSnapshotRecorder) DiscardBatch()                   {}
func (*failingSnapshotRecorder) RollbackBatch() error            { return nil }
func (r *failingSnapshotRecorder) RecordFile(string) error       { return r.err }
func (*failingSnapshotRecorder) RecordBash(string)               {}
func (*failingSnapshotRecorder) Undo() ToolResult                { return SuccessResult("ok", nil, nil) }
func (*failingSnapshotRecorder) Diff(string) ToolResult          { return SuccessResult("", nil, nil) }
func (*failingSnapshotRecorder) Baseline(string) (*string, bool) { return nil, false }
func (*failingSnapshotRecorder) Clear()                          {}
