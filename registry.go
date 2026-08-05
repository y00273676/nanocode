package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

var skillTools = []Tool{
	{
		Name: "list_skills", Description: "List available skills with ids, names, sources, and descriptions",
		Category: ToolCategorySkill, BackendKey: BackendSkill, ParallelSafe: true,
	},
	{
		Name: "load_skill", Description: "Load the full body of a relevant skill by id, name, or path",
		Params:   []Param{{Name: "skill", Type: "string", Description: "Skill id, name, or path"}},
		Category: ToolCategorySkill, BackendKey: BackendSkill, ParallelSafe: true,
	},
}

// MCPToolCatalog 是 registry 同步动态 MCP schema 所需的最小接口。
//
// B-005 的 MCPManager 落地后应实现此接口或在 RegisterMCP 处加一个薄适配器。
type MCPToolCatalog interface {
	ToolSchemas(context.Context) ([]map[string]any, error)
}

// MCPRegistryClient 组合动态 schema 与 MCP 工具调用能力。
type MCPRegistryClient interface {
	MCPToolCatalog
	MCPToolExecutor
}

// RegistryRunOptions 描述单次工具调用的可选执行边界。
type RegistryRunOptions struct {
	Hooks           *HookRunner
	OnRetry         RetryObserver
	ApprovalContext map[string]string
	Context         context.Context
	RetryOptions    RetryOptions
}

// RegistryOptions 描述完整工具注册表的可选依赖。
type RegistryOptions struct {
	MCP            MCPRegistryClient
	Subagent       SubagentExecutor
	Skills         []NormalizedSkill
	Store          SnapshotRecorder
	Sandbox        *SandboxPolicy
	ApprovalPolicy *ApprovalPolicy
	Cancellation   *CancellationToken
}

// ToolRegistry 以稳定顺序保存工具并按后端顺序委派执行。
type ToolRegistry struct {
	mu           sync.RWMutex
	tools        map[string]Tool
	toolOrder    []string
	backends     []ToolBackend
	mcp          MCPRegistryClient
	mcpToolNames map[string]struct{}
	mcpVersion   uint64

	approvalPolicy *ApprovalPolicy
}

// NewToolRegistry 创建空工具注册表。
func NewToolRegistry(approvalPolicy *ApprovalPolicy) *ToolRegistry {
	return &ToolRegistry{
		tools:          make(map[string]Tool),
		mcpToolNames:   make(map[string]struct{}),
		approvalPolicy: approvalPolicy,
	}
}

// MakeRegistry 按 builtin、skills、subagent、MCP 顺序组装完整工具注册表。
func MakeRegistry(options RegistryOptions) (*ToolRegistry, error) {
	store := options.Store
	if store == nil {
		store = NewSnapshotStore()
	}
	registry := NewToolRegistry(options.ApprovalPolicy)
	registry.RegisterBuiltins(MakeBuiltinTools(store, options.Sandbox, options.Cancellation))
	registry.RegisterSkills(options.Skills)
	registry.RegisterSubagent(options.Subagent)
	if options.MCP != nil {
		if err := registry.RegisterMCP(options.MCP); err != nil {
			return nil, err
		}
	}
	return registry, nil
}

// Register 添加工具；同名注册替换定义但保持首次出现的 schema 顺序。
func (r *ToolRegistry) Register(tool Tool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if _, exists := r.tools[tool.Name]; !exists {
		r.toolOrder = append(r.toolOrder, tool.Name)
	}
	r.tools[tool.Name] = tool
	r.mu.Unlock()
}

// AddBackend 追加一个后端，执行时始终使用第一个支持工具的后端。
func (r *ToolRegistry) AddBackend(backend ToolBackend) {
	if r == nil || backend == nil {
		return
	}
	r.mu.Lock()
	r.backends = append(r.backends, backend)
	r.mu.Unlock()
}

// RegisterBuiltins 注册内置工具及其后端。
func (r *ToolRegistry) RegisterBuiltins(tools []Tool) {
	for _, tool := range tools {
		r.Register(tool)
	}
	r.AddBackend(NewBuiltinToolBackend(tools))
}

// RegisterSkills 注册内置的 skill 虚拟工具及其后端。
func (r *ToolRegistry) RegisterSkills(skills []NormalizedSkill) {
	if len(skills) == 0 {
		return
	}
	for _, tool := range skillTools {
		r.Register(tool)
	}
	r.AddBackend(NewSkillToolBackend(skills))
}

// RegisterSubagent 注册只读子 agent 工具及其后端。
func (r *ToolRegistry) RegisterSubagent(executor SubagentExecutor) {
	if r == nil || executor == nil {
		return
	}
	r.Register(SpawnAgentTool())
	r.AddBackend(NewSubagentToolBackend(executor))
}

