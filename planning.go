package main

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	PlanOpen  = "[PLAN]"
	PlanClose = "[/PLAN]"

	FailureNudge  = "[Plan check] A tool step failed. Review your plan, mark completed steps [x], adjust the failed step, then continue with the next action."
	ContinueNudge = "[Plan check] Step completed. Update your plan if needed, then proceed to the next step."
)

var PlanFirstSuffix = strings.TrimSpace(fmt.Sprintf(`
This looks like a multi-step task. Before calling any tools:
1. Reply with a numbered plan (3–7 steps) wrapped in %s ... %s.
2. Execute one step at a time; mark done steps [x] and the current step [→] when you update the plan.
3. If a step fails, revise the plan in place — do not restart from scratch.
`, PlanOpen, PlanClose))

var (
	complexExplicitPattern = regexp.MustCompile(`(?i)步骤|multi[- ]step|\bstep\s*\d`)
	complexChinesePattern  = regexp.MustCompile(`(?:然后|接着|首先|其次|最后|并且|之后|再)`)
	complexEnglishPattern  = regexp.MustCompile(`(?i)\b(?:then|after|first|second|third|finally|next|also)\b`)
	complexNumberPattern   = regexp.MustCompile(`\d+[.)]\s`)
	complexActionPattern   = regexp.MustCompile(`(?i)(?:创建|写|运行|测试|修复|提交|配置|添加|实现|create|write|run|test|fix|commit|add|setup|build|install)`)
	planPattern            = regexp.MustCompile(`(?is)\[PLAN\](.*?)\[/PLAN\]`)
	planStepPattern        = regexp.MustCompile(`^(?:[-*]|\d+[.)])\s*(?:\[([ xX→~])\]\s*)?(.*)`)
)

// PlanStep 是计划中的可追踪步骤。
type PlanStep struct {
	Text   string `json:"text"`
	Status string `json:"status"`
}

// PlanState 保存会话级计划状态。
type PlanState struct {
	Status string     `json:"status"`
	Steps  []PlanStep `json:"steps"`
	Reason string     `json:"reason"`
}

// NewPlanState 返回默认的已放弃计划状态。
func NewPlanState() PlanState { return PlanState{Status: "abandoned"} }

// IsActive 报告计划是否正在执行。
func (state PlanState) IsActive() bool { return state.Status == "active" }

// IsCompleted 报告计划是否已完成。
func (state PlanState) IsCompleted() bool { return state.Status == "completed" }

// ToMap 转换为会话 JSON 边界的开放对象。
func (state PlanState) ToMap() map[string]any {
	status := state.Status
	if !validPlanStatus(status) {
		status = "abandoned"
	}
	steps := make([]any, 0, len(state.Steps))
	for _, step := range state.Steps {
		steps = append(steps, map[string]any{"text": step.Text, "status": step.Status})
	}
	return map[string]any{"status": status, "steps": steps, "reason": state.Reason}
}

// PlanStateFromMap 从会话 JSON 边界恢复计划状态。
func PlanStateFromMap(data map[string]any) PlanState {
	state := NewPlanState()
	if data == nil {
		return state
	}
	if status, ok := data["status"].(string); ok && validPlanStatus(status) {
		state.Status = status
	}
	if reason, ok := data["reason"].(string); ok {
		state.Reason = reason
	} else if reason, present := data["reason"]; present && reason != nil {
		state.Reason = fmt.Sprint(reason)
	}
	for _, item := range anySlice(data["steps"]) {
		step, ok := stringMap(item)
		if !ok {
			continue
		}
		text := valueString(step["text"], "")
		if text == "" {
			continue
		}
		status := valueString(step["status"], "pending")
		if !validStepStatus(status) {
			status = "pending"
		}
		state.Steps = append(state.Steps, PlanStep{Text: text, Status: status})
	}
	return state
}

// IsComplexTask 启发式判断用户输入是否为多步任务。
func IsComplexTask(text string) bool {
	text = strings.TrimSpace(text)
	if len([]rune(text)) < 25 {
		return false
	}
	if complexExplicitPattern.MatchString(text) {
		return true
	}

	indicators := 0
	if complexChinesePattern.MatchString(text) {
		indicators++
	}
	if complexEnglishPattern.MatchString(text) {
		indicators++
	}
	if complexNumberPattern.MatchString(text) {
		indicators++
	}
	actions := complexActionPattern.FindAllString(text, -1)
	if len(actions) >= 2 {
		indicators++
	}
	if len(actions) >= 3 {
		return true
	}
	return indicators >= 2
}

