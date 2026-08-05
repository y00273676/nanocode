package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// tuiApprovalBridge 将后台工具审批请求交给 Bubble Tea 主循环展示和响应。
type tuiApprovalBridge struct {
	events chan tea.Msg
	done   chan struct{}
	once   sync.Once
}

func newTUIApprovalBridge() *tuiApprovalBridge {
	return &tuiApprovalBridge{events: make(chan tea.Msg, 8), done: make(chan struct{})}
}

var errTUIClosed = errors.New("interactive session closed")

var tuiANSIPattern = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)

// Close 停止审批事件等待，并拒绝在会话结束后到达的新请求。
func (bridge *tuiApprovalBridge) Close() {
	if bridge == nil {
		return
	}
	bridge.once.Do(func() { close(bridge.done) })
}

func (bridge *tuiApprovalBridge) Request(ctx context.Context, request ApprovalRequest) (ApprovalDecision, error) {
	if bridge == nil {
		return ApprovalDecision{Decision: DecisionDeny, Reason: "interactive approval is unavailable"}, nil
	}
	select {
	case <-bridge.done:
		return ApprovalDecision{Decision: DecisionDeny, Reason: errTUIClosed.Error()}, errTUIClosed
	default:
	}
	reply := make(chan ApprovalDecision, 1)
	message := tuiApprovalRequestMsg{request: request, reply: reply}
	select {
	case bridge.events <- message:
	case <-ctx.Done():
		return ApprovalDecision{Decision: DecisionDeny, Reason: "task cancelled"}, ctx.Err()
	case <-bridge.done:
		return ApprovalDecision{Decision: DecisionDeny, Reason: errTUIClosed.Error()}, errTUIClosed
	}
	select {
	case decision := <-reply:
		return decision, nil
	case <-ctx.Done():
		return ApprovalDecision{Decision: DecisionDeny, Reason: "task cancelled"}, ctx.Err()
	case <-bridge.done:
		return ApprovalDecision{Decision: DecisionDeny, Reason: errTUIClosed.Error()}, errTUIClosed
	}
}

type tuiApprovalRequestMsg struct {
	request ApprovalRequest
	reply   chan<- ApprovalDecision
}

type tuiTaskFinishedMsg struct {
	completed bool
	response  string
	tools     []tuiToolEvent
	err       error
}

type tuiCommandFinishedMsg struct {
	output string
	exit   bool
}

type tuiToolEvent struct {
	name    string
	preview string
	result  string
}

// tuiEntry 保留未渲染的会话内容，窗口尺寸变化时可以重新排版。
type tuiEntry struct {
	kind string
	text string
}

// tuiRunner 将既有 agent 生命周期包装为 Bubble Tea 命令，避免 UI 阻塞模型和工具调用。
type tuiRunner struct {
	ctx          context.Context
	command      *CommandContext
	budget       RuntimeBudget
	cancellation *CancellationToken
	checkpoint   func() error
	cwd          string
}

