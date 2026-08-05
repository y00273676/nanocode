package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	DefaultTokenBudget  = 90_000
	KeepRecentTurns     = 6
	TokenThresholdRatio = 0.85
	SummaryHeader       = "[Earlier conversation summary"
)

var SummarySections = []string{
	"[User constraints]",
	"[Modified files]",
	"[Test results]",
	"[Key decisions]",
	"[Remaining steps]",
}

// CompressOptions 控制上下文压缩的预算和保留窗口。
type CompressOptions struct {
	TokenBudget     int
	KeepRecentTurns int
	ThresholdRatio  float64
	ReservedTokens  int
	Force           bool
}

// EstimateTokens 以字符数除以四粗略估算消息 token 数。
func EstimateTokens(messages []map[string]any) int {
	characters := 0
	for _, message := range messages {
		characters += messageChars(message)
	}
	return characters / 4
}

// MaybeCompress 在接近 token 上限或轮次过多时压缩早期对话。
func MaybeCompress(messages []map[string]any, options CompressOptions) []map[string]any {
	if len(messages) == 0 {
		return messages
	}
	options = normalizedCompressOptions(options)
	tokens := EstimateTokens(messages) + options.ReservedTokens
	threshold := int(float64(options.TokenBudget) * options.ThresholdRatio)
	userTurns := countUserTurns(messages)
	if !options.Force && tokens < threshold && userTurns <= options.KeepRecentTurns {
		return messages
	}

	targetTokens := 1
	if !options.Force {
		targetTokens = max(1, options.TokenBudget-options.ReservedTokens)
	}
	split := splitIndex(messages, options.KeepRecentTurns, &targetTokens)
	if split <= 0 {
		return messages
	}

	compressed := make([]map[string]any, 0, 1+len(messages)-split)
	compressed = append(compressed, map[string]any{
		"role":    "user",
		"content": summarizeMessages(messages[:split]),
	})
	compressed = append(compressed, messages[split:]...)
	return compressed
}

func normalizedCompressOptions(options CompressOptions) CompressOptions {
	if options.TokenBudget <= 0 {
		options.TokenBudget = DefaultTokenBudget
	}
	if options.KeepRecentTurns <= 0 {
		options.KeepRecentTurns = KeepRecentTurns
	}
	if options.ThresholdRatio <= 0 {
		options.ThresholdRatio = TokenThresholdRatio
	}
	return options
}

func messageChars(message map[string]any) int {
	content := message["content"]
	if text, ok := content.(string); ok {
		return utf8.RuneCountInString(text)
	}
	if anySlice(content) == nil {
		return 0
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(content); err != nil {
		return 0
	}
	encoded := bytes.TrimSuffix(buffer.Bytes(), []byte("\n"))
	characters := utf8.RuneCount(encoded)
	inString := false
	escaped := false
	for _, character := range encoded {
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if character == '\\' {
				escaped = true
				continue
			}
			if character == '"' {
				inString = false
			}
			continue
		}
		if character == '"' {
			inString = true
			continue
		}
		if character == ',' || character == ':' {
			characters++
		}
	}
	return characters
}

func countUserTurns(messages []map[string]any) int {
	count := 0
	for _, message := range messages {
		if messageRole(message) != "user" {
			continue
		}
		if _, ok := message["content"].(string); ok {
			count++
		}
	}
	return count
}

func splitIndex(messages []map[string]any, keepRecentTurns int, targetTokens *int) int {
	var userIndices []int
	for index, message := range messages {
		if messageRole(message) != "user" {
			continue
		}
		if _, ok := message["content"].(string); ok {
			userIndices = append(userIndices, index)
		}
	}
	if len(userIndices) <= keepRecentTurns && targetTokens == nil {
		return 0
	}

	minimumSplit := 0
	if len(userIndices) > keepRecentTurns {
		minimumSplit = userIndices[len(userIndices)-keepRecentTurns]
	}
	if targetTokens == nil {
		return minimumSplit
	}

	candidates := []int{0}
	if len(userIndices) > 1 {
		candidates = append(candidates, userIndices[1:]...)
	}
	for _, candidate := range candidates {
		if EstimateTokens(messages[candidate:]) <= *targetTokens {
			return max(candidate, minimumSplit)
		}
	}
	return minimumSplit
}

