package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
)

// CommandContext 保存命令执行所需的可变会话状态与依赖。
type CommandContext struct {
	Messages     []map[string]any
	ShouldExit   bool
	Cfg          *NanocodeConfig
	HookRunner   *HookRunner
	MCP          *MCPManager
	Registry     *ToolRegistry
	Store        SnapshotRecorder
	Sandbox      *SandboxPolicy
	Provider     ModelProvider
	PlanState    PlanState
	SessionStore *SessionStore
	Metrics      *Metrics
	Trace        *TraceLogger
	Writer       io.Writer
}

// NewCommandContext 返回可直接使用的空命令上下文。
func NewCommandContext() *CommandContext {
	return &CommandContext{Messages: []map[string]any{}, PlanState: NewPlanState()}
}

type commandHandler func(*CommandContext, string)

var commandHandlers = map[string]commandHandler{
	"/q":       quitCommand,
	"/c":       clearCommand,
	"/plan":    planCommand,
	"/compact": compactCommand,
	"/save":    saveCommand,
	"/restore": restoreCommand,
	"/undo":    undoCommand,
	"/diff":    diffCommand,
	"/status":  statusCommand,
	"/skills":  skillsCommand,
	"/hooks":   hooksCommand,
	"/trace":   traceCommand,
	"/skill":   skillCommand,
}

// HandleCommand 处理已注册的斜杠命令；普通输入和未知命令返回 false。
func HandleCommand(ctx *CommandContext, userInput string) bool {
	if ctx == nil || !strings.HasPrefix(userInput, "/") {
		return false
	}
	name, args := userInput, ""
	if index := strings.IndexFunc(userInput, unicode.IsSpace); index >= 0 {
		name = userInput[:index]
		args = strings.TrimLeftFunc(userInput[index:], unicode.IsSpace)
	}
	handler, found := commandHandlers[name]
	if !found {
		return false
	}
	handler(ctx, args)
	return true
}

func quitCommand(ctx *CommandContext, _ string) { ctx.ShouldExit = true }

func clearCommand(ctx *CommandContext, _ string) {
	ctx.Messages = []map[string]any{}
	ctx.PlanState = NewPlanState()
	if ctx.Store != nil {
		ctx.Store.Clear()
	}
	if ctx.SessionStore != nil {
		if err := ctx.SessionStore.Clear(); err != nil {
			commandError(ctx, "Cannot clear session: "+err.Error())
			return
		}
	}
	commandSuccess(ctx, "Cleared conversation")
}

func planCommand(ctx *CommandContext, args string) {
	switch strings.ToLower(strings.TrimSpace(args)) {
	case "abandon":
		ctx.PlanState.Status = "abandoned"
		ctx.PlanState.Reason = "abandoned by user"
	case "complete":
		ctx.PlanState.Status = "completed"
		ctx.PlanState.Reason = "completed by user"
	}
	fmt.Fprintln(ctx.output(), FormatPlan(ctx.PlanState))
}

func compactCommand(ctx *CommandContext, _ string) {
	before := len(ctx.Messages)
	ctx.Messages = MaybeCompress(ctx.Messages, CompressOptions{Force: true, KeepRecentTurns: 2})
	commandSuccess(ctx, fmt.Sprintf("Compacted conversation: %d -> %d messages", before, len(ctx.Messages)))
}

func saveCommand(ctx *CommandContext, _ string) {
	if ctx.SessionStore == nil {
		commandError(ctx, "Session persistence is not configured")
		return
	}
	if err := ctx.SessionStore.Save(ctx.Messages, ctx.PlanState); err != nil {
		commandError(ctx, "Cannot save session: "+err.Error())
		return
	}
	commandSuccess(ctx, "Session saved")
}

func restoreCommand(ctx *CommandContext, _ string) {
	if ctx.SessionStore == nil {
		commandError(ctx, "Session persistence is not configured")
		return
	}
	state, err := ctx.SessionStore.Load()
	if err != nil {
		commandError(ctx, "Cannot restore session: "+err.Error())
		return
	}
	if state == nil {
		commandError(ctx, "No saved session found")
		return
	}
	ctx.Messages = state.Messages
	ctx.PlanState = state.PlanState
	commandSuccess(ctx, "Session restored")
}

