package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"time"
	"unicode"
)

const (
	exitOK                 = 0
	exitInternalError      = 1
	exitUsageError         = 2
	exitConfigurationError = 3
	exitTaskFailed         = 4
)

const cliUsage = "usage: nanocode [-h] [--version] [--diagnose] [--prompt TEXT] [--json]"

type cliArguments struct {
	Version  bool
	Diagnose bool
	Prompt   *string
	JSON     bool
	Help     bool
}

// parseCLIArguments 保持 Python argparse 的小型命令行契约，避免引入第三方 flag 包。
func parseCLIArguments(argv []string) (cliArguments, error) {
	var arguments cliArguments
	unknown := make([]string, 0)
	for index := 0; index < len(argv); index++ {
		argument := argv[index]
		if argument == "--" {
			unknown = append(unknown, argv[index:]...)
			break
		}
		name, explicitValue, hasExplicitValue := strings.Cut(argument, "=")
		resolved, resolveErr := resolveLongArgument(name)
		if resolveErr != nil {
			return cliArguments{}, resolveErr
		}
		if resolved != "" {
			argument = resolved
		}
		switch argument {
		case "-h", "--help":
			if hasExplicitValue {
				return cliArguments{}, fmt.Errorf("argument -h/--help: ignored explicit argument %s", pythonStringRepr(explicitValue))
			}
			arguments.Help = true
			return arguments, nil
		case "--version", "--diagnose", "--json":
			if hasExplicitValue {
				return cliArguments{}, fmt.Errorf("argument %s: ignored explicit argument %s", argument, pythonStringRepr(explicitValue))
			}
			switch argument {
			case "--version":
				arguments.Version = true
			case "--diagnose":
				arguments.Diagnose = true
			case "--json":
				arguments.JSON = true
			}
		case "--prompt":
			if hasExplicitValue {
				prompt := explicitValue
				arguments.Prompt = &prompt
				continue
			}
			if index+1 >= len(argv) || strings.HasPrefix(argv[index+1], "-") {
				return cliArguments{}, errors.New("argument --prompt: expected one argument")
			}
			index++
			prompt := argv[index]
			arguments.Prompt = &prompt
		default:
			unknown = append(unknown, argument)
		}
	}
	if len(unknown) > 0 {
		return cliArguments{}, fmt.Errorf("unrecognized arguments: %s", strings.Join(unknown, " "))
	}
	if arguments.JSON && arguments.Prompt == nil {
		return cliArguments{}, errors.New("--json requires --prompt")
	}
	if arguments.Prompt != nil && !arguments.JSON {
		return cliArguments{}, errors.New("--prompt requires --json")
	}
	if arguments.Diagnose && (arguments.Prompt != nil || arguments.JSON) {
		return cliArguments{}, errors.New("--diagnose cannot be combined with --prompt or --json")
	}
	return arguments, nil
}

var longArguments = []string{"--help", "--version", "--diagnose", "--prompt", "--json"}

// pythonStringRepr 覆盖 argparse 在错误消息中使用的短字符串 repr。
func pythonStringRepr(value string) string {
	quote := '\''
	if strings.ContainsRune(value, '\'') && !strings.ContainsRune(value, '"') {
		quote = '"'
	}
	var result strings.Builder
	result.WriteRune(quote)
	for _, character := range value {
		switch character {
		case '\\':
			result.WriteString(`\\`)
		case '\n':
			result.WriteString(`\n`)
		case '\r':
			result.WriteString(`\r`)
		case '\t':
			result.WriteString(`\t`)
		default:
			if character == quote {
				result.WriteRune('\\')
				result.WriteRune(character)
			} else if unicode.IsPrint(character) {
				result.WriteRune(character)
			} else if character <= 0xff {
				fmt.Fprintf(&result, `\x%02x`, character)
			} else if character <= 0xffff {
				fmt.Fprintf(&result, `\u%04x`, character)
			} else {
				fmt.Fprintf(&result, `\U%08x`, character)
			}
		}
	}
	result.WriteRune(quote)
	return result.String()
}

