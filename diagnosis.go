package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"time"
)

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
	providerErrors := make([]string, 0, 1)
	keys, available, llmConfigErr := llmConfigurationStatus()
	if llmConfigErr != nil {
		providerErrors = append(providerErrors, llmConfigErr.Error())
	}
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
