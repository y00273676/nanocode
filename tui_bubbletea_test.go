package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func TestTUIApprovalBridgeDeliversRequestAndDecision(t *testing.T) {
	bridge := newTUIApprovalBridge()
	result := make(chan ApprovalDecision, 1)
	go func() {
		decision, err := bridge.Request(context.Background(), ApprovalRequest{ToolName: "write", SideEffects: SideEffectMetadata{Mutating: true}})
		if err != nil {
			t.Errorf("Request() error = %v", err)
			return
		}
		result <- decision
	}()

	message := (<-bridge.events).(tuiApprovalRequestMsg)
	if message.request.ToolName != "write" {
		t.Fatalf("approval request = %#v", message.request)
	}
	message.reply <- ApprovalDecision{Decision: DecisionSession}
	if got := <-result; got.Decision != DecisionSession {
		t.Fatalf("decision = %#v, want session", got)
	}
}

func TestTUIApprovalBridgeCloseReleasesWaitersAndRejectsRequests(t *testing.T) {
	bridge := newTUIApprovalBridge()
	finished := make(chan tea.Msg, 1)
	go func() { finished <- waitForTUIEvent(bridge)() }()
	bridge.Close()
	select {
	case message := <-finished:
		if message != nil {
			t.Fatalf("stopped waiter returned %#v, want nil", message)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not release the event waiter")
	}
	decision, err := bridge.Request(context.Background(), ApprovalRequest{})
	if !errors.Is(err, errTUIClosed) || decision.Decision != DecisionDeny {
		t.Fatalf("closed Request() = %#v, %v", decision, err)
	}
}

func TestTUIApprovalBridgeCloseUnblocksPendingRequest(t *testing.T) {
	bridge := newTUIApprovalBridge()
	type response struct {
		decision ApprovalDecision
		err      error
	}
	result := make(chan response, 1)
	go func() {
		decision, err := bridge.Request(context.Background(), ApprovalRequest{ToolName: "write"})
		result <- response{decision: decision, err: err}
	}()
	<-bridge.events // Ensure Request is waiting for the UI decision before closing.
	bridge.Close()
	select {
	case got := <-result:
		if !errors.Is(got.err, errTUIClosed) || got.decision.Decision != DecisionDeny {
			t.Fatalf("pending Request() = %#v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not unblock the pending approval request")
	}
}

func TestRunBubbleTeaInteractiveHonorsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cancellation := NewCancellationToken(ctx)
	defer cancellation.Cancel()
	bridge := newTUIApprovalBridge()
	var output bytes.Buffer
	finished := make(chan int, 1)
	go func() {
		finished <- runBubbleTeaInteractive(ctx, strings.NewReader(""), &output, "", nil, RuntimeBudget{}, cancellation, nil, bridge, nil)
	}()
	select {
	case code := <-finished:
		if code != exitOK {
			t.Fatalf("cancelled Bubble Tea exit code = %d, output = %q", code, output.String())
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled Bubble Tea program did not return")
	}
	select {
	case <-bridge.done:
	default:
		t.Fatal("Bubble Tea shutdown did not close the approval bridge")
	}
}

func TestTUIModelEditsUnicodeInputAndRendersStatus(t *testing.T) {
	model := newTUIModel(tuiRunner{}, newTUIApprovalBridge(), nil)
	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("你好")})
	model = updated.(tuiModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyLeft})
	model = updated.(tuiModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	model = updated.(tuiModel)

	if got, want := model.input.Value(), "你a好"; got != want {
		t.Fatalf("textarea value = %q, want %q", got, want)
	}
	view := model.View()
	for _, expected := range []string{"nanocode", "Bubble Tea workspace", "READY", "你a", "好"} {
		if !strings.Contains(view, expected) {
			t.Fatalf("View() missing %q: %q", expected, view)
		}
	}
}

