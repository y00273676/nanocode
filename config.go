package main

import (
	"os"
	"strings"
	"time"
)

// NormalizedSkill 是跨 provider 的 skill 描述。
type NormalizedSkill struct {
	ID          string
	Name        string
	Description string
	Path        string
	Source      string
}

// NormalizedHook 是跨 provider 的 hook 描述。
type NormalizedHook struct {
	Event      string
	Command    string
	Matcher    string
	Timeout    time.Duration
	FailClosed bool
	Source     string
	CWD        string
}

// NormalizedMCPServer 是跨 provider 的 MCP server 描述。
type NormalizedMCPServer struct {
	Name    string
	Command string
	Args    []string
	Env     map[string]string
	URL     string
	Headers map[string]string
	Timeout time.Duration
	Source  string
}

// NanocodeConfig 汇总所有启用 provider 的归一化配置。
type NanocodeConfig struct {
	Skills     []NormalizedSkill
	Hooks      []NormalizedHook
	MCPServers []NormalizedMCPServer
	Providers  []string
}

// AdapterRegistration 把 provider 名称与适配器显式绑定。
type AdapterRegistration struct {
	Name    string
	Adapter ConfigAdapter
}

// DefaultAdapterRegistry 返回按默认优先级排列的适配器。
func DefaultAdapterRegistry() []AdapterRegistration {
	return []AdapterRegistration{
		{Name: "cursor", Adapter: CursorAdapter{}},
		{Name: "claude", Adapter: ClaudeAdapter{}},
		{Name: "codex", Adapter: CodexAdapter{}},
	}
}

// EnabledProviders 从环境变量读取 provider 合并顺序。
func EnabledProviders() []string {
	raw, configured := os.LookupEnv("NANOCODE_PROVIDERS")
	if !configured {
		raw = "cursor,claude,codex"
	}
	parts := strings.Split(raw, ",")
	providers := make([]string, 0, len(parts))
	for _, part := range parts {
		if name := strings.TrimSpace(part); name != "" {
			providers = append(providers, name)
		}
	}
	return providers
}

// LoadAll 加载并按 provider 顺序合并 skills、hooks 和 MCP 配置。
func LoadAll(cwd string) NanocodeConfig {
	return loadAllWithRegistry(cwd, DefaultAdapterRegistry())
}

func loadAllWithRegistry(cwd string, registry []AdapterRegistration) NanocodeConfig {
	if cwd == "" {
		if current, err := os.Getwd(); err == nil {
			cwd = current
		}
	}
	providers := EnabledProviders()
	adapters := make(map[string]ConfigAdapter, len(registry))
	for _, registration := range registry {
		adapters[registration.Name] = registration.Adapter
	}

	var skills []NormalizedSkill
	hooks := make([]NormalizedHook, 0)
	var servers []NormalizedMCPServer
	for _, name := range providers {
		adapter, ok := adapters[name]
		if !ok {
			continue
		}
		skills = append(skills, DiscoverSkills(adapter, cwd)...)
		hooks = append(hooks, LoadHooks(adapter, cwd)...)
		servers = append(servers, LoadMCPServers(adapter, cwd)...)
	}

	return NanocodeConfig{
		Skills:     mergeSkills(skills),
		Hooks:      hooks,
		MCPServers: mergeMCPServers(servers),
		Providers:  providers,
	}
}

func mergeSkills(items []NormalizedSkill) []NormalizedSkill {
	merged := make([]NormalizedSkill, 0, len(items))
	positions := make(map[string]int, len(items))
	for _, skill := range items {
		key := skill.Source + ":" + skill.ID
		if index, ok := positions[key]; ok {
			merged[index] = skill
			continue
		}
		positions[key] = len(merged)
		merged = append(merged, skill)
	}
	return merged
}

func mergeMCPServers(items []NormalizedMCPServer) []NormalizedMCPServer {
	merged := make([]NormalizedMCPServer, 0, len(items))
	positions := make(map[string]int, len(items))
	for _, server := range items {
		if index, ok := positions[server.Name]; ok {
			merged[index] = server
			continue
		}
		positions[server.Name] = len(merged)
		merged = append(merged, server)
	}
	return merged
}
