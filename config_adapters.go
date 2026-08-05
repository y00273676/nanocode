package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// SkillDir 描述一个 provider 的 skill 扫描根目录。
type SkillDir struct {
	Source string
	Path   string
}

// HookConfigPath 描述 hook 配置文件及其执行目录。
type HookConfigPath struct {
	Path string
	CWD  string
}

// ConfigAdapter 只声明不同 provider 的路径和格式差异。
type ConfigAdapter interface {
	Source() string
	SkillDirs(cwd string) []SkillDir
	HooksConfigPaths(cwd string) []HookConfigPath
	MCPConfigPaths(cwd string) []string
	SkillSkipSubstrings() []string
	HooksFlat() bool
}

// CursorAdapter 定义 Cursor 配置布局。
type CursorAdapter struct{}

func (CursorAdapter) Source() string { return "cursor" }

func (a CursorAdapter) SkillDirs(cwd string) []SkillDir {
	return []SkillDir{
		{Source: a.Source(), Path: ExpandPath("~/.cursor/skills")},
		{Source: a.Source(), Path: filepath.Join(cwd, ".cursor", "skills")},
	}
}

func (CursorAdapter) HooksConfigPaths(cwd string) []HookConfigPath {
	return []HookConfigPath{
		{Path: ExpandPath("~/.cursor/hooks.json"), CWD: cwd},
		{Path: filepath.Join(cwd, ".cursor", "hooks.json"), CWD: cwd},
	}
}

func (CursorAdapter) MCPConfigPaths(cwd string) []string {
	return []string{
		ExpandPath("~/.cursor/mcp.json"),
		filepath.Join(cwd, ".cursor", "mcp.json"),
	}
}

func (CursorAdapter) SkillSkipSubstrings() []string { return []string{"skills-cursor"} }
func (CursorAdapter) HooksFlat() bool               { return true }

// ClaudeAdapter 定义 Claude Code 配置布局。
type ClaudeAdapter struct{}

func (ClaudeAdapter) Source() string { return "claude" }

func (a ClaudeAdapter) SkillDirs(cwd string) []SkillDir {
	return []SkillDir{
		{Source: a.Source(), Path: ExpandPath("~/.claude/skills")},
		{Source: a.Source(), Path: filepath.Join(cwd, ".claude", "skills")},
	}
}

func (ClaudeAdapter) HooksConfigPaths(cwd string) []HookConfigPath {
	return []HookConfigPath{
		{Path: ExpandPath("~/.claude/settings.json"), CWD: cwd},
		{Path: filepath.Join(cwd, ".claude", "settings.json"), CWD: cwd},
		{Path: filepath.Join(cwd, "hooks", "hooks.json"), CWD: cwd},
	}
}

func (ClaudeAdapter) MCPConfigPaths(cwd string) []string {
	return []string{
		ExpandPath("~/.claude/.mcp.json"),
		ExpandPath("~/.claude/mcp.json"),
		filepath.Join(cwd, ".mcp.json"),
	}
}

func (ClaudeAdapter) SkillSkipSubstrings() []string { return nil }
func (ClaudeAdapter) HooksFlat() bool               { return false }

// CodexAdapter 定义 Codex 配置布局。
type CodexAdapter struct{}

func (CodexAdapter) Source() string { return "codex" }

func (a CodexAdapter) SkillDirs(cwd string) []SkillDir {
	return []SkillDir{
		{Source: a.Source(), Path: ExpandPath("~/.agents/skills")},
		{Source: a.Source(), Path: filepath.Join(cwd, ".agents", "skills")},
	}
}

func (CodexAdapter) HooksConfigPaths(cwd string) []HookConfigPath {
	return []HookConfigPath{
		{Path: ExpandPath("~/.codex/hooks.json"), CWD: cwd},
		{Path: filepath.Join(cwd, ".codex", "hooks.json"), CWD: cwd},
		{Path: filepath.Join(cwd, "hooks", "hooks.json"), CWD: cwd},
	}
}