// ParsePlan 从模型文本解析计划和步骤状态。
func ParsePlan(text string) PlanState {
	match := planPattern.FindStringSubmatch(text)
	if len(match) == 0 {
		return NewPlanState()
	}

	state := PlanState{Status: "active"}
	for _, rawLine := range strings.Split(match[1], "\n") {
		line := strings.TrimSpace(rawLine)
		item := planStepPattern.FindStringSubmatch(line)
		if len(item) == 0 {
			continue
		}
		textValue := strings.TrimSpace(item[2])
		if textValue == "" {
			continue
		}
		status := "pending"
		switch item[1] {
		case "x", "X":
			status = "completed"
		case "→":
			status = "active"
		}
		state.Steps = append(state.Steps, PlanStep{Text: textValue, Status: status})
	}
	if len(state.Steps) > 0 {
		state.Status = "completed"
		for _, step := range state.Steps {
			if step.Status != "completed" {
				state.Status = "active"
				break
			}
		}
	}
	return state
}

// HasActivePlan 按显式状态或最新历史计划判断是否有活动计划。
func HasActivePlan(messages []map[string]any, state *PlanState) bool {
	if state != nil {
		return state.IsActive()
	}
	latest, ok := latestPlan(messages)
	return ok && latest.IsActive()
}

// UpdatePlanState 只用当前 assistant 响应中的新计划更新状态。
func UpdatePlanState(state *PlanState, messages []map[string]any) {
	if state == nil || len(messages) == 0 {
		return
	}
	message := messages[len(messages)-1]
	if messageRole(message) != "assistant" {
		return
	}
	latest, ok := latestPlanInContent(message["content"])
	if !ok {
		return
	}
	*state = latest
}

// FormatPlan 把计划状态格式化为终端可读文本。
func FormatPlan(state PlanState) string {
	status := state.Status
	if !validPlanStatus(status) {
		status = "abandoned"
	}
	if len(state.Steps) == 0 {
		return "Plan: " + status
	}
	lines := []string{"Plan: " + status}
	for index, step := range state.Steps {
		marker := " "
		switch step.Status {
		case "completed":
			marker = "x"
		case "active":
			marker = "→"
		}
		lines = append(lines, fmt.Sprintf("%d. [%s] %s", index+1, marker, step.Text))
	}
	return strings.Join(lines, "\n")
}

// PrepareUserTurn 在复杂任务且尚无计划时注入 plan-first 提示。
func PrepareUserTurn(userInput string, messages []map[string]any, state *PlanState) string {
	if IsComplexTask(userInput) && !HasActivePlan(messages, state) {
		return userInput + "\n\n" + PlanFirstSuffix
	}
	return userInput
}

// ToolResultFailed 报告 tool_result 内容是否表示步骤失败。
func ToolResultFailed(content any) bool { return ToolResultIsFailure(content) }

// AfterToolNudge 根据工具批次成败生成计划追踪提示。
func AfterToolNudge(toolResults []map[string]any, messages []map[string]any, state *PlanState) (string, bool) {
	if !HasActivePlan(messages, state) {
		return "", false
	}
	for _, result := range toolResults {
		if ToolResultFailed(result) {
			return FailureNudge, true
		}
	}
	return ContinueNudge, true
}

func latestPlan(messages []map[string]any) (PlanState, bool) {
	for index := len(messages) - 1; index >= 0; index-- {
		message := messages[index]
		if messageRole(message) != "assistant" {
			continue
		}
		if plan, ok := latestPlanInContent(message["content"]); ok {
			return plan, true
		}
	}
	return PlanState{}, false
}

func latestPlanInContent(content any) (PlanState, bool) {
	var texts []string
	switch value := content.(type) {
	case string:
		texts = append(texts, value)
	default:
		for _, item := range anySlice(value) {
			block, ok := stringMap(item)
			if !ok || valueString(block["type"], "") != "text" {
				continue
			}
			texts = append(texts, valueString(block["text"], ""))
		}
	}

	var latest PlanState
	found := false
	for _, text := range texts {
		if !strings.Contains(text, PlanOpen) {
			continue
		}
		latest = ParsePlan(text)
		found = true
	}
	return latest, found
}

func messageRole(message map[string]any) string { return valueString(message["role"], "") }

func validPlanStatus(status string) bool {
	return status == "active" || status == "completed" || status == "abandoned"
}

func validStepStatus(status string) bool {
	return status == "pending" || status == "active" || status == "completed"
}

func valueString(value any, fallback string) string {
	if value == nil {
		return fallback
	}
	if text, ok := value.(string); ok {
		return text
	}
	return fmt.Sprint(value)
}

func anySlice(value any) []any {
	switch items := value.(type) {
	case []any:
		return items
	case []ContentBlock:
		result := make([]any, len(items))
		for index := range items {
			result[index] = map[string]any(items[index])
		}
		return result
	case []map[string]any:
		result := make([]any, len(items))
		for index := range items {
			result[index] = items[index]
		}
		return result
	default:
		return nil
	}
}

func stringMap(value any) (map[string]any, bool) {
	switch item := value.(type) {
	case map[string]any:
		return item, true
	case ContentBlock:
		return map[string]any(item), true
	default:
		return nil, false
	}
}
