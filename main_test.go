package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMainVersionHelpAndUsageContract(t *testing.T) {
	tests := []struct {
		name       string
		argv       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{name: "version", argv: []string{"--version"}, wantStdout: "0.3.0\n"},
		{name: "help", argv: []string{"--help"}, wantStdout: "usage: nanocode [-h] [--version] [--diagnose] [--prompt TEXT] [--json]\n\noptions:\n  -h, --help     show this help message and exit\n  --version\n  --diagnose\n  --prompt TEXT\n  --json\n"},
		{name: "json needs prompt", argv: []string{"--json"}, wantCode: exitUsageError, wantStderr: "usage: nanocode [-h] [--version] [--diagnose] [--prompt TEXT] [--json]\nnanocode: error: --json requires --prompt\n"},
		{name: "prompt needs json", argv: []string{"--prompt", "x"}, wantCode: exitUsageError, wantStderr: "usage: nanocode [-h] [--version] [--diagnose] [--prompt TEXT] [--json]\nnanocode: error: --prompt requires --json\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := Main(test.argv, strings.NewReader(""), &stdout, &stderr, t.TempDir())
			if code != test.wantCode {
				t.Fatalf("exit code = %d, want %d", code, test.wantCode)
			}
			if got := stdout.String(); got != test.wantStdout {
				t.Fatalf("stdout = %q, want %q", got, test.wantStdout)
			}
			if got := stderr.String(); got != test.wantStderr {
				t.Fatalf("stderr = %q, want %q", got, test.wantStderr)
			}
		})
	}
}

func TestMainDiagnoseIsJSONAndReadOnly(t *testing.T) {
	t.Setenv("NANOCODE_CONFIG_FILE", "")
	t.Setenv("NANOCODE_PROVIDERS", "unknown")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_API_URL", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	var stdout, stderr bytes.Buffer
	code := Main([]string{"--diagnose"}, strings.NewReader(""), &stdout, &stderr, t.TempDir())
	if code != exitConfigurationError {
		t.Fatalf("exit code = %d, want %d", code, exitConfigurationError)
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected diagnostic stderr: %q", stderr.String())
	}
	var report map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("diagnostic output is not JSON: %v", err)
	}
	if report["ok"] != false {
		t.Fatalf("diagnostic ok = %#v, want false", report["ok"])
	}
	providers, ok := report["providers"].(map[string]any)
	if !ok || len(providers["errors"].([]any)) == 0 {
		t.Fatalf("provider diagnostic missing: %#v", report)
	}
}

func TestMainDiagnoseRecognizesLiteLLMFileConfig(t *testing.T) {
	clearTestEnvironment(t, "OPENROUTER_API_KEY", "OPENAI_API_KEY", "OPENAI_API_URL", "ANTHROPIC_API_KEY")
	path := filepath.Join(t.TempDir(), "config.json")
	if err := SafeWrite(path, `{"llm":{"provider":"openai","api_url":"http://localhost:4000/v1/chat/completions","model":"coding-model"}}`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NANOCODE_CONFIG_FILE", path)
	t.Setenv("NANOCODE_PROVIDERS", "")

	var stdout, stderr bytes.Buffer
	code := Main([]string{"--diagnose"}, strings.NewReader(""), &stdout, &stderr, t.TempDir())
	if code != exitOK || stderr.Len() != 0 {
		t.Fatalf("diagnose = %d / %q / %q", code, stdout.String(), stderr.String())
	}
	var report map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	providers := report["providers"].(map[string]any)
	available := providers["available"].([]any)
	if len(available) != 1 || available[0] != "openai" {
		t.Fatalf("available providers = %#v", available)
	}
}

func TestMainRoutesEvaluationEntry(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Main([]string{"evals", "--max-tool-rounds", "0"}, strings.NewReader(""), &stdout, &stderr, t.TempDir())
	if code != 1 || !strings.Contains(stdout.String(), "gate FAIL") || stderr.Len() != 0 {
		t.Fatalf("eval entry = %d / %q / %q", code, stdout.String(), stderr.String())
	}
}

func TestLastAssistantText(t *testing.T) {
	messages := []map[string]any{
		{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "old"}}},
		{"role": "assistant", "content": []any{map[string]any{"type": "tool_use"}, map[string]any{"type": "text", "text": "new"}}},
	}
	if got := lastAssistantText(messages); got != "new" {
		t.Fatalf("last assistant text = %q", got)
	}
}