func (CodexAdapter) MCPConfigPaths(cwd string) []string {
	return []string{
		ExpandPath("~/.codex/mcp.json"),
		filepath.Join(cwd, ".codex", "mcp.json"),
	}
}

func (CodexAdapter) SkillSkipSubstrings() []string { return nil }
func (CodexAdapter) HooksFlat() bool               { return false }

var eventNames = map[string]string{
	"sessionstart":         "session_start",
	"sessionend":           "session_end",
	"beforesubmitprompt":   "user_prompt_submit",
	"beforepromptsubmit":   "user_prompt_submit",
	"beforeprompt":         "user_prompt_submit",
	"userpromptsubmit":     "user_prompt_submit",
	"pretooluse":           "pre_tool_use",
	"posttooluse":          "post_tool_use",
	"posttoolusefailure":   "post_tool_use_failure",
	"beforeshellexecution": "before_shell",
	"beforeshellexec":      "before_shell",
	"aftershellexecution":  "after_shell",
	"aftershellexec":       "after_shell",
	"beforereadfile":       "before_read",
	"beforeread":           "before_read",
	"afterfileedit":        "after_edit",
	"afteredit":            "after_edit",
	"beforemcpexecution":   "before_mcp",
	"aftermcpexecution":    "after_mcp",
	"permissionrequest":    "before_mcp",
}

// ExpandPath 展开当前用户目录并返回绝对路径。
func ExpandPath(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			if path == "~" {
				path = home
			} else {
				path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
			}
		}
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return absolute
}

// NormalizeEventName 把 provider 事件名转换为内部事件名。
func NormalizeEventName(external string) string {
	normalized := strings.ReplaceAll(strings.ToLower(external), "_", "")
	if event, ok := eventNames[normalized]; ok {
		return event
	}
	return strings.ToLower(external)
}

// MatcherMatches 判断 hook matcher 是否匹配输入值。
func MatcherMatches(pattern, value string) bool {
	if pattern == "" {
		return true
	}
	matcher, err := regexp.Compile("(?i:" + pattern + ")")
	if err == nil {
		return matcher.MatchString(value)
	}
	// TODO(port): G-011，RE2 不支持的 Python 正则不能安全退化为字面匹配。
	return false
}

// DiscoverSkills 使用适配器声明的目录发现 skills。
func DiscoverSkills(adapter ConfigAdapter, cwd string) []NormalizedSkill {
	return scanSkillDirs(adapter.SkillDirs(cwd), adapter.SkillSkipSubstrings())
}

// LoadHooks 使用适配器声明的路径加载 hooks。
func LoadHooks(adapter ConfigAdapter, cwd string) []NormalizedHook {
	var hooks []NormalizedHook
	for _, config := range adapter.HooksConfigPaths(cwd) {
		content, err := SafeRead(config.Path)
		if err != nil {
			continue
		}
		parsed, err := parseHooksJSON([]byte(content), adapter.Source(), config.CWD, adapter.HooksFlat())
		if err != nil {
			continue
		}
		hooks = append(hooks, parsed...)
	}
	return hooks
}

// LoadMCPServers 使用适配器声明的路径加载 MCP servers。
func LoadMCPServers(adapter ConfigAdapter, cwd string) []NormalizedMCPServer {
	var servers []NormalizedMCPServer
	for _, path := range adapter.MCPConfigPaths(cwd) {
		content, err := SafeRead(path)
		if err != nil {
			continue
		}
		parsed, err := parseMCPServersJSON([]byte(content), adapter.Source())
		if err != nil {
			continue
		}
		servers = append(servers, parsed...)
	}
	return servers
}