func TestTUIModelApprovalKeysAndHelpers(t *testing.T) {
	reply := make(chan ApprovalDecision, 1)
	model := newTUIModel(tuiRunner{}, newTUIApprovalBridge(), nil)
	model.pending = &tuiApprovalRequestMsg{
		request: ApprovalRequest{ToolName: "bash", SideEffects: SideEffectMetadata{External: true, Network: true}, Targets: []string{"example.com"}},
		reply:   reply,
	}
	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("s")})
	model = updated.(tuiModel)
	if model.pending != nil {
		t.Fatal("approval prompt was not cleared")
	}
	if got := <-reply; got.Decision != DecisionSession {
		t.Fatalf("approval decision = %#v", got)
	}
	if got := tuiApprovalSummary(ApprovalRequest{SideEffects: SideEffectMetadata{External: true, Network: true}, Targets: []string{"example.com"}}); got != "run an external action; use the network; targets: example.com" {
		t.Fatalf("approval summary = %q", got)
	}
	if got := tuiWrap("你好世界", 2); strings.Join(got, "/") != "你好/世界" {
		t.Fatalf("tuiWrap() = %#v", got)
	}
	if !tuiKnownCommand("/status") || tuiKnownCommand("/unknown") {
		t.Fatal("known command lookup is incorrect")
	}
}

func TestTUICommandOutputStripsANSI(t *testing.T) {
	command := NewCommandContext()
	command.Writer = &bytes.Buffer{}
	runner := tuiRunner{command: command}
	message := runner.runCommand("/status")().(tuiCommandFinishedMsg)
	if strings.Contains(message.output, "\x1b[") {
		t.Fatalf("command output retained ANSI controls: %q", message.output)
	}
	if !strings.Contains(message.output, "Configuration is not ready") {
		t.Fatalf("command output lost visible content: %q", message.output)
	}
}

func TestTUIApprovalCtrlCCancelsPendingRequest(t *testing.T) {
	reply := make(chan ApprovalDecision, 1)
	cancellation := NewCancellationToken(context.Background())
	defer cancellation.Cancel()
	model := newTUIModel(tuiRunner{cancellation: cancellation}, newTUIApprovalBridge(), nil)
	model.pending = &tuiApprovalRequestMsg{reply: reply}
	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	model = updated.(tuiModel)
	if model.pending != nil {
		t.Fatal("Ctrl+C left approval pending")
	}
	if got := <-reply; got.Decision != DecisionDeny {
		t.Fatalf("Ctrl+C decision = %#v, want deny", got)
	}
	if !cancellation.Cancelled() || model.status != "Cancelling…" {
		t.Fatalf("Ctrl+C cancellation = %t / %q", cancellation.Cancelled(), model.status)
	}
}

func TestTUIApprovalRequestShowsCardAndKeepsListener(t *testing.T) {
	model := newTUIModel(tuiRunner{}, newTUIApprovalBridge(), nil)
	updated, command := model.Update(tuiApprovalRequestMsg{request: ApprovalRequest{ToolName: "write"}, reply: make(chan ApprovalDecision, 1)})
	model = updated.(tuiModel)
	if command == nil || model.pending == nil {
		t.Fatal("approval request must keep the event listener and show pending state")
	}
	view := model.View()
	for _, expected := range []string{"Approval required", "write", "[o] once"} {
		if !strings.Contains(view, expected) {
			t.Fatalf("approval card missing %q: %q", expected, view)
		}
	}
}

func TestTUIViewPreservesMultilineEntryOrder(t *testing.T) {
	model := newTUIModel(tuiRunner{}, newTUIApprovalBridge(), nil)
	model.height = 20
	model.entries = nil
	model.addEntry("assistant", "first line\nsecond line")
	view := model.View()
	if strings.Index(view, "first line") > strings.Index(view, "second line") {
		t.Fatalf("multiline entry order was reversed: %q", view)
	}
}

func TestTUIViewKeepsPanelContentWithinOneLayoutWidth(t *testing.T) {
	model := newTUIModel(tuiRunner{}, newTUIApprovalBridge(), nil)
	model.width, model.height = 80, 24
	model.layout()
	model.refreshConversation(true)
	view := model.View()
	if strings.Contains(view, "or u\n") || strings.Contains(view, "\n│        se a slash") || !strings.Contains(view, "use a slash command") {
		t.Fatalf("panel frame split content that fits its viewport: %q", view)
	}
}