func TestParseCLIArgumentsArgparseCompatibility(t *testing.T) {
	tests := []struct {
		name    string
		argv    []string
		want    cliArguments
		wantErr string
	}{
		{name: "help wins over invalid flags", argv: []string{"--wat", "--help", "--json"}, want: cliArguments{Help: true}},
		{name: "unique abbreviation", argv: []string{"--ver"}, want: cliArguments{Version: true}},
		{name: "prompt equals", argv: []string{"--prompt=x", "--json"}, want: cliArguments{JSON: true, Prompt: stringPointer("x")}},
		{name: "option is not a prompt value", argv: []string{"--prompt", "--json"}, wantErr: "argument --prompt: expected one argument"},
		{name: "help explicit argument", argv: []string{"--help=true"}, wantErr: "argument -h/--help: ignored explicit argument 'true'"},
		{name: "boolean explicit argument", argv: []string{"--json=true"}, wantErr: "argument --json: ignored explicit argument 'true'"},
		{name: "invalid explicit help precedes help", argv: []string{"--help=true", "--help"}, wantErr: "argument -h/--help: ignored explicit argument 'true'"},
		{name: "missing prompt value precedes help", argv: []string{"--prompt", "--help"}, wantErr: "argument --prompt: expected one argument"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseCLIArguments(test.argv)
			if test.wantErr != "" {
				if err == nil || err.Error() != test.wantErr {
					t.Fatalf("error = %v, want %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseCLIArguments() error = %v", err)
			}
			if got.Help != test.want.Help || got.Version != test.want.Version || got.Diagnose != test.want.Diagnose || got.JSON != test.want.JSON || !sameStringPointer(got.Prompt, test.want.Prompt) {
				t.Fatalf("arguments = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestMainInteractiveWithoutMCPDoesNotPanic(t *testing.T) {
	t.Setenv("NANOCODE_PROVIDERS", "")
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	t.Setenv("NANOCODE_SESSION_PATH", filepath.Join(t.TempDir(), "session.json"))
	var stdout, stderr bytes.Buffer
	if code := Main(nil, strings.NewReader(""), &stdout, &stderr, t.TempDir()); code != exitOK {
		t.Fatalf("Main() exit code = %d, stderr = %q", code, stderr.String())
	}
}

func TestConfigurationErrorsPreserveMCPOrderAndRejectNull(t *testing.T) {
	cwd := t.TempDir()
	path := filepath.Join(cwd, ".cursor", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	content := `{"mcpServers":{"first":{"command":"one","args":null},"second":{"command":"two","env":null},"third":{"command":"three","headers":null}}}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	errorsList := configurationErrors(cwd, []string{"cursor"})
	local := make([]map[string]string, 0, 3)
	for _, item := range errorsList {
		if item["path"] == path {
			local = append(local, item)
		}
	}
	if len(local) != 3 {
		t.Fatalf("local errors = %#v, want three", local)
	}
	for index, want := range []string{"first", "second", "third"} {
		if local[index]["server"] != want {
			t.Fatalf("error order = %#v, want server %q at %d", local, want, index)
		}
	}
}

func TestReaderIsTerminalRejectsDevNull(t *testing.T) {
	file, err := os.Open("/dev/null")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if readerIsTerminal(file) {
		t.Fatal("/dev/null must not be treated as an interactive terminal")
	}
}

func TestRunInteractiveHonorsCancelledContext(t *testing.T) {
	t.Setenv("NANOCODE_PROVIDERS", "")
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	t.Setenv("NANOCODE_SESSION_PATH", filepath.Join(t.TempDir(), "session.json"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stdout, stderr bytes.Buffer
	if code := runInteractive(ctx, strings.NewReader("blocked"), &stdout, &stderr, t.TempDir()); code != exitOK {
		t.Fatalf("runInteractive() exit code = %d, stderr = %q", code, stderr.String())
	}
}

func TestReadInteractiveLineCancelsBlockedReadWithoutLeakingWorker(t *testing.T) {
	pipeReader, pipeWriter := io.Pipe()
	defer pipeWriter.Close()
	source := &notifyingReadCloser{reader: pipeReader, started: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := readInteractiveLine(ctx, bufio.NewReader(source), source, true)
		done <- err
	}()
	select {
	case <-source.started:
	case <-time.After(time.Second):
		t.Fatal("reader did not enter its blocked read")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("read error = %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked reader did not exit after cancellation")
	}
}

func TestReadInteractiveLineDoesNotCloseBorrowedReader(t *testing.T) {
	source := &trackingReadCloser{Reader: strings.NewReader("")}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = readInteractiveLine(ctx, bufio.NewReader(source), source, false)
	if source.closed {
		t.Fatal("borrowed reader was closed")
	}
}

type notifyingReadCloser struct {
	reader  *io.PipeReader
	started chan struct{}
}

func (reader *notifyingReadCloser) Read(buffer []byte) (int, error) {
	select {
	case reader.started <- struct{}{}:
	default:
	}
	return reader.reader.Read(buffer)
}

func (reader *notifyingReadCloser) Close() error { return reader.reader.Close() }

type trackingReadCloser struct {
	io.Reader
	closed bool
}

func (reader *trackingReadCloser) Close() error {
	reader.closed = true
	return nil
}

func stringPointer(value string) *string { return &value }

func sameStringPointer(left, right *string) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}