func (runner tuiRunner) runPrompt(input string) tea.Cmd {
	return func() tea.Msg {
		if runner.command == nil {
			return tuiTaskFinishedMsg{err: errors.New("interactive session is unavailable")}
		}
		if runner.command.HookRunner != nil {
			updated, denied := runner.command.HookRunner.BeforePrompt(input)
			if denied != "" {
				return tuiTaskFinishedMsg{response: denied}
			}
			input = updated
		}
		PrepareAndAppendUserMessage(&runner.command.Messages, input, &runner.command.PlanState)
		if err := runner.cancellation.Reset(); err != nil {
			return tuiTaskFinishedMsg{err: err}
		}
		runtime, err := runner.budget.Controller()
		if err != nil {
			return tuiTaskFinishedMsg{err: err}
		}
		taskID := runner.command.Trace.TaskStart(input)
		runner.command.Metrics.RecordTaskStart()
		if err := runner.checkpoint(); err != nil {
			return tuiTaskFinishedMsg{err: fmt.Errorf("session checkpoint: %w", err)}
		}
		tools := make([]tuiToolEvent, 0)
		completed, runErr := RunAgentTurn(runner.ctx, AgentTurnOptions{
			Registry: runner.command.Registry, Messages: &runner.command.Messages,
			SystemPrompt: BuildSystemPrompt(runner.cwd, runner.command.Cfg.Skills), HookRunner: runner.command.HookRunner,
			Store: runner.command.Store, Provider: runner.command.Provider, RenderMarkdown: func(text string) string { return text },
			Writer: io.Discard, ToolPrinter: func(name string, args map[string]any, result string) {
				tool, _ := runner.command.Registry.Get(name)
				preview := truncateText(toolPreviewValue(args, tool.Params), 50)
				first, _, _ := strings.Cut(result, "\n")
				tools = append(tools, tuiToolEvent{name: name, preview: preview, result: truncateText(first, 90)})
			},
			PlanState: &runner.command.PlanState, Metrics: runner.command.Metrics, Trace: runner.command.Trace,
			Runtime: runtime, Cancellation: runner.cancellation, TaskID: taskID, Checkpoint: runner.checkpoint,
		})
		if completed {
			runner.command.Metrics.RecordTaskCompleted()
		} else {
			runner.command.Metrics.RecordTaskAbandoned()
		}
		runner.command.Trace.TaskEnd(taskID, completed)
		if runErr != nil {
			runner.command.Trace.Record("session_error", Metadata{"error_summary": PayloadSummary(runErr.Error())})
		}
		if err := runner.checkpoint(); err != nil && runErr == nil {
			runErr = fmt.Errorf("session checkpoint: %w", err)
		}
		return tuiTaskFinishedMsg{completed: completed, response: lastAssistantText(runner.command.Messages), tools: tools, err: runErr}
	}
}

func (runner tuiRunner) runCommand(input string) tea.Cmd {
	return func() tea.Msg {
		var output bytes.Buffer
		runner.command.Writer = &output
		HandleCommand(runner.command, input)
		return tuiCommandFinishedMsg{output: tuiANSIPattern.ReplaceAllString(output.String(), ""), exit: runner.command.ShouldExit}
	}
}

var tuiPalette = struct {
	brand, accent, muted, panel, text, success, warning, danger lipgloss.Color
}{
	brand: lipgloss.Color("63"), accent: lipgloss.Color("86"), muted: lipgloss.Color("241"),
	panel: lipgloss.Color("238"), text: lipgloss.Color("255"), success: lipgloss.Color("42"),
	warning: lipgloss.Color("214"), danger: lipgloss.Color("203"),
}

var (
	tuiBrandStyle    = lipgloss.NewStyle().Bold(true).Foreground(tuiPalette.brand)
	tuiMutedStyle    = lipgloss.NewStyle().Foreground(tuiPalette.muted)
	tuiBodyStyle     = lipgloss.NewStyle().Foreground(tuiPalette.text)
	tuiPanelStyle    = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(tuiPalette.panel).Padding(0, 1)
	tuiInputStyle    = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(tuiPalette.brand).Padding(0, 1)
	tuiApprovalStyle = lipgloss.NewStyle().Border(lipgloss.DoubleBorder()).BorderForeground(tuiPalette.warning).Padding(0, 1)
)

// tuiModel 组合官方 Bubbles 组件：viewport 显示可滚动会话、textarea 管理 Unicode 编辑、spinner 显示后台运行。
type tuiModel struct {
	runner    tuiRunner
	approvals *tuiApprovalBridge
	entries   []tuiEntry
	pending   *tuiApprovalRequestMsg
	busy      bool
	status    string
	width     int
	height    int
	modelName string
	workspace string

	viewport viewport.Model
	input    textarea.Model
	spinner  spinner.Model
}

func newTUIModel(runner tuiRunner, approvals *tuiApprovalBridge, mcpErrors []string) tuiModel {
	modelName := "default"
	if runner.command != nil && runner.command.Provider != nil {
		modelName = runner.command.Provider.ModelName()
	}
	input := textarea.New()
	input.Prompt = "› "
	input.Placeholder = "Describe the change you want to make…"
	input.ShowLineNumbers = false
	input.CharLimit = 0
	input.MaxHeight = 4
	input.SetHeight(2)
	input.FocusedStyle.Prompt = tuiBrandStyle
	input.FocusedStyle.CursorLine = lipgloss.NewStyle()
	input.FocusedStyle.Placeholder = tuiMutedStyle
	input.BlurredStyle = input.FocusedStyle
	input.Focus()

	activity := spinner.New(spinner.WithSpinner(spinner.MiniDot))
	activity.Style = lipgloss.NewStyle().Foreground(tuiPalette.accent)
	entries := []tuiEntry{{kind: "system", text: "Ready when you are. Ask for a change, inspect the workspace, or use a slash command."}}
	for _, message := range mcpErrors {
		entries = append(entries, tuiEntry{kind: "error", text: "MCP " + message})
	}
	model := tuiModel{
		runner: runner, approvals: approvals, entries: entries, status: "Ready", width: 80, height: 24,
		modelName: modelName, workspace: filepath.Base(runner.cwd), viewport: viewport.New(76, 12), input: input, spinner: activity,
	}
	model.layout()
	model.refreshConversation(true)
	return model
}

