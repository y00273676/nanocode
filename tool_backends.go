package main

import (
	"context"
	"fmt"
	"sync"
)

// ToolBackend 是可插拔工具执行后端。
type ToolBackend interface {
	Supports(Tool) bool
	Execute(context.Context, Tool, map[string]any) (ToolResult, error)
}

// BuiltinToolBackend 执行注册在 Tool.Handler 上的内置工具。
type BuiltinToolBackend struct {
	mu       sync.RWMutex
	handlers map[string]ToolHandler
}

// NewBuiltinToolBackend 从工具快照创建内置后端。
func NewBuiltinToolBackend(tools []Tool) *BuiltinToolBackend {
	handlers := make(map[string]ToolHandler)
	for _, tool := range tools {
		if tool.Handler != nil {
			handlers[tool.Name] = tool.Handler
		}
	}
	return &BuiltinToolBackend{handlers: handlers}
}

// Supports 报告该后端能否处理工具。
func (b *BuiltinToolBackend) Supports(tool Tool) bool {
	if tool.BackendKey == BackendBuiltin {
		return true
	}
	b.mu.RLock()
	_, ok := b.handlers[tool.Name]
	b.mu.RUnlock()
	return ok
}

// Execute 调用工具自身处理器或注册时捕获的处理器。
func (b *BuiltinToolBackend) Execute(_ context.Context, tool Tool, args map[string]any) (ToolResult, error) {
	handler := tool.Handler
	if handler == nil {
		b.mu.RLock()
		handler = b.handlers[tool.Name]
		b.mu.RUnlock()
	}
	if handler == nil {
		return ToolResult{}, NewFatalError(
			fmt.Sprintf("no handler for tool %s", tool.Name),
			ErrorTypeTool,
			"",
		)
	}
	return handler(args)
}

// SkillToolBackend 实现 list_skills 和 load_skill 虚拟工具。
type SkillToolBackend struct {
	skills []NormalizedSkill
}

// NewSkillToolBackend 保存 skill 列表快照。
func NewSkillToolBackend(skills []NormalizedSkill) *SkillToolBackend {
	return &SkillToolBackend{skills: append([]NormalizedSkill(nil), skills...)}
}

// Supports 报告该工具是否属于 skill 后端。
func (*SkillToolBackend) Supports(tool Tool) bool { return tool.BackendKey == BackendSkill }

// Execute 执行 skill 虚拟工具。
func (b *SkillToolBackend) Execute(_ context.Context, tool Tool, args map[string]any) (ToolResult, error) {
	switch tool.Name {
	case "list_skills":
		return SuccessResult(ListSkillsText(b.skills), nil, nil), nil
	case "load_skill":
		query, _ := args["skill"].(string)
		matches := FindSkillMatches(b.skills, query)
		if len(matches) == 0 {
			return ToolResult{}, NewFatalError(
				"skill not found: "+query,
				ErrorType("skill_not_found"),
				"Use list_skills to see available skills",
			)
		}
		if len(matches) > 1 {
			options := ""
			for index, skill := range matches {
				if index == 10 {
					break
				}
				options += fmt.Sprintf("- %s | %s [%s] — %s\n", skill.ID, skill.Name, skill.Source, skill.Path)
			}
			return ToolResult{}, NewFatalError(
				"skill query matched multiple skills:\n"+options[:len(options)-1],
				ErrorType("skill_ambiguous"),
				"Provide a more specific skill name or id",
			)
		}
		body, err := LoadSkillBody(matches[0].Path)
		if err != nil {
			return ToolResult{}, err
		}
		return SuccessResult(body, nil, nil), nil
	default:
		return ToolResult{}, NewFatalError(
			fmt.Sprintf("unknown skill tool %s", tool.Name),
			ErrorTypeTool,
			"",
		)
	}
}

// MCPToolExecutor 是 registry 需要的最小 MCP 调用接口。
//
// B-005 落地后由 MCPManager 直接实现或在构造处提供适配器。
type MCPToolExecutor interface {
	CallResult(context.Context, string, map[string]any) (ToolResult, error)
}

// MCPToolBackend 将 MCP 工具调用委派给其执行器。
type MCPToolBackend struct{ executor MCPToolExecutor }

// NewMCPToolBackend 创建 MCP 工具后端。
func NewMCPToolBackend(executor MCPToolExecutor) *MCPToolBackend {
	return &MCPToolBackend{executor: executor}
}

// Supports 报告工具是否由 MCP 后端执行。
func (*MCPToolBackend) Supports(tool Tool) bool { return tool.BackendKey == BackendMCP }

// Execute 委派 MCP 调用；空执行器按结构化工具错误处理。
func (b *MCPToolBackend) Execute(ctx context.Context, tool Tool, args map[string]any) (ToolResult, error) {
	if b == nil || b.executor == nil {
		return ToolResult{}, NewFatalError("MCP backend is unavailable", ErrorTypeTool, "")
	}
	return b.executor.CallResult(ctx, tool.Name, args)
}