func scanSkillDirs(paths []SkillDir, skipSubstrings []string) []NormalizedSkill {
	var skills []NormalizedSkill
	seen := make(map[string]struct{})
	for _, root := range paths {
		if containsAny(root.Path, skipSubstrings) {
			continue
		}
		matches, err := filepath.Glob(filepath.Join(root.Path, "*", "SKILL.md"))
		if err != nil {
			continue
		}
		for _, skillPath := range matches {
			skillID := filepath.Base(filepath.Dir(skillPath))
			key := root.Source + ":" + skillID
			if _, ok := seen[key]; ok {
				continue
			}
			content, err := SafeRead(skillPath)
			if err != nil {
				continue
			}
			metadata, body := ParseSkillFrontmatter(content)
			name := metadata["name"]
			if name == "" {
				name = skillID
			}
			description := metadata["description"]
			if description == "" {
				description = firstDescription(body)
			}
			if description == "" {
				description = "No description"
			}
			absolute, err := filepath.Abs(skillPath)
			if err != nil {
				absolute = filepath.Clean(skillPath)
			}
			seen[key] = struct{}{}
			skills = append(skills, NormalizedSkill{
				ID:          skillID,
				Name:        name,
				Description: description,
				Path:        absolute,
				Source:      root.Source,
			})
		}
	}
	return skills
}

func firstDescription(body string) string {
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		candidate := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#"))
		if candidate == "" {
			continue
		}
		if utf8.RuneCountInString(candidate) <= 140 {
			return candidate
		}
		return string([]rune(candidate)[:140])
	}
	return ""
}

func containsAny(value string, substrings []string) bool {
	for _, substring := range substrings {
		if strings.Contains(value, substring) {
			return true
		}
	}
	return false
}

type orderedJSONField struct {
	name  string
	value json.RawMessage
}

func decodeOrderedObject(data []byte) ([]orderedJSONField, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	start, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, ok := start.(json.Delim)
	if !ok || delimiter != '{' {
		return nil, fmt.Errorf("expected JSON object")
	}
	var fields []orderedJSONField
	positions := make(map[string]int)
	for decoder.More() {
		nameToken, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		name, ok := nameToken.(string)
		if !ok {
			return nil, fmt.Errorf("expected JSON object key")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		if index, exists := positions[name]; exists {
			fields[index].value = value
			continue
		}
		positions[name] = len(fields)
		fields = append(fields, orderedJSONField{name: name, value: value})
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, fmt.Errorf("unexpected JSON content")
		}
		return nil, err
	}
	return fields, nil
}

func objectField(fields []orderedJSONField, name string) (json.RawMessage, bool) {
	for _, field := range fields {
		if field.name == name {
			return field.value, true
		}
	}
	return nil, false
}

func parseHooksJSON(data []byte, source, cwd string, flat bool) ([]NormalizedHook, error) {
	root, err := decodeOrderedObject(data)
	if err != nil {
		return nil, err
	}
	rawHooks, ok := objectField(root, "hooks")
	if !ok {
		return nil, nil
	}
	events, err := decodeOrderedObject(rawHooks)
	if err != nil {
		return nil, nil
	}
	var result []NormalizedHook
	for _, externalEvent := range events {
		definitions := rawEntries(externalEvent.value)
		for _, rawDefinition := range definitions {
			definition, ok := decodeRawObject(rawDefinition)
			if !ok || explicitlyDisabled(definition) {
				continue
			}
			event := NormalizeEventName(externalEvent.name)
			if flat {
				if hook, ok := hookFromEntry(definition, event, source, cwd); ok {
					result = append(result, hook)
				}
				continue
			}
			matcher := rawString(definition["matcher"])
			nested := []json.RawMessage{rawDefinition}
			if raw, exists := definition["hooks"]; exists {
				if firstJSONByte(raw) != '[' {
					continue
				}
				nested = rawEntries(raw)
			}
			for _, rawEntry := range nested {
				entry, ok := decodeRawObject(rawEntry)
				if !ok || rawString(entry["type"]) == "prompt" || explicitlyDisabled(entry) {
					continue
				}
				hook, ok := hookFromEntry(entry, event, source, cwd)
				if !ok {
					continue
				}
				if matcher != "" && hook.Matcher == "" {
					hook.Matcher = matcher
				}
				result = append(result, hook)
			}
		}
	}
	return result, nil
}