func (model tuiModel) Init() tea.Cmd {
	return tea.Batch(waitForTUIEvent(model.approvals), model.input.Focus())
}

func waitForTUIEvent(approvals *tuiApprovalBridge) tea.Cmd {
	return func() tea.Msg {
		if approvals == nil {
			return nil
		}
		select {
		case message := <-approvals.events:
			return message
		case <-approvals.done:
			return nil
		}
	}
}

func (model tuiModel) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	switch message := message.(type) {
	case tea.WindowSizeMsg:
		model.width, model.height = message.Width, message.Height
		model.layout()
		model.refreshConversation(false)
		return model, nil
	case spinner.TickMsg:
		var command tea.Cmd
		model.spinner, command = model.spinner.Update(message)
		if model.busy {
			return model, command
		}
		return model, nil
	case tuiApprovalRequestMsg:
		model.pending = &message
		model.status = "Approval needed"
		model.input.Blur()
		return model, waitForTUIEvent(model.approvals)
	case tuiTaskFinishedMsg:
		model.busy = false
		model.status = "Ready"
		for _, tool := range message.tools {
			line := tool.name
			if tool.preview != "" {
				line += "  " + tool.preview
			}
			if tool.result != "" {
				line += "\n" + tool.result
			}
			model.addEntry("tool", line)
		}
		if message.err != nil {
			model.addEntry("error", "Error: "+message.err.Error())
		} else if message.response != "" {
			model.addEntry("assistant", message.response)
		} else if !message.completed {
			model.addEntry("error", "Task ended before completion.")
		}
		return model, model.input.Focus()
	case tuiCommandFinishedMsg:
		model.busy = false
		model.status = "Ready"
		if message.output != "" {
			model.addEntry("system", strings.TrimSpace(message.output))
		}
		if message.exit {
			return model, tea.Quit
		}
		return model, model.input.Focus()
	case tea.KeyMsg:
		if model.pending != nil {
			return model.respondToApproval(message)
		}
		return model.handleKey(message)
	case tea.MouseMsg:
		var command tea.Cmd
		model.viewport, command = model.viewport.Update(message)
		return model, command
	}
	return model, nil
}

func (model tuiModel) handleKey(message tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch message.Type {
	case tea.KeyCtrlC:
		if model.busy {
			if model.runner.cancellation != nil {
				model.runner.cancellation.Cancel()
			}
			model.status = "Cancelling…"
			return model, nil
		}
		return model, tea.Quit
	case tea.KeyCtrlD:
		if !model.busy && model.input.Value() == "" {
			return model, tea.Quit
		}
	case tea.KeyPgUp:
		model.viewport.PageUp()
		return model, nil
	case tea.KeyPgDown:
		model.viewport.PageDown()
		return model, nil
	case tea.KeyEnter:
		if model.busy {
			return model, nil
		}
		return model.submit()
	case tea.KeyTab:
		if suggestion := tuiSlashSuggestion([]rune(model.input.Value())); suggestion != "" {
			model.input.SetValue(suggestion)
			model.input.CursorEnd()
		}
		return model, nil
	}
	if model.busy {
		return model, nil
	}
	var command tea.Cmd
	model.input, command = model.input.Update(message)
	return model, command
}

func (model tuiModel) submit() (tea.Model, tea.Cmd) {
	input := strings.TrimSpace(model.input.Value())
	if input == "" {
		return model, nil
	}
	model.input.Reset()
	model.addEntry("user", input)
	model.busy = true
	model.status = "Working"
	if tuiKnownCommand(input) {
		return model, tea.Batch(model.runner.runCommand(input), model.spinner.Tick)
	}
	return model, tea.Batch(model.runner.runPrompt(input), model.spinner.Tick)
}

