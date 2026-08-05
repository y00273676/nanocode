package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	exitOK                 = 0
	exitInternalError      = 1
	exitUsageError         = 2
	exitConfigurationError = 3
	exitTaskFailed         = 4
)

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
	useBubbleTea := interactiveTerminal(stdin) && interactiveTerminal(stdout)
	interactiveApproval := envFlag("NANOCODE_APPROVAL_INTERACTIVE", readerIsTerminal(stdin))
	var tuiApprovals *tuiApprovalBridge
	if useBubbleTea {
		interactiveApproval = true
		tuiApprovals = newTUIApprovalBridge()
	}
	approval := NewApprovalPolicy(func(request ApprovalRequest) (ApprovalDecision, error) {
		if tuiApprovals != nil {
			return tuiApprovals.Request(runContext, request)
		}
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
	subagent := NewSubagentRunner(SubagentRunnerOptions{
		CWD: cwd, Skills: cfg.Skills, Sandbox: &sandbox, ApprovalPolicy: approval,
		ProviderFactory: MakeDefaultProvider, Trace: trace,
	})
	registryOptions := RegistryOptions{
		Skills: cfg.Skills, Store: store, Sandbox: &sandbox, ApprovalPolicy: approval,
		Cancellation: cancellation, Subagent: subagent,
	}
	if mcp != nil {
		registryOptions.MCP = mcp
	}
	registry, err := MakeRegistry(registryOptions)
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return exitConfigurationError
	}
	metrics := &Metrics{}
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
	if useBubbleTea {
		return runBubbleTeaInteractive(runContext, stdin, stdout, cwd, ctx, budget, cancellation, checkpoint, tuiApprovals, mcpErrors)
	}
	PrintStatus(cfg, mcp, mcpErrors, &sandbox, provider, metrics, stdout)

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

// interactiveTerminal 报告输入或输出是否连接到可交互终端。
func interactiveTerminal(value any) bool {
	reader, ok := value.(io.Reader)
	return ok && readerIsTerminal(reader)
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
