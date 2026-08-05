package main

import (
	"fmt"
	"io"
	"math"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

var boldMarkdownPattern = regexp.MustCompile(`\*\*(.+?)\*\*`)

// Separator 返回适合当前终端宽度的分隔线。
func Separator() string {
	columns := 80
	if value, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && value > 0 {
		columns = value
	}
	columns = min(columns, 80)
	return Dim + strings.Repeat("─", columns) + Reset
}

// RenderMarkdown 渲染终端支持的最小 Markdown 子集。
func RenderMarkdown(text string) string {
	return boldMarkdownPattern.ReplaceAllString(text, Bold+"$1"+Reset)
}

// PrintToolResult 输出工具名、首个参数和结果摘要。
func PrintToolResult(toolName string, toolArgs map[string]any, result string, writers ...io.Writer) {
	PrintToolResultWithParams(toolName, toolArgs, nil, result, writers...)
}

// PrintToolResultWithParams 输出与 Python CLI 兼容的工具结果预览。
func PrintToolResultWithParams(toolName string, toolArgs map[string]any, params []Param, result string, writers ...io.Writer) {
	writer := outputWriter(writers...)
	previewValue := truncateText(toolPreviewValue(toolArgs, params), 50)
	fmt.Fprintf(writer, "\n%s⏺ %s%s(%s%s%s)\n", Green, capitalize(toolName), Reset, Dim, previewValue, Reset)

	lines := strings.Split(result, "\n")
	preview := truncateText(lines[0], 60)
	if len(lines) > 1 {
		preview += fmt.Sprintf(" ... +%d lines", len(lines)-1)
	} else if len([]rune(lines[0])) > 60 {
		preview += "..."
	}
	fmt.Fprintf(writer, "  %s⎿  %s%s\n", Dim, preview, Reset)
}

func toolPreviewValue(args map[string]any, params []Param) string {
	for _, param := range params {
		if value, ok := args[param.Name]; ok {
			return pythonDisplay(value, false)
		}
	}
	if len(args) == 1 {
		for _, value := range args {
			return pythonDisplay(value, false)
		}
	}
	// Go map does not retain wire insertion order. Callers with a Tool must pass
	// its declared parameters so the preview remains deterministic.
	return ""
}

func pythonDisplay(value any, nested bool) string {
	switch item := value.(type) {
	case nil:
		return "None"
	case string:
		if nested {
			return pythonStringLiteral(item)
		}
		return item
	case bool:
		if item {
			return "True"
		}
		return "False"
	case float32:
		return pythonFloat(float64(item))
	case float64:
		return pythonFloat(item)
	}

	raw := reflect.ValueOf(value)
	if !raw.IsValid() {
		return "None"
	}
	switch raw.Kind() {
	case reflect.Slice, reflect.Array:
		values := make([]string, raw.Len())
		for index := range raw.Len() {
			values[index] = pythonDisplay(raw.Index(index).Interface(), true)
		}
		return "[" + strings.Join(values, ", ") + "]"
	case reflect.Map:
		if raw.Type().Key().Kind() != reflect.String {
			return fmt.Sprint(value)
		}
		keys := raw.MapKeys()
		sort.Slice(keys, func(left, right int) bool { return keys[left].String() < keys[right].String() })
		values := make([]string, 0, len(keys))
		for _, key := range keys {
			values = append(values, pythonStringLiteral(key.String())+": "+pythonDisplay(raw.MapIndex(key).Interface(), true))
		}
		return "{" + strings.Join(values, ", ") + "}"
	}
	return fmt.Sprint(value)
}

func pythonFloat(value float64) string {
	switch {
	case math.IsNaN(value):
		return "nan"
	case math.IsInf(value, 1):
		return "inf"
	case math.IsInf(value, -1):
		return "-inf"
	default:
		return strconv.FormatFloat(value, 'g', -1, 64)
	}
}

func pythonStringLiteral(value string) string {
	replacer := strings.NewReplacer(
		"\\", "\\\\",
		"'", "\\'",
		"\n", "\\n",
		"\r", "\\r",
		"\t", "\\t",
	)
	return "'" + replacer.Replace(value) + "'"
}

// PrintStatus 输出当前 provider、配置、隔离和用量状态。
func PrintStatus(
	cfg NanocodeConfig,
	mcp *MCPManager,
	mcpErrors []string,
	sandbox *SandboxPolicy,
	provider ModelProvider,
	metrics *Metrics,
	writers ...io.Writer,
) {
	writer := outputWriter(writers...)
	model := os.Getenv("MODEL")
	if model == "" {
		model = "default"
	}
	providerName := "Anthropic"
	if provider != nil {
		model = provider.ModelName()
		if messagesProvider, ok := provider.(*MessagesAPIProvider); ok && messagesProvider.OpenRouter {
			providerName = "OpenRouter"
		}
	}
	cwd, _ := os.Getwd()
	mcpCount := 0
	if mcp != nil {
		mcpCount = len(mcp.ServerNames())
	}
	sandboxMode := "off"
	osIsolation := "none (disabled)"
	if sandbox != nil {
		sandboxMode = sandbox.Mode
		osIsolation = sandbox.OSIsolationStatus()
	}

	fmt.Fprintf(writer, "%snanocode%s | %s%s (%s) | %s%s\n", Bold, Reset, Dim, model, providerName, cwd, Reset)
	fmt.Fprintf(
		writer,
		"%sproviders: %s | skills: %d | hooks: %d | mcp: %d | sandbox: %s | os-isolation: %s%s\n\n",
		Dim, strings.Join(cfg.Providers, ", "), len(cfg.Skills), len(cfg.Hooks), mcpCount, sandboxMode, osIsolation, Reset,
	)
	if provider != nil {
		usage := provider.UsageStats()
		fmt.Fprintf(writer, "%susage: requests=%d input=%d output=%d%s\n", Dim, usage.Requests, usage.InputTokens, usage.OutputTokens, Reset)
	}
	if metrics != nil {
		fmt.Fprintf(writer, "%smetrics: %s%s\n", Dim, metrics.Summary(), Reset)
	}
	for _, errText := range mcpErrors {
		fmt.Fprintf(writer, "%s⏺ MCP %s%s\n", Red, errText, Reset)
	}
}

func outputWriter(writers ...io.Writer) io.Writer {
	if len(writers) > 0 && writers[0] != nil {
		return writers[0]
	}
	return os.Stdout
}

func truncateText(text string, limit int) string {
	characters := []rune(text)
	if len(characters) <= limit {
		return text
	}
	return string(characters[:limit])
}

func capitalize(text string) string {
	characters := []rune(text)
	if len(characters) == 0 {
		return ""
	}
	characters[0] = unicode.ToUpper(characters[0])
	for index := 1; index < len(characters); index++ {
		characters[index] = unicode.ToLower(characters[index])
	}
	return string(characters)
}
