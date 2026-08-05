package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	BashTimeout        = 30 * time.Second
	MaxBashOutputChars = 100_000
)

// MakeBuiltinTools 根据注入的快照、沙箱和取消状态构建内置工具。
func MakeBuiltinTools(store SnapshotRecorder, sandbox *SandboxPolicy, cancellation *CancellationToken) []Tool {
	sandboxEnabled := sandbox != nil && sandbox.Enabled()
	resolvePath := func(path string, write bool) (string, error) {
		if !sandboxEnabled {
			return path, nil
		}
		return sandbox.ResolvePath(path, write)
	}
	resolvePattern := func(base, pattern string) (string, error) {
		directoryOnly := builtinGlobDirectoryOnly(pattern)
		var resolved string
		var err error
		if !sandboxEnabled {
			resolved = filepath.Join(base, pattern)
		} else {
			resolved, err = sandbox.ResolveGlobPattern(base, pattern)
		}
		if err != nil {
			return "", err
		}
		if directoryOnly && !strings.HasSuffix(resolved, string(filepath.Separator)) {
			resolved += string(filepath.Separator)
		}
		return resolved, nil
	}
	allowedMatches := func(paths []string) ([]string, error) {
		if !sandboxEnabled {
			return paths, nil
		}
		result := make([]string, 0, len(paths))
		for _, path := range paths {
			directoryOnly := builtinGlobDirectoryOnly(path)
			resolved, err := sandbox.ResolvePath(path, false)
			if err == nil {
				if directoryOnly && !strings.HasSuffix(resolved, string(filepath.Separator)) {
					resolved += string(filepath.Separator)
				}
				result = append(result, resolved)
				continue
			}
			var violation *SandboxViolation
			if errors.As(err, &violation) {
				continue
			}
			return nil, err
		}
		return result, nil
	}

	readHandler := func(args map[string]any) (ToolResult, error) {
		path, err := resolvePath(builtinStringArg(args, "path"), false)
		if err != nil {
			return ToolResult{}, err
		}
		lines, err := SafeReadLines(path)
		if err != nil {
			return ToolResult{}, err
		}
		offset := builtinIntegerArg(args, "offset", 0)
		limit := builtinIntegerArg(args, "limit", len(lines))
		start, end := builtinPythonSliceBounds(len(lines), offset, offset+limit)
		var output strings.Builder
		for index, line := range lines[start:end] {
			fmt.Fprintf(&output, "%4d| %s", offset+index+1, line)
		}
		return SuccessResult(output.String(), nil, nil), nil
	}

	writeHandler := func(args map[string]any) (ToolResult, error) {
		path, err := resolvePath(builtinStringArg(args, "path"), true)
		if err != nil {
			return ToolResult{}, err
		}
		if err := store.RecordFile(path); err != nil {
			return ToolResult{}, err
		}
		if err := SafeWrite(path, builtinStringArg(args, "content")); err != nil {
			return ToolResult{}, err
		}
		return SuccessResult("ok", nil, nil), nil
	}

	editHandler := func(args map[string]any) (ToolResult, error) {
		path, err := resolvePath(builtinStringArg(args, "path"), true)
		if err != nil {
			return ToolResult{}, err
		}
		content, err := SafeRead(path)
		if err != nil {
			return ToolResult{}, err
		}
		oldText, newText := builtinStringArg(args, "old"), builtinStringArg(args, "new")
		if !strings.Contains(content, oldText) {
			return FatalResult("edit_failed", "old_string not found", "", nil, nil), nil
		}
		count := strings.Count(content, oldText)
		replaceAll, _ := args["all"].(bool)
		if !replaceAll && count > 1 {
			message := fmt.Sprintf("old_string appears %d times, must be unique (use all=true)", count)
			return FatalResult("edit_failed", message, "", nil, nil), nil
		}
		if err := store.RecordFile(path); err != nil {
			return ToolResult{}, err
		}
		replacements := 1
		if replaceAll {
			replacements = -1
		}
		if err := SafeWrite(path, strings.Replace(content, oldText, newText, replacements)); err != nil {
			return ToolResult{}, err
		}
		return SuccessResult("ok", nil, nil), nil
	}

	globHandler := func(args map[string]any) (ToolResult, error) {
		pattern, err := resolvePattern(builtinStringArgDefault(args, "path", "."), builtinStringArg(args, "pat"))
		if err != nil {
			return ToolResult{}, err
		}
		matches, err := builtinRecursiveGlob(pattern, sandbox)
		if err != nil {
			return ToolResult{}, err
		}
		matches, err = allowedMatches(matches)
		if err != nil {
			return ToolResult{}, err
		}
		slices.SortStableFunc(matches, func(left, right string) int {
			leftTime := builtinRegularFileModTime(left)
			rightTime := builtinRegularFileModTime(right)
			return rightTime.Compare(leftTime)
		})
		if len(matches) == 0 {
			return SuccessResult("none", nil, nil), nil
		}
		return SuccessResult(strings.Join(matches, "\n"), nil, nil), nil
	}

	grepHandler := func(args map[string]any) (ToolResult, error) {
		patternText := builtinStringArg(args, "pat")
		if construct := builtinUnsupportedPythonRegex(patternText); construct != "" {
			// TODO(port): G-017，Go RE2 无法执行 Python lookaround、backreference 等结构。
			return ToolResult{}, NewFatalError(
				"grep pattern uses unsupported Python regex construct: "+construct,
				ErrorType("unsupported_regex"),
				"Use an RE2-compatible regular expression",
			)
		}
		matcher, err := regexp.Compile(patternText)
		if err != nil {
			return ToolResult{}, err
		}
		pattern, err := resolvePattern(builtinStringArgDefault(args, "path", "."), "**")
		if err != nil {
			return ToolResult{}, err
		}
		matches, err := builtinRecursiveGlob(pattern, sandbox)
		if err != nil {
			return ToolResult{}, err
		}
		matches, err = allowedMatches(matches)
		if err != nil {
			return ToolResult{}, err
		}
		hits := make([]string, 0, 50)
		for _, path := range matches {
			lines, readErr := SafeReadLines(path)
			if readErr != nil {
				continue
			}
			for lineNumber, line := range lines {
				if !matcher.MatchString(line) {
					continue
				}
				line = strings.TrimRightFunc(line, unicode.IsSpace)
				hits = append(hits, fmt.Sprintf("%s:%d:%s", path, lineNumber+1, line))
				if len(hits) == 50 {
					return SuccessResult(strings.Join(hits, "\n"), nil, nil), nil
				}
			}
		}
		if len(hits) == 0 {
			return SuccessResult("none", nil, nil), nil
		}
		return SuccessResult(strings.Join(hits, "\n"), nil, nil), nil
	}

	bashHandler := func(args map[string]any) (ToolResult, error) {
		command := builtinStringArg(args, "cmd")
		if sandboxEnabled {
			if err := sandbox.CheckCommand(command); err != nil {
				return ToolResult{}, err
			}
		}
		store.RecordBash(command)
		if !sandboxEnabled {
			return runBuiltinBash(command, nil, cancellation)
		}
		return runBuiltinBash(command, sandbox, cancellation)
	}

	undoHandler := func(map[string]any) (ToolResult, error) {
		return store.Undo(), nil
	}

	diffHandler := func(args map[string]any) (ToolResult, error) {
		path, err := resolvePath(builtinStringArg(args, "path"), false)
		if err != nil {
			return ToolResult{}, err
		}
		baseline, found := store.Baseline(path)
		if !found {
			return FatalResult("no_baseline", "no baseline for this file (no prior write/edit recorded)", "", nil, nil), nil
		}
		current, err := SafeRead(path)
		if err != nil {
			return ToolResult{}, err
		}
		before := ""
		if baseline != nil {
			before = *baseline
		}
		return SuccessResult(UnifiedDiff(before, current, path), nil, nil), nil
	}

	patchHandler := func(args map[string]any) (ToolResult, error) {
		path, err := resolvePath(builtinStringArg(args, "path"), true)
		if err != nil {
			return ToolResult{}, err
		}
		content, err := SafeRead(path)
		if err != nil {
			return ToolResult{}, err
		}
		if err := store.RecordFile(path); err != nil {
			return ToolResult{}, err
		}
		patched, err := ApplyUnifiedPatch(content, builtinStringArg(args, "hunks"))
		if err != nil {
			return ToolResult{}, err
		}
		if err := SafeWrite(path, patched); err != nil {
			return ToolResult{}, err
		}
		return SuccessResult("ok", nil, nil), nil
	}

	readBefore := []HookBinding{{Event: "before_read", MatchLiteral: "Read"}}
	return []Tool{
		{
			Name: "read", Description: "Read file with line numbers (file path, not directory)",
			Params: []Param{
				{Name: "path", Type: "string", Description: "File path to read"},
				{Name: "offset", Type: "integer", Description: "Start line offset", Required: BoolPointer(false), Default: 0},
				{Name: "limit", Type: "integer", Description: "Max lines to read", Required: BoolPointer(false)},
			},
			Handler: readHandler, Category: ToolCategoryFile, BackendKey: BackendBuiltin,
			ParallelSafe: true, SideEffects: SideEffectMetadata{ReadArgs: []string{"path"}}, BeforeHooks: readBefore,
		},
		{
			Name: "write", Description: "Write content to file",
			Params:  []Param{{Name: "path", Type: "string", Description: "File path to write"}, {Name: "content", Type: "string", Description: "Content to write"}},
			Handler: writeHandler, Category: ToolCategoryFile, BackendKey: BackendBuiltin,
			SideEffects: SideEffectMetadata{WriteArgs: []string{"path"}}, BeforeHooks: readBefore, AfterHooks: []HookBinding{{Event: "after_edit"}},
		},
		{
			Name: "edit", Description: "Replace old with new in file (old must be unique unless all=true)",
			Params: []Param{
				{Name: "path", Type: "string", Description: "File path to edit"},
				{Name: "old", Type: "string", Description: "Text to replace"},
				{Name: "new", Type: "string", Description: "Replacement text"},
				{Name: "all", Type: "boolean", Description: "Replace all occurrences", Required: BoolPointer(false), Default: false},
			},
			Handler: editHandler, Category: ToolCategoryFile, BackendKey: BackendBuiltin,
			SideEffects: SideEffectMetadata{ReadArgs: []string{"path"}, WriteArgs: []string{"path"}}, BeforeHooks: readBefore, AfterHooks: []HookBinding{{Event: "after_edit"}},
		},
		{
			Name: "glob", Description: "Find files by pattern, sorted by mtime",
			Params: []Param{
				{Name: "pat", Type: "string", Description: "Glob pattern"},
				{Name: "path", Type: "string", Description: "Base directory", Required: BoolPointer(false), Default: "."},
			},
			Handler: globHandler, Category: ToolCategoryFile, BackendKey: BackendBuiltin,
			ParallelSafe: true, SideEffects: SideEffectMetadata{ReadArgs: []string{"path"}},
		},
		{
			Name: "grep", Description: "Search files for regex pattern",
			Params: []Param{
				{Name: "pat", Type: "string", Description: "Regex pattern"},
				{Name: "path", Type: "string", Description: "Base directory", Required: BoolPointer(false), Default: "."},
			},
			Handler: grepHandler, Category: ToolCategoryFile, BackendKey: BackendBuiltin,
			ParallelSafe: true, SideEffects: SideEffectMetadata{ReadArgs: []string{"path"}},
		},
		{
			Name: "bash", Description: "Run shell command",
			Params:  []Param{{Name: "cmd", Type: "string", Description: "Shell command to run"}},
			Handler: bashHandler, Category: ToolCategoryShell, BackendKey: BackendBuiltin,
			SideEffects: SideEffectMetadata{External: true, Description: "Runs a local shell command"},
			BeforeHooks: []HookBinding{{Event: "before_shell", MatchArg: "cmd"}}, AfterHooks: []HookBinding{{Event: "after_shell", MatchArg: "cmd"}},
		},
		{
			Name: "undo", Description: "Revert the last write/edit/patch change batch",
			Handler: undoHandler, Category: ToolCategoryFile, BackendKey: BackendBuiltin,
			SideEffects: SideEffectMetadata{Mutating: true, Description: "Restores recorded files"},
		},
		{
			Name: "diff", Description: "Show unified diff since last write/edit on this file",
			Params:  []Param{{Name: "path", Type: "string", Description: "File path"}},
			Handler: diffHandler, Category: ToolCategoryFile, BackendKey: BackendBuiltin,
			ParallelSafe: true, SideEffects: SideEffectMetadata{ReadArgs: []string{"path"}},
		},
		{
			Name: "patch", Description: "Apply unified diff hunks to a file",
			Params:  []Param{{Name: "path", Type: "string", Description: "File path"}, {Name: "hunks", Type: "string", Description: "Unified diff hunks"}},
			Handler: patchHandler, Category: ToolCategoryFile, BackendKey: BackendBuiltin,
			SideEffects: SideEffectMetadata{ReadArgs: []string{"path"}, WriteArgs: []string{"path"}}, BeforeHooks: readBefore, AfterHooks: []HookBinding{{Event: "after_edit"}},
		},
	}
}