func resolveLongArgument(argument string) (string, error) {
	if !strings.HasPrefix(argument, "--") || argument == "--" {
		return argument, nil
	}
	for _, candidate := range longArguments {
		if argument == candidate {
			return candidate, nil
		}
	}
	matches := make([]string, 0, 1)
	for _, candidate := range longArguments {
		if strings.HasPrefix(candidate, argument) {
			matches = append(matches, candidate)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("ambiguous option: %s could match %s", argument, strings.Join(matches, ", "))
	}
	return argument, nil
}

func printCLIHelp(writer io.Writer) {
	fmt.Fprintln(writer, cliUsage)
	fmt.Fprintln(writer)
	fmt.Fprintln(writer, "options:")
	fmt.Fprintln(writer, "  -h, --help     show this help message and exit")
	fmt.Fprintln(writer, "  --version")
	fmt.Fprintln(writer, "  --diagnose")
	fmt.Fprintln(writer, "  --prompt TEXT")
	fmt.Fprintln(writer, "  --json")
}

func printCLIUsageError(writer io.Writer, err error) {
	fmt.Fprintln(writer, cliUsage)
	fmt.Fprintf(writer, "nanocode: error: %v\n", err)
}

func envFlag(name string, fallback bool) bool {
	value, found := os.LookupEnv(name)
	if !found {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func runtimeBudgetMap(budget RuntimeBudget) map[string]any {
	toValue := func(value any) any {
		switch typed := value.(type) {
		case *int:
			if typed != nil {
				return *typed
			}
		case *float64:
			if typed != nil {
				return *typed
			}
		case *time.Duration:
			if typed != nil {
				return typed.Seconds()
			}
		}
		return nil
	}
	return map[string]any{
		"max_tool_rounds": toValue(budget.MaxToolRounds), "max_tokens": toValue(budget.MaxTokens),
		"max_cost_usd": toValue(budget.MaxCostUSD), "max_duration_seconds": toValue(budget.MaxDuration),
		"max_no_progress_rounds": toValue(budget.MaxNoProgressRounds), "max_repeated_tool_calls": toValue(budget.MaxRepeatedToolCalls),
	}
}

// configurationErrors 检查已存在的配置文件，诊断时不执行 hook 或 MCP。
func configurationErrors(cwd string, providers []string) []map[string]string {
	adapters := make(map[string]ConfigAdapter)
	for _, registration := range DefaultAdapterRegistry() {
		adapters[registration.Name] = registration.Adapter
	}
	errorsList := make([]map[string]string, 0)
	for _, provider := range providers {
		adapter, found := adapters[provider]
		if !found {
			errorsList = append(errorsList, map[string]string{"provider": provider, "kind": "provider", "error": "unknown_provider"})
			continue
		}
		mcpPaths := make(map[string]struct{})
		for _, path := range adapter.MCPConfigPaths(cwd) {
			mcpPaths[path] = struct{}{}
		}
		paths := make([]string, 0)
		for _, path := range adapter.HooksConfigPaths(cwd) {
			paths = append(paths, path.Path)
		}
		paths = append(paths, adapter.MCPConfigPaths(cwd)...)
		for _, path := range paths {
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			content, err := SafeRead(path)
			if err != nil {
				errorsList = append(errorsList, map[string]string{"provider": provider, "path": path, "kind": "json", "error": "invalid_json"})
				continue
			}
			document, isObject, err := decodeOrderedJSONObject(content)
			if err != nil {
				errorsList = append(errorsList, map[string]string{"provider": provider, "path": path, "kind": "json", "error": "invalid_json"})
				continue
			}
			if !isObject {
				errorsList = append(errorsList, map[string]string{"provider": provider, "path": path, "kind": "json", "error": "expected_object"})
				continue
			}
			if _, isMCP := mcpPaths[path]; isMCP {
				configurationMCPErrors(&errorsList, provider, path, document)
			}
		}
	}
	return errorsList
}

type orderedJSONObject struct {
	keys   []string
	values map[string]json.RawMessage
}

// decodeOrderedJSONObject 严格读取 JSON object，同时保留成员的源文件顺序。
func decodeOrderedJSONObject(content string) (orderedJSONObject, bool, error) {
	if trimmed := strings.TrimSpace(content); len(trimmed) == 0 || trimmed[0] != '{' {
		decoder := json.NewDecoder(strings.NewReader(content))
		var value any
		if err := decoder.Decode(&value); err != nil {
			return orderedJSONObject{}, false, err
		}
		var trailing any
		if err := decoder.Decode(&trailing); err != io.EOF {
			if err == nil {
				return orderedJSONObject{}, false, errors.New("trailing JSON")
			}
			return orderedJSONObject{}, false, err
		}
		return orderedJSONObject{}, false, nil
	}
	decoder := json.NewDecoder(strings.NewReader(content))
	token, err := decoder.Token()
	if err != nil {
		return orderedJSONObject{}, false, err
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '{' {
		return orderedJSONObject{}, false, errors.New("expected JSON object")
	}
	object := orderedJSONObject{keys: make([]string, 0), values: make(map[string]json.RawMessage)}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return orderedJSONObject{}, false, err
		}
		key, ok := token.(string)
		if !ok {
			return orderedJSONObject{}, false, errors.New("JSON object key is not a string")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return orderedJSONObject{}, false, err
		}
		if _, duplicate := object.values[key]; !duplicate {
			object.keys = append(object.keys, key)
		}
		object.values[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return orderedJSONObject{}, false, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return orderedJSONObject{}, false, errors.New("trailing JSON")
		}
		return orderedJSONObject{}, false, err
	}
	return object, true, nil
}

func configurationMCPErrors(errorsList *[]map[string]string, provider, path string, document orderedJSONObject) {
	servers, present := document.values["mcpServers"]
	if !present {
		return
	}
	serverMap, isObject, err := decodeOrderedJSONObject(string(servers))
	if err != nil || !isObject {
		*errorsList = append(*errorsList, map[string]string{"provider": provider, "path": path, "kind": "mcp", "error": "mcpServers_must_be_object"})
		return
	}
	for _, name := range serverMap.keys {
		rawServer := serverMap.values[name]
		server, isObject, err := decodeOrderedJSONObject(string(rawServer))
		entry := map[string]string{"provider": provider, "path": path, "kind": "mcp", "server": name}
		if err != nil || !isObject {
			entry["error"] = "server_must_be_object"
			*errorsList = append(*errorsList, entry)
			continue
		}
		command, commandOK := orderedJSONString(server.values["command"])
		url, urlOK := orderedJSONString(server.values["url"])
		switch {
		case (!commandOK || command == "") && (!urlOK || url == ""):
			entry["error"] = "missing_command_or_url"
		case orderedMemberIsNotArray(server.values, "args"):
			entry["error"] = "args_must_be_array"
		case orderedMemberIsNotObject(server.values, "env"):
			entry["error"] = "env_must_be_object"
		case orderedMemberIsNotObject(server.values, "headers"):
			entry["error"] = "headers_must_be_object"
		default:
			continue
		}
		*errorsList = append(*errorsList, entry)
	}
}

func orderedJSONString(value json.RawMessage) (string, bool) {
	var text string
	if len(value) == 0 || json.Unmarshal(value, &text) != nil {
		return "", false
	}
	return text, true
}

func orderedMemberIsNotArray(values map[string]json.RawMessage, name string) bool {
	value, present := values[name]
	if !present {
		return false
	}
	var item []any
	return json.Unmarshal(value, &item) != nil || item == nil
}

func orderedMemberIsNotObject(values map[string]json.RawMessage, name string) bool {
	value, present := values[name]
	if !present {
		return false
	}
	_, isObject, err := decodeOrderedJSONObject(string(value))
	return err != nil || !isObject
}

// ConfigurationDiagnosis 返回不会启动 MCP、hook 或模型的机器可读诊断结果。
func ConfigurationDiagnosis(cwd string) (map[string]any, int) {
	sandbox, err := SandboxPolicyFromEnv(cwd)
	if err != nil {
		return map[string]any{"ok": false, "error": map[string]string{"type": "SandboxError", "message": err.Error()}}, exitConfigurationError
	}
	budget, err := RuntimeBudgetFromEnv()
	if err != nil {
		return map[string]any{"ok": false, "error": map[string]string{"type": "BudgetError", "message": err.Error()}}, exitConfigurationError
	}
	cfg := LoadAll(cwd)
	configErrors := configurationErrors(cwd, cfg.Providers)
	keys := map[string]map[string]bool{"openrouter": {"present": os.Getenv("OPENROUTER_API_KEY") != ""}, "anthropic": {"present": os.Getenv("ANTHROPIC_API_KEY") != ""}}
	available := make([]string, 0, 2)
	for _, name := range []string{"openrouter", "anthropic"} {
		if keys[name]["present"] {
			available = append(available, name)
		}
	}
	providerErrors := make([]string, 0, 1)
	if len(available) == 0 {
		providerErrors = append(providerErrors, "no_api_key_configured")
	}
	mcpNames := make([]string, 0, len(cfg.MCPServers))
	for _, server := range cfg.MCPServers {
		mcpNames = append(mcpNames, server.Name)
	}
	mcpErrors := make([]map[string]string, 0)
	for _, item := range configErrors {
		if item["kind"] == "mcp" {
			mcpErrors = append(mcpErrors, item)
		}
	}
	report := map[string]any{
		"ok":            len(configErrors) == 0 && len(providerErrors) == 0,
		"api_keys":      keys,
		"providers":     map[string]any{"configured": cfg.Providers, "available": available, "errors": providerErrors},
		"sandbox":       map[string]any{"mode": sandbox.Mode, "workspace_root": sandbox.WorkspaceRoot, "allowed_paths": sandbox.AllowedPaths, "network_mode": sandbox.NetworkMode},
		"approval":      map[string]any{"interactive": readerIsTerminal(os.Stdin), "fail_closed": envFlag("NANOCODE_APPROVAL_FAIL_CLOSED", true)},
		"budget":        runtimeBudgetMap(budget),
		"configuration": map[string]any{"skills": len(cfg.Skills), "hooks": len(cfg.Hooks), "mcp_servers": mcpNames, "mcp_errors": mcpErrors, "errors": configErrors},
	}
	if report["ok"].(bool) {
		return report, exitOK
	}
	return report, exitConfigurationError
}

func lastAssistantText(messages []map[string]any) string {
	for index := len(messages) - 1; index >= 0; index-- {
		message := messages[index]
		if message["role"] != "assistant" {
			continue
		}
		var text strings.Builder
		for _, rawBlock := range anySlice(message["content"]) {
			block, ok := rawBlock.(map[string]any)
			if !ok || block["type"] != "text" {
				continue
			}
			if value, ok := block["text"].(string); ok {
				text.WriteString(value)
			}
		}
		return text.String()
	}
	return ""
}

type nonInteractiveResult struct {
	OK          bool           `json:"ok"`
	Result      string         `json:"result"`
	TaskID      *string        `json:"task_id"`
	Metrics     map[string]any `json:"metrics"`
	MCPErrors   []string       `json:"mcp_errors"`
	Termination any            `json:"termination"`
	Error       any            `json:"error"`
	ExitCode    int            `json:"exit_code"`
}

type interactiveReadResult struct {
	line string
	err  error
}

// readInteractiveLine 在取消时关闭真实输入源并等待唯一读取协程退出。
func readInteractiveLine(ctx context.Context, reader *bufio.Reader, source io.Reader, closeOnCancel bool) (string, error) {
	closer, canClose := source.(io.Closer)
	if ctx == nil || ctx.Done() == nil || !canClose || !closeOnCancel {
		return reader.ReadString('\n')
	}
	result := make(chan interactiveReadResult, 1)
	go func() {
		line, err := reader.ReadString('\n')
		result <- interactiveReadResult{line: line, err: err}
	}()
	select {
	case value := <-result:
		return value.line, value.err
	case <-ctx.Done():
		_ = closer.Close()
		value := <-result
		return value.line, ctx.Err()
	}
}

// RunNonInteractive 执行一次不会读取 stdin 的 agent 生命周期。
func RunNonInteractive(ctx context.Context, prompt, cwd string) (result nonInteractiveResult, exitCode int) {
	metrics := &Metrics{}
	result = nonInteractiveResult{Result: "", Metrics: metrics.ToMap(), MCPErrors: []string{}}
	if ctx == nil {
		ctx = context.Background()
	}
	cancellation := NewCancellationToken(ctx)
	defer cancellation.Cancel()
	sandbox, err := SandboxPolicyFromEnv(cwd)
	if err != nil {
		return nonInteractiveFailure(result, exitInternalError, err)
	}
	provider, err := MakeDefaultProvider()
	if err != nil {
		return nonInteractiveFailure(result, exitInternalError, err)
	}
	budget, err := RuntimeBudgetFromEnv()
	if err != nil {
		return nonInteractiveFailure(result, exitInternalError, err)
	}
	runtime, err := budget.Controller()
	if err != nil {
		return nonInteractiveFailure(result, exitInternalError, err)
	}
	cfg := LoadAll(cwd)
	trace := TraceLoggerFromEnv(cwd, "")
	trace.Record("session_start", Metadata{"cwd": cwd, "sandbox": sandbox.Mode, "non_interactive": true})
	defer trace.Record("session_end", Metadata{"metrics": metrics.ToMap()})
	approval := NewApprovalPolicy(nil, false, envFlag("NANOCODE_APPROVAL_FAIL_CLOSED", true), trace.RecordApprovalEvent)
	var mcp *MCPManager
	if len(cfg.MCPServers) > 0 {
		mcp = NewMCPManager(cfg.MCPServers, &sandbox, func(request ApprovalRequest) (ApprovalDecision, error) { return approval.DecideRequest(request), nil })
		result.MCPErrors = mcp.StartAll(ctx)
		defer mcp.Shutdown(context.Background())
	}
	var hooks *HookRunner
	if len(cfg.Hooks) > 0 {
		hooks = NewHookRunner(cfg.Hooks, cwd, &sandbox, cancellation)
		hooks.SessionStart()
		defer hooks.SessionEnd()
	}
	store := NewSnapshotStore()
	registryOptions := RegistryOptions{Skills: cfg.Skills, Store: store, Sandbox: &sandbox, ApprovalPolicy: approval, Cancellation: cancellation}
	if mcp != nil {
		registryOptions.MCP = mcp
	}
	registry, err := MakeRegistry(registryOptions)
	if err != nil {
		return nonInteractiveFailure(result, exitInternalError, err)
	}
	messages := make([]map[string]any, 0, 1)
	PrepareAndAppendUserMessage(&messages, prompt, nil)
	taskID := trace.TaskStart(prompt)
	result.TaskID = &taskID
	metrics.RecordTaskStart()
	completed, runErr := RunAgentTurn(ctx, AgentTurnOptions{Registry: registry, Messages: &messages, SystemPrompt: BuildSystemPrompt(cwd, cfg.Skills), HookRunner: hooks, Store: store, Provider: provider, RenderMarkdown: func(text string) string { return text }, Writer: io.Discard, Metrics: metrics, Trace: trace, Runtime: runtime, Cancellation: cancellation, TaskID: taskID})
	if completed {
		metrics.RecordTaskCompleted()
	} else {
		metrics.RecordTaskAbandoned()
	}
	trace.TaskEnd(taskID, completed)
	result.OK, result.Result, result.Metrics = completed && runErr == nil, lastAssistantText(messages), metrics.ToMap()
	if termination := runtime.Termination(); termination != nil {
		result.Termination = termination.ToMap()
	}
	if runErr != nil {
		return nonInteractiveFailure(result, exitInternalError, runErr)
	}
	if result.OK {
		result.ExitCode = exitOK
		return result, exitOK
	}
	result.ExitCode = exitTaskFailed
	return result, exitTaskFailed
}

func nonInteractiveFailure(result nonInteractiveResult, code int, err error) (nonInteractiveResult, int) {
	result.OK = false
	result.Error = map[string]string{"type": stableErrorType(err), "message": err.Error()}
	result.ExitCode = code
	return result, code
}

func stableErrorType(err error) string {
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if err == nil {
		return ""
	}
	typeOf := reflect.TypeOf(err)
	for typeOf.Kind() == reflect.Pointer {
		typeOf = typeOf.Elem()
	}
	if typeOf.Name() != "" {
		return typeOf.Name()
	}
	return typeOf.String()
}

// runNonInteractiveIsolated 保护机器 JSON stdout，不让依赖或子进程的 fd 1 输出混入结果。
func runNonInteractiveIsolated(ctx context.Context, prompt, cwd string) (result nonInteractiveResult, code int) {
	restoreStdout, err := captureProcessStdout()
	if err != nil {
		result = nonInteractiveResult{Result: "", Metrics: (&Metrics{}).ToMap(), MCPErrors: []string{}}
		return nonInteractiveFailure(result, exitInternalError, err)
	}
	defer func() {
		if restoreErr := restoreStdout(); restoreErr != nil {
			result, code = nonInteractiveFailure(result, exitInternalError, restoreErr)
		}
	}()
	return RunNonInteractive(ctx, prompt, cwd)
}

// Main 组装 CLI 依赖并返回可供测试调用的进程退出码。
func Main(argv []string, stdin io.Reader, stdout, stderr io.Writer, cwd string) int {
	if len(argv) > 0 && argv[0] == "evals" {
		return RunEvalCLI(argv[1:], stdout, stderr)
	}
	arguments, err := parseCLIArguments(argv)
	if err != nil {
		printCLIUsageError(stderr, err)
		return exitUsageError
	}
	if arguments.Help {
		printCLIHelp(stdout)
		return exitOK
	}
	if arguments.Version {
		fmt.Fprintln(stdout, Version)
		return exitOK
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if arguments.Diagnose {
		report, code := ConfigurationDiagnosis(cwd)
		encoded, _ := json.Marshal(report)
		fmt.Fprintln(stdout, string(encoded))
		return code
	}
	if arguments.Prompt != nil {
		ctx, stop := mainSignalContext()
		defer stop()
		result, code := runNonInteractiveIsolated(ctx, *arguments.Prompt, cwd)
		result.ExitCode = code
		encoded, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			fmt.Fprintln(stdout, `{"ok":false,"error":{"type":"MarshalError"}}`)
			return exitInternalError
		}
		fmt.Fprintln(stdout, string(encoded))
		return code
	}
	ctx, stop := mainSignalContext()
	defer stop()
	closeInputOnCancel := false
	if inputFile, ok := stdin.(*os.File); ok && inputFile == os.Stdin {
		closeInputOnCancel = true
	}
	return runInteractiveInternal(ctx, stdin, stdout, stderr, cwd, closeInputOnCancel)
}

func main() { os.Exit(Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, "")) }

func runInteractive(runContext context.Context, stdin io.Reader, stdout, stderr io.Writer, cwd string) int {
	return runInteractiveInternal(runContext, stdin, stdout, stderr, cwd, false)
}

// runInteractiveInternal 仅在调用方明确允许时关闭输入以中断真实终端读取。
func runInteractiveInternal(runContext context.Context, stdin io.Reader, stdout, stderr io.Writer, cwd string, closeInputOnCancel bool) int {
	if runContext == nil {
		runContext = context.Background()
	}
	sandbox, err := SandboxPolicyFromEnv(cwd)
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return exitConfigurationError
	}
	provider, err := MakeDefaultProvider()
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return exitConfigurationError
	}
	budget, err := RuntimeBudgetFromEnv()
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return exitConfigurationError
	}
	sessionStore, err := SessionStoreFromEnv(cwd)
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return exitConfigurationError
	}
	saved, err := sessionStore.Load()
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return exitConfigurationError
	}
	sessionID := ""
	if saved != nil {
		sessionID, _ = saved.Metadata["trace_session_id"].(string)
	}
	trace := TraceLoggerFromEnv(cwd, sessionID)
	trace.Record("session_start", Metadata{"cwd": cwd, "sandbox": sandbox.Mode})
	defer trace.Record("session_end", Metadata{})
	cfg := LoadAll(cwd)
	cancellation := NewCancellationToken(runContext)
	defer cancellation.Cancel()
	var reader = bufio.NewReader(stdin)
	interactiveApproval := envFlag("NANOCODE_APPROVAL_INTERACTIVE", readerIsTerminal(stdin))
	approval := NewApprovalPolicy(func(request ApprovalRequest) (ApprovalDecision, error) {
		if !interactiveApproval {
			return ApprovalDecision{Decision: DecisionDeny, Reason: "non-interactive approval is unavailable"}, nil
		}
		return promptApproval(reader, stdout, request)
	}, interactiveApproval, envFlag("NANOCODE_APPROVAL_FAIL_CLOSED", true), trace.RecordApprovalEvent)
	var mcp *MCPManager
	mcpErrors := []string{}
	if len(cfg.MCPServers) > 0 {
		mcp = NewMCPManager(cfg.MCPServers, &sandbox, func(request ApprovalRequest) (ApprovalDecision, error) { return approval.DecideRequest(request), nil })
		mcpErrors = mcp.StartAll(context.Background())
		defer mcp.Shutdown(context.Background())
	}
	var hooks *HookRunner
	if len(cfg.Hooks) > 0 {
		hooks = NewHookRunner(cfg.Hooks, cwd, &sandbox, cancellation)
		hooks.SessionStart()
		defer hooks.SessionEnd()
	}
	store := NewSnapshotStore()
	registryOptions := RegistryOptions{Skills: cfg.Skills, Store: store, Sandbox: &sandbox, ApprovalPolicy: approval, Cancellation: cancellation}
	if mcp != nil {
		registryOptions.MCP = mcp
	}
	registry, err := MakeRegistry(registryOptions)
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return exitConfigurationError
	}
	metrics := &Metrics{}
	PrintStatus(cfg, mcp, mcpErrors, &sandbox, provider, metrics, stdout)
	ctx := NewCommandContext()
	ctx.Cfg, ctx.HookRunner, ctx.MCP, ctx.Registry, ctx.Store, ctx.Sandbox = &cfg, hooks, mcp, registry, store, &sandbox
	ctx.Provider, ctx.Metrics, ctx.SessionStore, ctx.Trace, ctx.Writer = provider, metrics, sessionStore, trace, stdout
	if saved != nil {
		ctx.Messages, ctx.PlanState = saved.Messages, saved.PlanState
	}
	checkpoint := func() error {
		return sessionStore.Save(ctx.Messages, ctx.PlanState, map[string]any{"trace_session_id": trace.SessionID, "metrics": metrics.ToMap()})
	}
	defer func() {
		if err := checkpoint(); err != nil {
			fmt.Fprintf(stderr, "Session checkpoint failed: %v\n", err)
		}
	}()

	for {
		if runContext.Err() != nil {
			return exitOK
		}
		fmt.Fprintln(stdout, Separator())
		fmt.Fprint(stdout, Bold+Blue+"❯"+Reset+" ")
		line, readErr := readInteractiveLine(runContext, reader, stdin, closeInputOnCancel)
		input := strings.TrimSpace(line)
		if readErr != nil && len(line) == 0 {
			if errors.Is(readErr, io.EOF) {
				return exitOK
			}
			if runContext.Err() != nil {
				return exitOK
			}
			fmt.Fprintf(stderr, "%v\n", readErr)
			return exitInternalError
		}
		fmt.Fprintln(stdout, Separator())
		if input == "" {
			if errors.Is(readErr, io.EOF) {
				return exitOK
			}
			continue
		}
		if HandleCommand(ctx, input) {
			if ctx.ShouldExit {
				return exitOK
			}
			continue
		}
		if hooks != nil {
			updated, denied := hooks.BeforePrompt(input)
			if denied != "" {
				fmt.Fprintf(stdout, "%s⏺ %s%s\n", Red, denied, Reset)
				continue
			}
			input = updated
		}
		PrepareAndAppendUserMessage(&ctx.Messages, input, &ctx.PlanState)
		if err := cancellation.Reset(); err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return exitInternalError
		}
		runtime, err := budget.Controller()
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return exitInternalError
		}
		taskID := trace.TaskStart(input)
		metrics.RecordTaskStart()
		if err := checkpoint(); err != nil {
			fmt.Fprintf(stderr, "Session checkpoint failed: %v\n", err)
		}
		completed, runErr := RunAgentTurn(runContext, AgentTurnOptions{Registry: registry, Messages: &ctx.Messages, SystemPrompt: BuildSystemPrompt(cwd, cfg.Skills), HookRunner: hooks, Store: store, Provider: provider, RenderMarkdown: RenderMarkdown, Writer: stdout, ToolPrinter: func(name string, args map[string]any, result string) {
			tool, _ := registry.Get(name)
			PrintToolResultWithParams(name, args, tool.Params, result, stdout)
		}, PlanState: &ctx.PlanState, Metrics: metrics, Trace: trace, Runtime: runtime, Cancellation: cancellation, TaskID: taskID, Checkpoint: checkpoint})
		if completed {
			metrics.RecordTaskCompleted()
		} else {
			metrics.RecordTaskAbandoned()
		}
		trace.TaskEnd(taskID, completed)
		if runErr != nil {
			trace.Record("session_error", Metadata{"error_summary": PayloadSummary(runErr.Error())})
			fmt.Fprintf(stderr, "%s⏺ Error: %v%s\n", Red, runErr, Reset)
		}
		if err := checkpoint(); err != nil {
			fmt.Fprintf(stderr, "Session checkpoint failed: %v\n", err)
		}
		if errors.Is(readErr, io.EOF) {
			return exitOK
		}
	}
}