func TestTUIViewIndentsMultilineErrorContinuation(t *testing.T) {
	model := newTUIModel(tuiRunner{}, newTUIApprovalBridge(), nil)
	model.height = 24
	model.entries = nil
	model.addEntry("error", "Error: HTTP 403: {\n  \"type\": \"forbidden\"\n}")
	view := model.View()
	// 首行带 ERROR 标签，续行应缩进对齐而非重复标签。
	if strings.Count(view, " ERROR ") != 1 {
		t.Fatalf("multiline error repeated prefix: %q", view)
	}
	if !strings.Contains(view, "\"type\": \"forbidden\"") {
		t.Fatalf("continuation line not indented: %q", view)
	}
}

func TestTUISlashSuggestionOnlyMatchesUniquePrefix(t *testing.T) {
	if got := tuiSlashSuggestion([]rune("/sa")); got != "/save" {
		t.Fatalf("tuiSlashSuggestion(/sa) = %q, want /save", got)
	}
	if got := tuiSlashSuggestion([]rune("/s")); got != "" {
		t.Fatalf("tuiSlashSuggestion(/s) = %q, want empty (multiple matches)", got)
	}
	if got := tuiSlashSuggestion([]rune("/save")); got != "" {
		t.Fatalf("tuiSlashSuggestion(/save) = %q, want empty (already complete)", got)
	}
	if got := tuiSlashSuggestion([]rune("hello")); got != "" {
		t.Fatalf("tuiSlashSuggestion(hello) = %q, want empty (not a slash command)", got)
	}
	if got := tuiSlashSuggestion([]rune("/status ")); got != "" {
		t.Fatalf("tuiSlashSuggestion(/status<space>) = %q, want empty (has args)", got)
	}
}

func TestTUIRendersSlashSuggestionBelowTextarea(t *testing.T) {
	model := newTUIModel(tuiRunner{}, newTUIApprovalBridge(), nil)
	model.input.SetValue("/sa")
	view := model.View()
	if !strings.Contains(view, "Tab completes /save") {
		t.Fatalf("View() missing suggestion: %q", view)
	}
}

func TestTUITabAcceptsSlashSuggestion(t *testing.T) {
	model := newTUIModel(tuiRunner{}, newTUIApprovalBridge(), nil)
	model.input.SetValue("/st")
	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model = updated.(tuiModel)
	if got := model.input.Value(); got != "/status" {
		t.Fatalf("after Tab input = %q, want /status", got)
	}
}

func TestTUIViewportScrollsAndResponsiveLayoutChanges(t *testing.T) {
	model := newTUIModel(tuiRunner{}, newTUIApprovalBridge(), nil)
	for index := range 20 {
		model.addEntry("assistant", strings.Repeat("message ", 10)+string(rune('a'+index%20)))
	}
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 48, Height: 15})
	model = updated.(tuiModel)
	if model.viewport.Width > 40 || model.viewport.Height < 1 {
		t.Fatalf("narrow layout = viewport %dx%d", model.viewport.Width, model.viewport.Height)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyPgUp})
	model = updated.(tuiModel)
	if model.viewport.AtBottom() {
		t.Fatal("page up did not move the conversation viewport")
	}
	view := model.View()
	if !strings.Contains(view, "enter send") || strings.Contains(view, "Bubble Tea workspace") {
		t.Fatalf("narrow responsive view did not switch chrome: %q", view)
	}
}

func TestTUISpinnerOnlySchedulesWhileBusy(t *testing.T) {
	model := newTUIModel(tuiRunner{}, newTUIApprovalBridge(), nil)
	updated, command := model.Update(model.spinner.Tick())
	model = updated.(tuiModel)
	if command != nil {
		t.Fatal("idle spinner tick scheduled another frame")
	}
	model.busy = true
	_, command = model.Update(model.spinner.Tick())
	if command == nil {
		t.Fatal("busy spinner tick did not schedule another frame")
	}
}