func builtinUnsupportedPythonRegex(pattern string) string {
	markers := []string{"(?=", "(?!", "(?<=", "(?<!", "(?P=", "(?>", "(?(", `\g<`, `\g{`}
	for _, marker := range markers {
		if strings.Contains(pattern, marker) {
			return marker
		}
	}
	for index := 0; index+1 < len(pattern); index++ {
		if pattern[index] != '\\' || pattern[index+1] < '1' || pattern[index+1] > '9' {
			continue
		}
		backslashes := 1
		for previous := index - 1; previous >= 0 && pattern[previous] == '\\'; previous-- {
			backslashes++
		}
		if backslashes%2 == 1 {
			return pattern[index : index+2]
		}
	}
	return ""
}

func runBuiltinBash(command string, sandbox *SandboxPolicy, cancellation *CancellationToken) (ToolResult, error) {
	timeout := BashTimeout
	maxOutputChars := MaxBashOutputChars
	argv := []string{"/bin/sh", "-c", command}
	var childConfig ChildProcessConfig
	if sandbox != nil && sandbox.Enabled() {
		timeout = sandbox.CommandTimeout
		maxOutputChars = sandbox.MaxOutputChars
		var err error
		childConfig, err = sandbox.ChildProcessConfig("", os.Environ(), nil, true)
		if err != nil {
			return ToolResult{}, err
		}
		if strings.ToLower(strings.TrimSpace(sandbox.OSIsolation)) != "none" {
			wrapped, active, err := sandbox.WrapOSCommand(
				[]string{"/bin/sh", "-lc", command}, childConfig.CWD, childConfig.Env,
			)
			if err != nil {
				return ToolResult{}, err
			}
			if active {
				argv = wrapped
			}
		}
	}
	argv, err := childConfig.WrapCommand(argv)
	if err != nil {
		return ToolResult{}, err
	}

	outputFile, err := os.CreateTemp("", "nanocode-bash-*")
	if err != nil {
		return ToolResult{}, err
	}
	outputPath := outputFile.Name()
	defer os.Remove(outputPath)
	defer outputFile.Close()

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout = outputFile
	cmd.Stderr = outputFile
	if childConfig.CWD != "" {
		cmd.Dir = childConfig.CWD
	}
	if childConfig.Env != nil {
		cmd.Env = childConfig.Env
	}
	configureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return ToolResult{}, err
	}
	registered := true
	if cancellation != nil {
		registered = cancellation.RegisterProcess(cmd.Process)
		defer cancellation.UnregisterProcess(cmd.Process)
	}

	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	timedOut := false
	cancelled := !registered
	var waitErr error
	if cancelled {
		_ = terminateProcessGroup(cmd.Process)
		waitErr = <-waited
	} else if cancellation == nil {
		select {
		case waitErr = <-waited:
		case <-timer.C:
			timedOut = true
			_ = terminateProcessGroup(cmd.Process)
			waitErr = <-waited
		}
	} else {
		select {
		case waitErr = <-waited:
		case <-timer.C:
			timedOut = true
			_ = terminateProcessGroup(cmd.Process)
			waitErr = <-waited
		case <-cancellation.Context().Done():
			cancelled = true
			_ = terminateProcessGroup(cmd.Process)
			waitErr = <-waited
		}
		if cancellation.Cancelled() {
			cancelled = true
		}
	}

	if _, err := outputFile.Seek(0, 0); err != nil {
		return ToolResult{}, err
	}
	runes, err := builtinReadRunes(outputFile, maxOutputChars+1)
	if err != nil {
		return ToolResult{}, err
	}
	truncated := len(runes) > maxOutputChars
	if truncated {
		runes = runes[:maxOutputChars]
	}
	rawOutput := string(runes)
	for _, line := range strings.Split(strings.TrimSuffix(rawOutput, "\n"), "\n") {
		if line != "" || rawOutput != "" {
			fmt.Fprintf(os.Stdout, "  %s│ %s%s\n", Dim, line, Reset)
		}
	}
	output := rawOutput
	if truncated {
		output += fmt.Sprintf("\n(output truncated after %d characters)", maxOutputChars)
	}
	exitCode := processExitCode(cmd.ProcessState)
	if cancelled {
		output += "\n(cancelled)"
	} else if timedOut {
		output += fmt.Sprintf("\n(timed out after %ss)", builtinFormatDurationSeconds(timeout))
	} else if waitErr != nil || exitCode != 0 {
		output += fmt.Sprintf("\n(exit code %d)", exitCode)
	}
	output = strings.TrimSpace(output)
	if output == "" {
		output = "(empty)"
	}
	metadata := Metadata{
		"exit_code":    exitCode,
		"timed_out":    timedOut,
		"cancelled":    cancelled,
		"truncated":    truncated,
		"output_chars": utf8.RuneCountInString(output),
	}
	if sandbox != nil && sandbox.Enabled() {
		metadata["os_isolation"] = sandbox.OSIsolationStatus()
	}
	if cancelled {
		return FatalResult("cancelled", output, "Start a new task when ready.", metadata, nil), nil
	}
	if timedOut {
		return FatalResult("command_timeout", output, "", metadata, nil), nil
	}
	if waitErr != nil || exitCode != 0 {
		return FatalResult("command_failed", output, "", metadata, nil), nil
	}
	return SuccessResult(output, metadata, nil), nil
}