// RegisterMCP 注册 MCP catalog/caller，并立即同步其动态工具。
func (r *ToolRegistry) RegisterMCP(client MCPRegistryClient) error {
	if r == nil || client == nil {
		return nil
	}
	r.mu.Lock()
	r.mcp = client
	r.mcpVersion++
	version := r.mcpVersion
	r.removeMCPBackendsLocked()
	r.mu.Unlock()
	if err := r.RefreshMCPTools(); err != nil {
		return err
	}
	r.mu.Lock()
	if r.mcpVersion == version {
		r.backends = append(r.backends, NewMCPToolBackend(client))
	}
	r.mu.Unlock()
	return nil
}

func (r *ToolRegistry) removeMCPBackendsLocked() {
	filtered := r.backends[:0]
	for _, backend := range r.backends {
		if _, ok := backend.(*MCPToolBackend); ok {
			continue
		}
		filtered = append(filtered, backend)
	}
	r.backends = filtered
}

// RefreshMCPTools 同步 MCP 动态工具，且不在 registry 锁内调用外部 catalog。
func (r *ToolRegistry) RefreshMCPTools(contextValues ...context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	client, version := r.mcp, r.mcpVersion
	r.mu.RUnlock()
	if client == nil {
		return nil
	}
	ctx := context.Background()
	if len(contextValues) > 0 && contextValues[0] != nil {
		ctx = contextValues[0]
	}
	schemas, err := client.ToolSchemas(ctx)
	if err != nil {
		return err
	}
	tools := make([]Tool, 0, len(schemas))
	current := make(map[string]struct{}, len(schemas))
	for _, schema := range schemas {
		name, ok := schema["name"].(string)
		if !ok || name == "" {
			continue
		}
		description, _ := schema["description"].(string)
		inputSchema, _ := schema["input_schema"].(map[string]any)
		current[name] = struct{}{}
		tools = append(tools, Tool{
			Name: name, Description: description, InputSchema: inputSchema,
			Category: ToolCategoryMCP, BackendKey: BackendMCP,
			SideEffects: SideEffectMetadata{External: true, Network: true},
			BeforeHooks: []HookBinding{{Event: "before_mcp"}},
			AfterHooks:  []HookBinding{{Event: "after_mcp"}},
		})
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.mcpVersion != version {
		return nil
	}
	for name := range r.mcpToolNames {
		if _, present := current[name]; present {
			continue
		}
		if tool, ok := r.tools[name]; ok && tool.BackendKey == BackendMCP {
			delete(r.tools, name)
			r.removeToolNameLocked(name)
		}
	}
	for _, tool := range tools {
		if _, exists := r.tools[tool.Name]; !exists {
			r.toolOrder = append(r.toolOrder, tool.Name)
		}
		r.tools[tool.Name] = tool
	}
	r.mcpToolNames = current
	return nil
}

func (r *ToolRegistry) removeToolNameLocked(name string) {
	for index, candidate := range r.toolOrder {
		if candidate != name {
			continue
		}
		r.toolOrder = append(r.toolOrder[:index], r.toolOrder[index+1:]...)
		return
	}
}

// Get 返回工具定义的副本。
func (r *ToolRegistry) Get(name string) (Tool, bool) {
	if r == nil {
		return Tool{}, false
	}
	r.mu.RLock()
	tool, ok := r.tools[name]
	r.mu.RUnlock()
	return tool, ok
}

// Schema 返回按注册顺序排列的模型工具 schema。
func (r *ToolRegistry) Schema(contextValues ...context.Context) ([]map[string]any, error) {
	if r == nil {
		return nil, nil
	}
	if err := r.RefreshMCPTools(contextValues...); err != nil {
		return nil, err
	}
	r.mu.RLock()
	tools := make([]Tool, 0, len(r.toolOrder))
	for _, name := range r.toolOrder {
		if tool, ok := r.tools[name]; ok {
			tools = append(tools, tool)
		}
	}
	r.mu.RUnlock()
	schema := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		schema = append(schema, tool.Schema())
	}
	return schema, nil
}

// RunResult 执行 hooks、校验、审批、后端和重试，并返回结构化结果。
func (r *ToolRegistry) RunResult(name string, args map[string]any, optionValues ...RegistryRunOptions) ToolResult {
	if r == nil {
		return FatalResult(ErrorTypeTool, "tool registry is unavailable", "", nil, nil)
	}
	options := RegistryRunOptions{}
	if len(optionValues) > 0 {
		options = optionValues[0]
	}
	tool, found := r.Get(name)
	if !found {
		return FatalResult(
			ErrorType("tool_not_found"),
			fmt.Sprintf("Tool '%s' does not exist", name),
			"Use only tools from the provided schema",
			nil,
			nil,
		)
	}

	currentArgs := cloneAnyMap(args)
	if options.Hooks != nil {
		updated, denial := options.Hooks.BeforeTool(tool, currentArgs)
		if denial != "" {
			result := FatalResult(ErrorType("hook_denied"), denial, "Adjust the request or disable the hook", nil, nil)
			return r.finishResult(options.Hooks, tool, currentArgs, result)
		}
		if updated == nil {
			result := FatalResult(ErrorType("hook_denied"), "denied by hook", "", nil, nil)
			return r.finishResult(options.Hooks, tool, map[string]any{}, result)
		}
		currentArgs = updated
	}

	result, afterArgs := r.runValidated(tool, currentArgs, options)
	return r.finishResult(options.Hooks, tool, afterArgs, result)
}