func tuiKnownCommand(input string) bool {
	name := strings.TrimSpace(input)
	if index := strings.IndexFunc(name, func(character rune) bool {
		return character == ' ' || character == '\t' || character == '\n' || character == '\r'
	}); index >= 0 {
		name = name[:index]
	}
	_, found := commandHandlers[name]
	return found
}

func (model tuiModel) respondToApproval(message tea.KeyMsg) (tea.Model, tea.Cmd) {
	var decision ApprovalDecision
	cancelTask := false
	switch message.String() {
	case "o", "O":
		decision = ApprovalDecision{Decision: DecisionOnce}
	case "s", "S":
		decision = ApprovalDecision{Decision: DecisionSession}
	case "d", "D", "esc", "ctrl+c":
		decision = ApprovalDecision{Decision: DecisionDeny, Reason: "denied by user"}
		cancelTask = message.String() == "ctrl+c"
	default:
		return model, nil
	}
	model.pending.reply <- decision
	model.pending = nil
	if cancelTask && model.runner.cancellation != nil {
		model.runner.cancellation.Cancel()
		model.status = "Cancelling…"
	} else {
		model.status = "Working"
	}
	return model, model.input.Focus()
}

func (model *tuiModel) addEntry(kind, text string) {
	model.entries = append(model.entries, tuiEntry{kind: kind, text: text})
	const maximumEntries = 100
	if len(model.entries) > maximumEntries {
		model.entries = append([]tuiEntry(nil), model.entries[len(model.entries)-maximumEntries:]...)
	}
	model.refreshConversation(true)
}

func (model *tuiModel) layout() {
	width := max(36, model.width)
	panelWidth := max(32, width-4)
	headerHeight := 3
	if width < 62 {
		headerHeight = 2
	}
	inputHeight := 5
	if model.pending != nil {
		inputHeight = 7
	}
	viewportHeight := max(3, model.height-headerHeight-inputHeight-2)
	model.viewport.Width = max(18, panelWidth-4)
	model.viewport.Height = max(1, viewportHeight-2)
	model.input.SetWidth(max(18, panelWidth-4))
	model.input.SetHeight(2)
}

func (model *tuiModel) refreshConversation(follow bool) {
	contentWidth := max(12, model.viewport.Width)
	entries := make([]string, 0, len(model.entries))
	for _, entry := range model.entries {
		entries = append(entries, tuiRenderEntry(entry, contentWidth))
	}
	wasAtBottom := model.viewport.AtBottom()
	model.viewport.SetContent(strings.Join(entries, "\n\n"))
	if follow || wasAtBottom {
		model.viewport.GotoBottom()
	}
}

func (model tuiModel) View() string {
	width := max(36, model.width)
	panelWidth := max(32, width-4)
	header := model.renderHeader(panelWidth)
	conversation := tuiPanelStyle.Width(panelWidth - tuiPanelStyle.GetHorizontalBorderSize()).Height(model.viewport.Height).Render(model.viewport.View())
	var lower string
	if model.pending != nil {
		lower = model.renderApproval(panelWidth)
	} else {
		lower = model.renderInput(panelWidth)
	}
	footer := model.renderFooter(panelWidth)
	return lipgloss.JoinVertical(lipgloss.Left, header, conversation, lower, footer)
}

func (model tuiModel) renderHeader(width int) string {
	status := model.statusBadge()
	brand := tuiBrandStyle.Render("✦ nanocode")
	if width < 62 {
		return lipgloss.NewStyle().Width(width).Render(lipgloss.JoinHorizontal(lipgloss.Top, brand, "  ", status))
	}
	workspace := model.workspace
	if workspace == "" || workspace == "." {
		workspace = "workspace"
	}
	top := lipgloss.JoinHorizontal(lipgloss.Top, brand, "  ", tuiMutedStyle.Render("/ "+workspace), strings.Repeat(" ", 2), status)
	subtitle := tuiMutedStyle.Render("Bubble Tea workspace · " + model.modelName + " · " + model.scrollPosition())
	return lipgloss.JoinVertical(lipgloss.Left, lipgloss.NewStyle().Width(width).Render(top), subtitle)
}