func builtinStringArg(args map[string]any, name string) string {
	value, _ := args[name].(string)
	return value
}

func builtinStringArgDefault(args map[string]any, name, fallback string) string {
	value, ok := args[name].(string)
	if !ok {
		return fallback
	}
	return value
}

func builtinIntegerArg(args map[string]any, name string, fallback int) int {
	value, ok := args[name]
	if !ok {
		return fallback
	}
	switch number := value.(type) {
	case int:
		return number
	case int8:
		return int(number)
	case int16:
		return int(number)
	case int32:
		return int(number)
	case int64:
		return int(number)
	case uint:
		return int(number)
	case uint8:
		return int(number)
	case uint16:
		return int(number)
	case uint32:
		return int(number)
	case uint64:
		return int(number)
	case json.Number:
		parsed, err := strconv.ParseInt(number.String(), 10, 64)
		if err == nil {
			return int(parsed)
		}
	}
	return fallback
}

func builtinPythonSliceBounds(length, start, stop int) (int, int) {
	normalize := func(index int) int {
		if index < 0 {
			index += length
		}
		return min(max(index, 0), length)
	}
	start = normalize(start)
	stop = normalize(stop)
	if stop < start {
		stop = start
	}
	return start, stop
}

func builtinRegularFileModTime(path string) time.Time {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return time.Time{}
	}
	return info.ModTime()
}