func (r *ToolRegistry) runValidated(tool Tool, args map[string]any, options RegistryRunOptions) (ToolResult, map[string]any) {
	validated, err := tool.ValidateArgs(args)
	if err != nil {
		return registryErrorResult(err), args
	}
	if r.approvalPolicy != nil {
		decision := r.approvalPolicy.Decide(tool, validated, options.ApprovalContext)
		if decision.Decision == DecisionDeny {
			message := decision.Reason
			if message == "" {
				message = fmt.Sprintf("approval denied for tool '%s'", tool.Name)
			}
			return FatalResult(ErrorType("approval_denied"), message, "Ask the user to approve this side effect and retry.", nil, nil), validated
		}
	}

	ctx := options.Context
	if ctx == nil {
		ctx = context.Background()
	}
	retryOptions := options.RetryOptions
	if options.OnRetry != nil {
		retryOptions.OnRetry = options.OnRetry
	}
	result, err := RetryWithBackoff(ctx, func() (ToolResult, error) {
		return r.execute(ctx, tool, validated)
	}, retryOptions)
	if err != nil {
		return registryErrorResult(err), validated
	}
	return result, validated
}

func (r *ToolRegistry) finishResult(hooks *HookRunner, tool Tool, args map[string]any, result ToolResult) ToolResult {
	text, err := result.ToModelText()
	if err != nil {
		result = FormatToolError(fmt.Errorf("serializing tool result: %w", err))
		text, err = result.ToModelText()
		if err != nil {
			text = `{"error":true,"retryable":false,"type":"internal_error","message":"failed to serialize tool result"}`
		}
	}
	if hooks != nil {
		hooks.AfterTool(tool, args, text)
	}
	return result
}

func registryErrorResult(err error) ToolResult {
	var retryable *RetryableError
	if errors.As(err, &retryable) {
		return RetryExhaustedResult(err.Error(), MaxRetries)
	}
	return FormatToolError(err)
}

// Run 保留旧调用方所需的模型文本返回形式。
func (r *ToolRegistry) Run(name string, args map[string]any, optionValues ...RegistryRunOptions) string {
	result := r.RunResult(name, args, optionValues...)
	text, err := result.ToModelText()
	if err == nil {
		return text
	}
	failure := FormatToolError(fmt.Errorf("serializing tool result: %w", err))
	text, encodeErr := failure.ToModelText()
	if encodeErr != nil {
		return `{"error":true,"retryable":false,"type":"internal_error","message":"failed to serialize tool result"}`
	}
	return text
}

// RunResultWithAudit 是 RunResult 的可读别名，审计通过 RegistryRunOptions.OnRetry 注入。
func (r *ToolRegistry) RunResultWithAudit(name string, args map[string]any, options RegistryRunOptions) ToolResult {
	return r.RunResult(name, args, options)
}

func (r *ToolRegistry) execute(ctx context.Context, tool Tool, args map[string]any) (ToolResult, error) {
	r.mu.RLock()
	backends := append([]ToolBackend(nil), r.backends...)
	r.mu.RUnlock()
	for _, backend := range backends {
		result, supported, err := invokeBackend(ctx, backend, tool, args)
		if err != nil {
			return ToolResult{}, err
		}
		if supported {
			return result, nil
		}
	}
	return ToolResult{}, NewFatalError(
		fmt.Sprintf("No backend available for tool '%s'", tool.Name),
		ErrorType("backend_not_found"),
		"",
	)
}

// invokeBackend 将插件后端的 panic 约束为常规工具错误边界。
func invokeBackend(ctx context.Context, backend ToolBackend, tool Tool, args map[string]any) (result ToolResult, supported bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("tool backend panic: %v", recovered)
		}
	}()
	if !backend.Supports(tool) {
		return ToolResult{}, false, nil
	}
	result, err = backend.Execute(ctx, tool, args)
	return result, true, err
}

// GetToolCategory 返回工具类别；未注册时返回空串。
func (r *ToolRegistry) GetToolCategory(name string) string {
	tool, ok := r.Get(name)
	if !ok {
		return ""
	}
	return tool.Category
}