func summarizeMessages(messages []map[string]any) string {
	sections := map[string][]string{
		"[User constraints]": nil,
		"[Modified files]":   nil,
		"[Test results]":     nil,
		"[Key decisions]":    nil,
		"[Remaining steps]":  nil,
	}
	var latestPlan *PlanState

	for _, message := range messages {
		role := messageRole(message)
		content := message["content"]
		if role == "user" {
			if text, ok := content.(string); ok {
				existing, parsed := parseSummarySections(text)
				if !parsed {
					sections["[User constraints]"] = append(sections["[User constraints]"], previewText(text, 300))
					continue
				}
				for _, section := range SummarySections {
					sections[section] = append(sections[section], existing[section]...)
				}
				continue
			}
			for _, item := range anySlice(content) {
				block, ok := stringMap(item)
				if !ok || valueString(block["type"], "") != "tool_result" {
					continue
				}
				resultText := contentText(block["content"])
				lower := strings.ToLower(resultText)
				if memoryContainsAny(lower, "test", "pytest", "unittest", "failed", "passed") {
					sections["[Test results]"] = append(sections["[Test results]"], previewText(resultText, 240))
				}
			}
			continue
		}
		if role != "assistant" {
			continue
		}
		for _, item := range anySlice(content) {
			block, ok := stringMap(item)
			if !ok {
				continue
			}
			switch valueString(block["type"], "") {
			case "text":
				text := valueString(block["text"], "")
				if strings.Contains(text, PlanOpen) {
					plan := ParsePlan(text)
					latestPlan = &plan
				} else {
					sections["[Key decisions]"] = append(sections["[Key decisions]"], previewText(text, 240))
				}
			case "tool_use":
				name := valueString(block["name"], "")
				input, ok := stringMap(block["input"])
				if !ok || (name != "write" && name != "edit" && name != "patch") {
					continue
				}
				if path := valueString(input["path"], ""); path != "" {
					sections["[Modified files]"] = append(sections["[Modified files]"], path)
				}
			}
		}
	}

	if latestPlan != nil {
		sections["[Remaining steps]"] = nil
		for _, step := range latestPlan.Steps {
			if step.Status != "completed" {
				sections["[Remaining steps]"] = append(sections["[Remaining steps]"], step.Text)
			}
		}
	}

	lines := []string{"[Earlier conversation summary — compressed to save context]"}
	for _, section := range SummarySections {
		lines = append(lines, section)
		items := memoryUniqueStrings(sections[section])
		if len(items) == 0 && section == "[Remaining steps]" {
			lines = append(lines, "- None recorded")
			continue
		}
		for _, item := range items {
			lines = append(lines, "- "+item)
		}
	}
	return strings.Join(lines, "\n")
}

func parseSummarySections(content string) (map[string][]string, bool) {
	if !strings.Contains(content, SummaryHeader) {
		return nil, false
	}
	sections := make(map[string][]string, len(SummarySections))
	for _, section := range SummarySections {
		sections[section] = nil
	}
	current := ""
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if _, ok := sections[line]; ok {
			current = line
			continue
		}
		if current == "" || !strings.HasPrefix(line, "-") {
			continue
		}
		item := strings.TrimSpace(strings.TrimPrefix(line, "-"))
		if item != "" && item != "None recorded" {
			sections[current] = append(sections[current], item)
		}
	}
	return sections, true
}

func contentText(content any) string {
	if text, ok := content.(string); ok {
		return text
	}
	if items := anySlice(content); items != nil {
		texts := make([]string, 0, len(items))
		for _, item := range items {
			block, ok := stringMap(item)
			if ok {
				texts = append(texts, valueString(block["text"], ""))
			}
		}
		return strings.Join(texts, " ")
	}
	if encoded, err := json.Marshal(content); err == nil {
		return string(encoded)
	}
	return fmt.Sprint(content)
}

func memoryContainsAny(text string, candidates ...string) bool {
	for _, candidate := range candidates {
		if strings.Contains(text, candidate) {
			return true
		}
	}
	return false
}

func memoryUniqueStrings(items []string) []string {
	result := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if item == "" {
			continue
		}
		if _, exists := seen[item]; exists {
			continue
		}
		seen[item] = struct{}{}
		result = append(result, item)
	}
	return result
}

func previewText(text string, limit int) string {
	compact := strings.TrimSpace(strings.ReplaceAll(text, "\n", " "))
	runes := []rune(compact)
	if len(runes) <= limit {
		return compact
	}
	return string(runes[:limit]) + "..."
}