func builtinRecursiveGlob(pattern string, sandbox *SandboxPolicy) ([]string, error) {
	directoryOnly := builtinGlobDirectoryOnly(pattern)
	root, parts := builtinSplitGlobPattern(pattern)
	walker := builtinGlobWalker{sandbox: sandbox, directoryOnly: directoryOnly}
	if err := walker.walk(root, parts, 0, nil); err != nil {
		return nil, err
	}
	return walker.matches, nil
}

type builtinGlobWalker struct {
	sandbox       *SandboxPolicy
	directoryOnly bool
	matches       []string
}

func (w *builtinGlobWalker) walk(current string, parts []string, index int, ancestors map[string]struct{}) error {
	if index == len(parts) {
		return w.addMatch(current)
	}
	part := parts[index]
	if part == "**" {
		if err := w.walk(current, parts, index+1, ancestors); err != nil {
			return err
		}
		entries, nextAncestors, ok := w.readDir(current, ancestors)
		if !ok {
			return nil
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			child := filepath.Join(current, entry.Name())
			if index == len(parts)-1 && !builtinGlobEntryIsDir(child) {
				if err := w.addMatch(child); err != nil {
					return err
				}
				continue
			}
			if builtinGlobEntryIsDir(child) {
				if err := w.walk(child, parts, index, nextAncestors); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if !strings.ContainsAny(part, "*[?") {
		candidate := filepath.Join(current, part)
		if _, err := os.Lstat(candidate); err != nil {
			return nil
		}
		return w.walk(candidate, parts, index+1, ancestors)
	}

	matcher, err := regexp.Compile(builtinGlobPatternRegexp(part))
	if err != nil {
		return err
	}
	entries, nextAncestors, ok := w.readDir(current, ancestors)
	if !ok {
		return nil
	}
	allowHidden := strings.HasPrefix(part, ".")
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") && !allowHidden {
			continue
		}
		if !matcher.MatchString(entry.Name()) {
			continue
		}
		if err := w.walk(filepath.Join(current, entry.Name()), parts, index+1, nextAncestors); err != nil {
			return err
		}
	}
	return nil
}

func (w *builtinGlobWalker) addMatch(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if _, linkErr := os.Lstat(path); linkErr != nil {
			return nil
		}
		if w.directoryOnly {
			return nil
		}
	} else if w.directoryOnly && !info.IsDir() {
		return nil
	}
	if w.directoryOnly && !strings.HasSuffix(path, string(filepath.Separator)) {
		path += string(filepath.Separator)
	}
	w.matches = append(w.matches, path)
	return nil
}