func hookFromEntry(entry map[string]json.RawMessage, event, source, cwd string) (NormalizedHook, bool) {
	command := rawString(entry["command"])
	if command == "" {
		return NormalizedHook{}, false
	}
	return NormalizedHook{
		Event:      event,
		Command:    command,
		Matcher:    rawString(entry["matcher"]),
		Timeout:    rawSeconds(entry["timeout"], 0),
		FailClosed: jsonTruthy(entry["failClosed"]) || jsonTruthy(entry["fail_closed"]),
		Source:     source,
		CWD:        cwd,
	}, true
}

func parseMCPServersJSON(data []byte, source string) ([]NormalizedMCPServer, error) {
	root, err := decodeOrderedObject(data)
	if err != nil {
		return nil, err
	}
	rawServers, ok := objectField(root, "mcpServers")
	if !ok {
		return nil, nil
	}
	serverFields, err := decodeOrderedObject(rawServers)
	if err != nil {
		return nil, nil
	}
	servers := make([]NormalizedMCPServer, 0, len(serverFields))
	for _, field := range serverFields {
		config, ok := decodeRawObject(field.value)
		if !ok {
			continue
		}
		args, validArgs := rawStrings(config["args"])
		if !validArgs {
			return nil, fmt.Errorf("mcp server %s args must contain only strings", field.name)
		}
		servers = append(servers, NormalizedMCPServer{
			Name:    field.name,
			Command: rawString(config["command"]),
			Args:    args,
			Env:     rawStringMap(config["env"]),
			URL:     rawString(config["url"]),
			Headers: rawStringMap(config["headers"]),
			Timeout: rawSeconds(config["timeout"], 30*time.Second),
			Source:  source,
		})
	}
	return servers, nil
}

func decodeRawObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if firstJSONByte(raw) != '{' {
		return nil, false
	}
	var value map[string]json.RawMessage
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, false
	}
	return value, true
}

func rawEntries(raw json.RawMessage) []json.RawMessage {
	switch firstJSONByte(raw) {
	case '{':
		return []json.RawMessage{raw}
	case '[':
		var entries []json.RawMessage
		if json.Unmarshal(raw, &entries) == nil {
			return entries
		}
	}
	return nil
}

func firstJSONByte(raw json.RawMessage) byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0
	}
	return trimmed[0]
}

func rawString(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}

func rawStrings(raw json.RawMessage) ([]string, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return []string{}, true
	}
	var values []any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&values) != nil || values == nil {
		return []string{}, false
	}
	result := make([]string, 0, len(values))
	for _, value := range values {
		text, ok := value.(string)
		if !ok {
			return nil, false
		}
		result = append(result, text)
	}
	return result, true
}

func rawStringMap(raw json.RawMessage) map[string]string {
	var values map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&values) != nil || values == nil {
		return map[string]string{}
	}
	result := make(map[string]string, len(values))
	for key, value := range values {
		result[key] = pythonString(value)
	}
	return result
}

func pythonString(value any) string {
	switch typed := value.(type) {
	case nil:
		return "None"
	case bool:
		if typed {
			return "True"
		}
		return "False"
	case string:
		return typed
	case json.Number:
		return typed.String()
	default:
		return fmt.Sprint(typed)
	}
}

func rawSeconds(raw json.RawMessage, fallback time.Duration) time.Duration {
	if !jsonTruthy(raw) {
		return fallback
	}
	var number json.Number
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&number) == nil {
		if seconds, err := strconv.ParseFloat(number.String(), 64); err == nil {
			return time.Duration(seconds * float64(time.Second))
		}
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if seconds, err := strconv.ParseFloat(text, 64); err == nil {
			return time.Duration(seconds * float64(time.Second))
		}
	}
	return fallback
}

func explicitlyDisabled(entry map[string]json.RawMessage) bool {
	raw, ok := entry["enabled"]
	if !ok {
		return false
	}
	var enabled bool
	return json.Unmarshal(raw, &enabled) == nil && !enabled
}

func jsonTruthy(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return false
	}
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case string:
		return typed != ""
	case json.Number:
		number, err := strconv.ParseFloat(typed.String(), 64)
		return err == nil && number != 0
	case []any:
		return len(typed) != 0
	case map[string]any:
		return len(typed) != 0
	}
	return true
}