func promptApproval(reader *bufio.Reader, writer io.Writer, request ApprovalRequest) (ApprovalDecision, error) {
	kinds := make([]string, 0, 2)
	if len(request.SideEffects.WriteArgs) > 0 || request.SideEffects.Mutating {
		kinds = append(kinds, "modify local files")
	}
	if request.SideEffects.External {
		kinds = append(kinds, "run an external action")
	}
	if request.SideEffects.Network {
		kinds = append(kinds, "use the network")
	}
	target := ""
	if len(request.Targets) > 0 {
		target = " targets: " + strings.Join(request.Targets, ", ")
	}
	fmt.Fprintf(writer, "%s%s⏺ Approval required:%s %s will %s.%s\n", Bold, Red, Reset, request.ToolName, strings.Join(kinds, "; "), target)
	for {
		fmt.Fprint(writer, "Approve [o]nce, [s]ession, or [d]eny? ")
		answer, err := reader.ReadString('\n')
		answer = strings.ToLower(strings.TrimSpace(answer))
		switch answer {
		case "o", "once":
			return ApprovalDecision{Decision: DecisionOnce}, nil
		case "s", "session":
			return ApprovalDecision{Decision: DecisionSession}, nil
		case "", "d", "deny":
			return ApprovalDecision{Decision: DecisionDeny, Reason: "denied by user"}, nil
		}
		if err != nil {
			return ApprovalDecision{Decision: DecisionDeny, Reason: "approval input unavailable"}, nil
		}
		fmt.Fprintln(writer, "Please enter once, session, or deny.")
	}
}