func (w *builtinGlobWalker) readDir(path string, ancestors map[string]struct{}) ([]os.DirEntry, map[string]struct{}, bool) {
	if w.sandbox != nil && w.sandbox.Enabled() {
		if _, err := w.sandbox.ResolvePath(path, false); err != nil {
			return nil, nil, false
		}
	}
	key, ok := builtinGlobDirectoryKey(path)
	if !ok {
		return nil, nil, false
	}
	if _, cyclic := ancestors[key]; cyclic {
		return nil, nil, false
	}
	nextAncestors := make(map[string]struct{}, len(ancestors)+1)
	for ancestor := range ancestors {
		nextAncestors[ancestor] = struct{}{}
	}
	nextAncestors[key] = struct{}{}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, nil, false
	}
	return entries, nextAncestors, true
}

func builtinGlobDirectoryKey(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}
	absolute, err := filepath.Abs(resolved)
	if err != nil {
		return "", false
	}
	return filepath.Clean(absolute), true
}

func builtinGlobEntryIsDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func builtinGlobDirectoryOnly(pattern string) bool {
	return strings.HasSuffix(pattern, string(filepath.Separator)) || filepath.Separator != '/' && strings.HasSuffix(pattern, "/")
}

func builtinSplitGlobPattern(pattern string) (string, []string) {
	pattern = strings.TrimRight(pattern, "/"+string(filepath.Separator))
	volume := filepath.VolumeName(pattern)
	root := "."
	tail := pattern
	if filepath.IsAbs(pattern) {
		root = volume + string(filepath.Separator)
		tail = strings.TrimPrefix(pattern, root)
	}
	parts := make([]string, 0)
	for _, part := range strings.FieldsFunc(filepath.ToSlash(tail), func(character rune) bool { return character == '/' }) {
		if part == "." {
			continue
		}
		parts = append(parts, part)
	}
	return root, parts
}

