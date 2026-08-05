package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultHookTimeout = 30 * time.Second

// ListHooksText 生成人类可读的 hook 配置列表。
func ListHooksText(hooks []NormalizedHook) string {
	if len(hooks) == 0 {
		return "No hooks found."
	}

	var lines []string
	for _, hook := range hooks {
		matcher := ""
		if hook.Matcher != "" {
			matcher = " | matcher=" + hook.Matcher
		}
		cwd := hook.CWD
		if cwd == "" {
			cwd = "-"
		}
		timeout := hook.Timeout
		if timeout == 0 {
			timeout = defaultHookTimeout
		}
		lines = append(lines,
			fmt.Sprintf("  %s [%s] — %s%s", hook.Event, hook.Source, hook.Command, matcher),
			fmt.Sprintf("    cwd=%s timeout=%s fail_closed=%t", cwd, formatHookTimeout(timeout), hook.FailClosed),
		)
	}
	return strings.Join(lines, "\n")
}

func formatHookTimeout(timeout time.Duration) string {
	return strconv.FormatFloat(timeout.Seconds(), 'f', -1, 64)
}

// HookRunner 执行已归一化的 hook，并统一各 provider 的输入输出约定。
type HookRunner struct {
	hooks        []NormalizedHook
	projectCWD   string
	sandbox      *SandboxPolicy
	cancellation *CancellationToken

	mu     sync.Mutex
	warned bool
}

// NewHookRunner 创建 hook 运行器。cancellation 为 nil 时仅受单个 hook 超时控制。
func NewHookRunner(hooks []NormalizedHook, projectCWD string, sandbox *SandboxPolicy, cancellations ...*CancellationToken) *HookRunner {
	var cancellation *CancellationToken
	if len(cancellations) > 0 {
		cancellation = cancellations[0]
	}
	return &HookRunner{
		hooks:        append([]NormalizedHook(nil), hooks...),
		projectCWD:   projectCWD,
		sandbox:      sandbox,
		cancellation: cancellation,
	}
}

func bindingMatchValue(binding HookBinding, tool Tool, args map[string]any) string {
	if binding.MatchLiteral != "" {
		return binding.MatchLiteral
	}
	if binding.MatchArg != "" {
		if value, ok := args[binding.MatchArg]; ok {
			return fmt.Sprint(value)
		}
		return ""
	}
	return tool.Name
}

func bindingPayload(binding HookBinding, tool Tool, args map[string]any, projectCWD string, result any) map[string]any {
	switch binding.Event {
	case "before_shell":
		return map[string]any{"command": hookArgument(args, "cmd"), "cwd": projectCWD}
	case "before_read":
		return map[string]any{"path": hookArgument(args, "path"), "tool": tool.Name}
	case "before_mcp":
		return map[string]any{"tool": tool.Name, "input": args}
	case "after_shell":
		return map[string]any{"command": hookArgument(args, "cmd"), "output": result}
	case "after_edit":
		return map[string]any{"path": hookArgument(args, "path"), "tool": tool.Name}
	case "after_mcp":
		return map[string]any{"tool": tool.Name, "input": args, "result": result}
	default:
		return map[string]any{"tool": tool.Name, "input": args, "result": result}
	}
}

func hookArgument(args map[string]any, name string) any {
	if value, ok := args[name]; ok {
		return value
	}
	return ""
}

func (r *HookRunner) matching(event, matchValue string) []NormalizedHook {
	matched := make([]NormalizedHook, 0)
	for _, hook := range r.hooks {
		if hook.Event == event && MatcherMatches(hook.Matcher, matchValue) {
			matched = append(matched, hook)
		}
	}
	return matched
}

func normalizeHookResult(stdout string) map[string]any {
	text := strings.TrimSpace(stdout)
	if text == "" {
		return nil
	}

	var parsed any
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if err := decoder.Decode(&parsed); err != nil {
		return map[string]any{"agent_message": text}
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return map[string]any{"agent_message": text}
	}
	switch value := parsed.(type) {
	case map[string]any:
		return value
	case string:
		return map[string]any{"agent_message": value}
	default:
		return map[string]any{"agent_message": pythonJSONDumps(value)}
	}
}