func (model tuiModel) statusBadge() string {
	style := lipgloss.NewStyle().Bold(true).Padding(0, 1)
	switch {
	case model.pending != nil:
		return style.Foreground(tuiPalette.warning).Render("! APPROVAL")
	case model.busy:
		return style.Foreground(tuiPalette.accent).Render(model.spinner.View() + " " + strings.ToUpper(model.status))
	case model.status == "Cancelling…":
		return style.Foreground(tuiPalette.warning).Render("… CANCELLING")
	default:
		return style.Foreground(tuiPalette.success).Render("● READY")
	}
}

func (model tuiModel) scrollPosition() string {
	if model.viewport.TotalLineCount() <= model.viewport.VisibleLineCount() {
		return "latest"
	}
	if model.viewport.AtBottom() {
		return "latest · pgup to browse"
	}
	return fmt.Sprintf("history · %d%%", int(model.viewport.ScrollPercent()*100))
}

func (model tuiModel) renderInput(width int) string {
	input := model.input.View()
	box := tuiInputStyle.Width(width - tuiInputStyle.GetHorizontalBorderSize()).Render(input)
	if suggestion := tuiSlashSuggestion([]rune(model.input.Value())); suggestion != "" {
		return lipgloss.JoinVertical(lipgloss.Left, box, tuiMutedStyle.Render("  Tab completes "+suggestion))
	}
	return box
}

func (model tuiModel) renderApproval(width int) string {
	request := model.pending.request
	title := lipgloss.NewStyle().Bold(true).Foreground(tuiPalette.warning).Render("! Approval required · " + request.ToolName)
	summary := tuiBodyStyle.Render(tuiApprovalSummary(request))
	keys := lipgloss.NewStyle().Foreground(tuiPalette.warning).Render("[o] once   [s] this session   [d] deny   [ctrl+c] cancel task")
	return tuiApprovalStyle.Width(width - tuiApprovalStyle.GetHorizontalBorderSize()).Render(lipgloss.JoinVertical(lipgloss.Left, title, summary, keys))
}

func (model tuiModel) renderFooter(width int) string {
	if model.pending != nil {
		return tuiMutedStyle.Width(width).Render("Approval blocks the task until you choose an option.")
	}
	if width < 62 {
		return tuiMutedStyle.Width(width).Render("enter send · tab complete · pgup/pgdn scroll · ^c cancel")
	}
	return tuiMutedStyle.Width(width).Render("enter send · ctrl+j newline · tab complete command · pgup/pgdn browse · ctrl+c cancel · /q quit")
}

func tuiRenderEntry(entry tuiEntry, width int) string {
	label, labelStyle, bodyStyle := tuiEntryAppearance(entry.kind)
	labelText := labelStyle.Render(label)
	indent := strings.Repeat(" ", lipgloss.Width(labelText)+1)
	lines := tuiWrapDisplay(entry.text, max(8, width-lipgloss.Width(labelText)-1))
	if len(lines) == 0 {
		lines = []string{""}
	}
	rendered := make([]string, 0, len(lines))
	for index, line := range lines {
		if index == 0 {
			rendered = append(rendered, labelText+" "+bodyStyle.Render(line))
			continue
		}
		rendered = append(rendered, indent+bodyStyle.Render(line))
	}
	return strings.Join(rendered, "\n")
}

func tuiEntryAppearance(kind string) (string, lipgloss.Style, lipgloss.Style) {
	switch kind {
	case "user":
		return " YOU ", lipgloss.NewStyle().Bold(true).Foreground(tuiPalette.brand).Background(lipgloss.Color("237")), tuiBodyStyle
	case "assistant":
		return " AGENT ", lipgloss.NewStyle().Bold(true).Foreground(tuiPalette.accent).Background(lipgloss.Color("237")), tuiBodyStyle
	case "tool":
		return " TOOL ", lipgloss.NewStyle().Bold(true).Foreground(tuiPalette.success).Background(lipgloss.Color("237")), tuiMutedStyle
	case "error":
		return " ERROR ", lipgloss.NewStyle().Bold(true).Foreground(tuiPalette.danger).Background(lipgloss.Color("237")), lipgloss.NewStyle().Foreground(tuiPalette.danger)
	default:
		return " INFO ", lipgloss.NewStyle().Bold(true).Foreground(tuiPalette.muted).Background(lipgloss.Color("237")), tuiMutedStyle
	}
}