func undoCommand(ctx *CommandContext, _ string) {
	if ctx.Registry == nil {
		commandError(ctx, "Registry is not ready")
		return
	}
	fmt.Fprintln(ctx.output(), ctx.Registry.Run("undo", map[string]any{}))
}

func diffCommand(ctx *CommandContext, args string) {
	path := strings.TrimSpace(args)
	if path == "" {
		commandError(ctx, "Usage: /diff <path>")
		return
	}
	if ctx.Registry == nil {
		commandError(ctx, "Registry is not ready")
		return
	}
	fmt.Fprintln(ctx.output(), ctx.Registry.Run("diff", map[string]any{"path": path}))
}

func statusCommand(ctx *CommandContext, _ string) {
	if ctx.Cfg == nil {
		commandError(ctx, "Configuration is not ready")
		return
	}
	PrintStatus(*ctx.Cfg, ctx.MCP, nil, ctx.Sandbox, ctx.Provider, ctx.Metrics, ctx.output())
}

func skillsCommand(ctx *CommandContext, _ string) {
	if ctx.Cfg == nil {
		commandError(ctx, "Configuration is not ready")
		return
	}
	fmt.Fprintln(ctx.output(), ListSkillsText(ctx.Cfg.Skills))
}

func hooksCommand(ctx *CommandContext, _ string) {
	if ctx.Cfg == nil {
		commandError(ctx, "Configuration is not ready")
		return
	}
	fmt.Fprintln(ctx.output(), ListHooksText(ctx.Cfg.Hooks))
}

func traceCommand(ctx *CommandContext, args string) {
	trimmed := strings.TrimSpace(args)
	first := trimmed
	remainder := ""
	if index := strings.IndexFunc(trimmed, unicode.IsSpace); index >= 0 {
		first = trimmed[:index]
		remainder = strings.TrimSpace(trimmed[index:])
	}
	failuresOnly := first == "failures"
	path := trimmed
	if failuresOnly {
		path = remainder
	}
	if path == "" && ctx.Trace != nil {
		path = ctx.Trace.Path
	}
	if path == "" {
		commandError(ctx, "Usage: /trace [failures] [path]")
		return
	}
	replay, err := LoadTraceReplay(path)
	if err != nil {
		commandError(ctx, "Cannot read trace: "+err.Error())
		return
	}
	if failuresOnly {
		fmt.Fprintln(ctx.output(), FormatFailureTimeline(replay))
		return
	}
	fmt.Fprintln(ctx.output(), FormatTraceReplay(replay))
}

func skillCommand(ctx *CommandContext, args string) {
	name := strings.TrimSpace(args)
	if name == "" {
		commandError(ctx, "Usage: /skill <name>")
		return
	}
	if ctx.Cfg == nil {
		commandError(ctx, "Configuration is not ready")
		return
	}
	var match *NormalizedSkill
	for index := range ctx.Cfg.Skills {
		skill := &ctx.Cfg.Skills[index]
		if skill.Name == name || skill.ID == name {
			match = skill
			break
		}
	}
	if match == nil {
		commandError(ctx, "Skill not found: "+name)
		return
	}
	body, err := LoadSkillBody(match.Path)
	if err != nil {
		commandError(ctx, "Cannot load skill: "+err.Error())
		return
	}
	ctx.Messages = append(ctx.Messages, map[string]any{"role": "user", "content": "Use this skill:\n\n" + body})
	commandSuccess(ctx, "Loaded skill: "+match.Name)
}

func (ctx *CommandContext) output() io.Writer {
	if ctx.Writer != nil {
		return ctx.Writer
	}
	return os.Stdout
}

func commandSuccess(ctx *CommandContext, message string) {
	fmt.Fprintf(ctx.output(), "%s⏺ %s%s\n", Green, message, Reset)
}

func commandError(ctx *CommandContext, message string) {
	fmt.Fprintf(ctx.output(), "%s⏺ %s%s\n", Red, message, Reset)
}