func pythonJSONDumps(value any) string {
	switch item := value.(type) {
	case nil:
		return "null"
	case bool:
		if item {
			return "true"
		}
		return "false"
	case json.Number:
		return item.String()
	case string:
		return strconv.QuoteToASCII(item)
	case []any:
		parts := make([]string, len(item))
		for index, child := range item {
			parts[index] = pythonJSONDumps(child)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(item))
		for key := range item {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			parts = append(parts, strconv.QuoteToASCII(key)+": "+pythonJSONDumps(item[key]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	default:
		encoded, _ := json.Marshal(item)
		return string(encoded)
	}
}

func hookDenial(message string) map[string]any {
	return map[string]any{"permission": "deny", "agent_message": message}
}

func (r *HookRunner) warnUntrusted() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.warned {
		return
	}
	fmt.Fprintln(os.Stdout, "\x1b[33m⏺ hooks disabled; set NANOCODE_TRUST_HOOKS=1 to enable\x1b[0m")
	r.warned = true
}

func (r *HookRunner) hookContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	parent := context.Background()
	if r.cancellation != nil {
		parent = r.cancellation.Context()
	}
	return context.WithTimeout(parent, timeout)
}

func (r *HookRunner) commandFor(hook NormalizedHook) (*exec.Cmd, error) {
	cwd := hook.CWD
	if cwd == "" {
		cwd = r.projectCWD
	}
	env := os.Environ()
	argv := []string{"/bin/sh", "-c", hook.Command}
	var childConfig ChildProcessConfig

	if r.sandbox != nil {
		if err := r.sandbox.CheckCommand(hook.Command); err != nil {
			return nil, err
		}
		if r.sandbox.Enabled() {
			config, err := r.sandbox.ChildProcessConfig(cwd, env, nil, true)
			if err != nil {
				return nil, err
			}
			cwd = config.CWD
			env = config.Env
			childConfig = config
		}
		if strings.ToLower(strings.TrimSpace(r.sandbox.OSIsolation)) != "none" {
			argv = []string{"/bin/sh", "-lc", hook.Command}
			wrapped, active, err := r.sandbox.WrapOSCommand(argv, cwd, env)
			if err != nil {
				return nil, err
			}
			if active {
				argv = wrapped
			}
		}
	}
	var err error
	argv, err = childConfig.WrapCommand(argv)
	if err != nil {
		return nil, err
	}

	command := exec.Command(argv[0], argv[1:]...)
	command.Dir = cwd
	command.Env = env
	configureProcessGroup(command)
	return command, nil
}

func (r *HookRunner) runOne(hook NormalizedHook, payload map[string]any) map[string]any {
	if os.Getenv("NANOCODE_TRUST_HOOKS") != "1" {
		r.warnUntrusted()
		return nil
	}

	command, err := r.commandFor(hook)
	if err != nil {
		var unavailable *OSIsolationUnavailable
		if errors.As(err, &unavailable) {
			return hookDenial(err.Error())
		}
		var resourceUnavailable *ResourceLimitUnavailable
		if errors.As(err, &resourceUnavailable) {
			return hookDenial(err.Error())
		}
		var violation *SandboxViolation
		if errors.As(err, &violation) && !hook.FailClosed {
			return nil
		}
		if hook.FailClosed {
			return hookDenial(err.Error())
		}
		return nil
	}

	input, err := json.Marshal(payload)
	if err != nil {
		if hook.FailClosed {
			return hookDenial(err.Error())
		}
		return nil
	}
	var stdout, stderr bytes.Buffer
	command.Stdin = bytes.NewReader(input)
	command.Stdout = &stdout
	command.Stderr = &stderr

	timeout := hook.Timeout
	if timeout == 0 {
		timeout = defaultHookTimeout
	}
	ctx, cancel := r.hookContext(timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		if hook.FailClosed {
			return hookDenial(hookContextMessage(err))
		}
		return nil
	}

	if err := command.Start(); err != nil {
		if hook.FailClosed {
			return hookDenial(err.Error())
		}
		return nil
	}
	processToken := NewCancellationToken(ctx)
	processToken.RegisterProcess(command.Process)
	err = command.Wait()
	processToken.UnregisterProcess(command.Process)

	if ctxErr := ctx.Err(); ctxErr != nil {
		if hook.FailClosed {
			return hookDenial(hookContextMessage(ctxErr))
		}
		return nil
	}
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) && exitError.ExitCode() == 2 {
			message := stderr.String()
			if message == "" {
				message = "hook denied"
			}
			return hookDenial(message)
		}
		if hook.FailClosed {
			message := stderr.String()
			if message == "" {
				if errors.As(err, &exitError) {
					message = fmt.Sprintf("hook exit %d", exitError.ExitCode())
				} else {
					message = err.Error()
				}
			}
			return hookDenial(message)
		}
	}
	return normalizeHookResult(stdout.String())
}