func tuiApprovalSummary(request ApprovalRequest) string {
	parts := make([]string, 0, 3)
	if len(request.SideEffects.WriteArgs) > 0 || request.SideEffects.Mutating {
		parts = append(parts, "modify local files")
	}
	if request.SideEffects.External {
		parts = append(parts, "run an external action")
	}
	if request.SideEffects.Network {
		parts = append(parts, "use the network")
	}
	if len(request.Targets) > 0 {
		parts = append(parts, "targets: "+strings.Join(request.Targets, ", "))
	}
	if len(parts) == 0 {
		return "perform an action requiring your confirmation"
	}
	return strings.Join(parts, "; ")
}

// tuiSlashSuggestion 返回与当前输入唯一前缀匹配的斜杠命令；无匹配或多匹配时返回空。
func tuiSlashSuggestion(input []rune) string {
	text := string(input)
	if !strings.HasPrefix(text, "/") {
		return ""
	}
	if strings.IndexFunc(text, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}) >= 0 {
		return ""
	}
	suggestion := ""
	for name := range commandHandlers {
		if !strings.HasPrefix(name, text) || name == text {
			continue
		}
		if suggestion != "" {
			return ""
		}
		suggestion = name
	}
	return suggestion
}

// tuiWrap 保留为无样式文本的确定性换行助手，便于命令输出和测试复用。
func tuiWrap(text string, width int) []string {
	if width < 1 {
		return []string{text}
	}
	lines := strings.Split(text, "\n")
	wrapped := make([]string, 0, len(lines))
	for _, line := range lines {
		for utf8.RuneCountInString(line) > width {
			characters := []rune(line)
			wrapped = append(wrapped, string(characters[:width]))
			line = string(characters[width:])
		}
		wrapped = append(wrapped, line)
	}
	return wrapped
}

func tuiWrapDisplay(text string, width int) []string {
	if width < 1 {
		return []string{text}
	}
	result := make([]string, 0)
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			result = append(result, "")
			continue
		}
		result = append(result, tuiWrapDisplayLine(line, width)...)
	}
	return result
}

func tuiWrapDisplayLine(line string, width int) []string {
	remaining := []rune(line)
	result := make([]string, 0, 1)
	for lipgloss.Width(string(remaining)) > width {
		cut, usedWidth := 0, 0
		lastSpace := -1
		for index, character := range remaining {
			characterWidth := lipgloss.Width(string(character))
			if usedWidth+characterWidth > width {
				break
			}
			usedWidth += characterWidth
			cut = index + 1
			if index > 0 && (character == ' ' || character == '\t') {
				lastSpace = index
			}
		}
		if cut == 0 {
			cut = 1
		}
		if lastSpace > 0 {
			result = append(result, strings.TrimRight(string(remaining[:lastSpace]), " \t"))
			remaining = remaining[lastSpace+1:]
			for len(remaining) > 0 && (remaining[0] == ' ' || remaining[0] == '\t') {
				remaining = remaining[1:]
			}
			continue
		}
		result = append(result, string(remaining[:cut]))
		remaining = remaining[cut:]
	}
	return append(result, string(remaining))
}

// runBubbleTeaInteractive 运行真实终端的全屏交互界面；管道模式继续使用传统 REPL。
func runBubbleTeaInteractive(
	runContext context.Context,
	stdin io.Reader,
	stdout io.Writer,
	cwd string,
	command *CommandContext,
	budget RuntimeBudget,
	cancellation *CancellationToken,
	checkpoint func() error,
	approvals *tuiApprovalBridge,
	mcpErrors []string,
) int {
	runner := tuiRunner{ctx: runContext, command: command, budget: budget, cancellation: cancellation, checkpoint: checkpoint, cwd: cwd}
	if runContext == nil {
		runContext = context.Background()
	}
	if approvals != nil {
		defer approvals.Close()
	}
	program := tea.NewProgram(
		newTUIModel(runner, approvals, mcpErrors), tea.WithContext(runContext), tea.WithInput(stdin), tea.WithOutput(stdout),
		tea.WithAltScreen(), tea.WithMouseCellMotion(),
	)
	if _, err := program.Run(); err != nil {
		if errors.Is(err, tea.ErrProgramKilled) || runContext.Err() != nil {
			return exitOK
		}
		fmt.Fprintf(stdout, "nanocode UI error: %v\n", err)
		return exitInternalError
	}
	return exitOK
}