func builtinGlobPatternRegexp(pattern string) string {
	var expression strings.Builder
	expression.WriteString("^")
	for index := 0; index < len(pattern); {
		switch pattern[index] {
		case '*':
			if index+1 < len(pattern) && pattern[index+1] == '*' {
				index += 2
				if index < len(pattern) && pattern[index] == '/' {
					expression.WriteString("(?:.*/)?")
					index++
				} else {
					expression.WriteString(".*")
				}
				continue
			}
			expression.WriteString("[^/]*")
			index++
		case '?':
			expression.WriteString("[^/]")
			index++
		case '[':
			end := strings.IndexByte(pattern[index+1:], ']')
			if end < 0 {
				expression.WriteString(`\[`)
				index++
				continue
			}
			end += index + 1
			class := pattern[index+1 : end]
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			expression.WriteByte('[')
			expression.WriteString(class)
			expression.WriteByte(']')
			index = end + 1
		default:
			expression.WriteString(regexp.QuoteMeta(string(pattern[index])))
			index++
		}
	}
	expression.WriteString("$")
	return expression.String()
}

func builtinReadRunes(file *os.File, limit int) ([]rune, error) {
	if limit <= 0 {
		return nil, nil
	}
	reader := bufio.NewReader(file)
	result := make([]rune, 0, limit)
	for len(result) < limit {
		character, size, err := reader.ReadRune()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return result, nil
			}
			return nil, err
		}
		if character == utf8.RuneError && size == 1 {
			return nil, errors.New("bash output is not valid UTF-8")
		}
		result = append(result, character)
	}
	return result, nil
}

func builtinFormatDurationSeconds(duration time.Duration) string {
	return strconv.FormatFloat(duration.Seconds(), 'f', -1, 64)
}