func hookContextMessage(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "hook timed out"
	}
	return err.Error()
}

// Run 执行匹配事件的 hooks，并按加载顺序合并结果。
func (r *HookRunner) Run(event string, payload map[string]any, matchValue string) map[string]any {
	merged := make(map[string]any)
	input := make(map[string]any, len(payload)+2)
	for key, value := range payload {
		input[key] = value
	}
	input["event"] = event
	input["cwd"] = r.projectCWD

	for _, hook := range r.matching(event, matchValue) {
		result := r.runOne(hook, input)
		for key, value := range result {
			merged[key] = value
		}
		if result["permission"] == "deny" {
			break
		}
	}
	return merged
}

// SessionStart 触发会话开始事件。
func (r *HookRunner) SessionStart() {
	r.Run("session_start", map[string]any{"cwd": r.projectCWD}, "")
}

// SessionEnd 触发会话结束事件。
func (r *HookRunner) SessionEnd() {
	r.Run("session_end", map[string]any{"cwd": r.projectCWD}, "")
}

// BeforePrompt 运行 prompt hooks，并返回改写后的 prompt 或拒绝原因。
func (r *HookRunner) BeforePrompt(prompt string) (string, string) {
	result := r.Run("user_prompt_submit", map[string]any{"prompt": prompt, "cwd": r.projectCWD}, prompt)
	if result["permission"] == "deny" {
		return prompt, firstString(result, "agent_message", "user_message", "denied by hook")
	}
	if updated := firstString(result, "prompt", "updatedPrompt", ""); updated != "" {
		return updated, ""
	}
	return prompt, ""
}

func firstString(values map[string]any, first, second, fallback string) string {
	if value, ok := values[first].(string); ok && value != "" {
		return value
	}
	if value, ok := values[second].(string); ok && value != "" {
		return value
	}
	return fallback
}

func (r *HookRunner) runDeclaredHooks(bindings []HookBinding, tool Tool, args map[string]any, result any) string {
	for _, binding := range bindings {
		payload := bindingPayload(binding, tool, args, r.projectCWD, result)
		hookResult := r.Run(binding.Event, payload, bindingMatchValue(binding, tool, args))
		if hookResult["permission"] == "deny" {
			if message, ok := hookResult["agent_message"].(string); ok && message != "" {
				return message
			}
			return "denied by hook"
		}
	}
	return ""
}

// BeforeTool 先执行工具声明的专用 hook，再执行通用 pre_tool_use hook。
func (r *HookRunner) BeforeTool(tool Tool, args map[string]any) (map[string]any, string) {
	if denial := r.runDeclaredHooks(tool.BeforeHooks, tool, args, ""); denial != "" {
		return nil, denial
	}
	result := r.Run("pre_tool_use", map[string]any{"tool": tool.Name, "input": args}, tool.Name)
	if result["permission"] == "deny" {
		if message, ok := result["agent_message"].(string); ok && message != "" {
			return nil, message
		}
		return nil, "denied by hook"
	}
	if updated, ok := result["updatedInput"].(map[string]any); ok && len(updated) > 0 {
		return updated, ""
	}
	if updated, ok := result["input"].(map[string]any); ok {
		return updated, ""
	}
	return args, ""
}

// AfterTool 触发通用、声明式及失败专用的工具后置 hooks。
func (r *HookRunner) AfterTool(tool Tool, args map[string]any, result any) {
	payload := map[string]any{"tool": tool.Name, "input": args, "result": result}
	r.Run("post_tool_use", payload, tool.Name)
	r.runDeclaredHooks(tool.AfterHooks, tool, args, result)
	failure := ToolResultIsFailure(result)
	if toolResult, ok := result.(ToolResult); ok {
		failure = toolResult.IsFailure()
	}
	if failure {
		failurePayload := map[string]any{"tool": tool.Name, "input": args, "result": result, "error": result}
		r.Run("post_tool_use_failure", failurePayload, tool.Name)
	}
}
