package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
)

// MCPServerAuthorizer 在创建进程或网络连接前审批 server 启动。
type MCPServerAuthorizer func(ApprovalRequest) (ApprovalDecision, error)

type managedMCPClient interface {
	Start(context.Context) error
	Shutdown(context.Context) error
	RefreshTools(context.Context) (bool, error)
	Tools() []map[string]any
	QualifiedName(string) string
	CallToolResult(context.Context, string, map[string]any) (ToolResult, error)
	ServerName() string
}

type mcpClientFactory func(NormalizedMCPServer, *SandboxPolicy) managedMCPClient

// MCPManager 管理多个 MCP server 及完整工具索引。
type MCPManager struct {
	servers    []NormalizedMCPServer
	sandbox    *SandboxPolicy
	authorizer MCPServerAuthorizer

	opMu sync.Mutex
	mu   sync.Mutex

	clients     map[string]managedMCPClient
	clientOrder []string
	toolIndex   map[string]managedMCPClient
	indexErr    error
	newClient   mcpClientFactory
}

// NewMCPManager 创建尚未启动 server 的 manager。
func NewMCPManager(
	servers []NormalizedMCPServer,
	sandbox *SandboxPolicy,
	authorizer MCPServerAuthorizer,
) *MCPManager {
	return &MCPManager{
		servers: append([]NormalizedMCPServer(nil), servers...), sandbox: sandbox, authorizer: authorizer,
		clients: make(map[string]managedMCPClient), toolIndex: make(map[string]managedMCPClient),
		newClient: func(server NormalizedMCPServer, sandbox *SandboxPolicy) managedMCPClient {
			return NewMCPClient(server, sandbox)
		},
	}
}

// MCPManagerFromConfig 创建 manager 并启动全部 server。
func MCPManagerFromConfig(
	ctx context.Context,
	servers []NormalizedMCPServer,
	sandbox *SandboxPolicy,
	authorizer MCPServerAuthorizer,
) (*MCPManager, []string) {
	manager := NewMCPManager(servers, sandbox, authorizer)
	return manager, manager.StartAll(ctx)
}

// StartAll 依次审批并启动尚未连接的 server。
func (m *MCPManager) StartAll(ctx context.Context) []string {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	errorsList := make([]string, 0)
	seenServers := make(map[string]struct{}, len(m.servers))
	for _, server := range m.servers {
		if _, duplicate := seenServers[server.Name]; duplicate {
			errorsList = append(errorsList, server.Name+": MCP server name collision: "+server.Name)
			continue
		}
		seenServers[server.Name] = struct{}{}
		m.mu.Lock()
		_, exists := m.clients[server.Name]
		m.mu.Unlock()
		if exists {
			continue
		}
		if err := m.authorizeStart(server); err != nil {
			errorsList = append(errorsList, server.Name+": "+err.Error())
			continue
		}
		client := m.newClient(server, m.sandbox)
		if client == nil {
			errorsList = append(errorsList, server.Name+": MCP client factory returned nil")
			continue
		}
		if err := client.Start(ctx); err != nil {
			_ = client.Shutdown(context.Background())
			errorsList = append(errorsList, server.Name+": "+err.Error())
			continue
		}

		m.mu.Lock()
		collision := m.clientToolCollisionLocked(client)
		if collision == nil {
			m.clients[server.Name] = client
			m.clientOrder = append(m.clientOrder, server.Name)
			for _, tool := range client.Tools() {
				name := tool["name"].(string)
				m.toolIndex[client.QualifiedName(name)] = client
			}
		}
		m.mu.Unlock()
		if collision != nil {
			_ = client.Shutdown(context.Background())
			errorsList = append(errorsList, server.Name+": "+collision.Error())
		}
	}
	return errorsList
}

func (m *MCPManager) authorizeStart(server NormalizedMCPServer) error {
	if m.authorizer == nil {
		return nil
	}
	request := mcpStartRequest(server)
	if request == nil {
		return nil
	}
	decision, err := callMCPServerAuthorizer(m.authorizer, *request)
	if err != nil {
		return err
	}
	switch decision.Decision {
	case DecisionOnce, DecisionSession:
		return nil
	case DecisionDeny:
		reason := decision.Reason
		if reason == "" {
			reason = "denied by approval policy"
		}
		return errors.New("approval denied: " + reason)
	default:
		return errors.New("MCP authorizer must return once, session, or deny")
	}
}

func callMCPServerAuthorizer(
	authorizer MCPServerAuthorizer,
	request ApprovalRequest,
) (decision ApprovalDecision, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%v", recovered)
		}
	}()
	return authorizer(request)
}

func mcpStartRequest(server NormalizedMCPServer) *ApprovalRequest {
	if server.Command != "" {
		target := strings.Join(append([]string{server.Command}, server.Args...), " ")
		return &ApprovalRequest{
			ToolName: "mcp_server__" + server.Name,
			Args: map[string]any{
				"server": server.Name, "command": server.Command, "args": append([]string(nil), server.Args...),
			},
			SideEffects: SideEffectMetadata{
				Mutating: true, External: true, Description: "Starts a local MCP server process",
			},
			Targets: []string{target},
		}
	}
	if server.URL != "" {
		return &ApprovalRequest{
			ToolName: "mcp_server__" + server.Name,
			Args:     map[string]any{"server": server.Name, "url": server.URL},
			SideEffects: SideEffectMetadata{
				External: true, Network: true, Description: "Connects to a remote MCP server",
			},
			Targets: []string{server.URL},
		}
	}
	return nil
}

// Shutdown 关闭全部 client 并清空索引。
func (m *MCPManager) Shutdown(ctx context.Context) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	clients := make([]managedMCPClient, 0, len(m.clientOrder))
	for _, name := range m.clientOrder {
		clients = append(clients, m.clients[name])
	}
	clear(m.clients)
	m.clientOrder = nil
	clear(m.toolIndex)
	m.indexErr = nil
	m.mu.Unlock()

	shutdownErrors := make([]error, 0)
	for _, client := range clients {
		if err := client.Shutdown(ctx); err != nil {
			shutdownErrors = append(shutdownErrors, err)
		}
	}
	return errors.Join(shutdownErrors...)
}

// ToolSchemas 刷新工具后生成 Messages API schema。
func (m *MCPManager) ToolSchemas(ctx context.Context) ([]map[string]any, error) {
	if err := m.refreshTools(ctx); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	schemas := make([]map[string]any, 0, len(m.toolIndex))
	for _, serverName := range m.clientOrder {
		client := m.clients[serverName]
		for _, tool := range client.Tools() {
			name := tool["name"].(string)
			inputSchema := map[string]any{"type": "object", "properties": map[string]any{}}
			if rawSchema, exists := tool["inputSchema"]; exists && rawSchema != nil {
				parsed, ok := rawSchema.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("MCP tool %s has non-object inputSchema", client.QualifiedName(name))
				}
				inputSchema = parsed
			}
			description, _ := tool["description"].(string)
			if description == "" {
				description = "MCP tool from " + serverName
			}
			schemas = append(schemas, map[string]any{
				"name": client.QualifiedName(name), "description": description, "input_schema": inputSchema,
			})
		}
	}
	return schemas, nil
}

// CallResult 调用已索引工具并保留结构化结果。
func (m *MCPManager) CallResult(
	ctx context.Context,
	qualifiedName string,
	arguments map[string]any,
) (ToolResult, error) {
	if err := m.refreshTools(ctx); err != nil {
		return ToolResult{}, classifyMCPError(err)
	}
	m.mu.Lock()
	client := m.toolIndex[qualifiedName]
	m.mu.Unlock()
	if client == nil {
		return ToolResult{}, NewFatalError(
			"unknown MCP tool "+qualifiedName,
			"tool_not_found",
			"Use tools from the MCP tools/list response",
		)
	}
	result, err := client.CallToolResult(ctx, qualifiedName, arguments)
	if err != nil {
		return ToolResult{}, classifyMCPError(err)
	}
	return result, nil
}

// Call 兼容旧调用方并返回模型文本。
func (m *MCPManager) Call(ctx context.Context, qualifiedName string, arguments map[string]any) (string, error) {
	result, err := m.CallResult(ctx, qualifiedName, arguments)
	if err != nil {
		return "", err
	}
	if result.IsFailure() {
		return "", NewFatalError(result.Content, result.ErrorType, "")
	}
	return result.ToModelText()
}

func (m *MCPManager) refreshTools(ctx context.Context) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	clients := make([]managedMCPClient, 0, len(m.clientOrder))
	for _, name := range m.clientOrder {
		clients = append(clients, m.clients[name])
	}
	m.mu.Unlock()
	changed := false
	for _, client := range clients {
		refreshed, err := client.RefreshTools(ctx)
		if err != nil {
			return err
		}
		changed = changed || refreshed
	}
	if !changed {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.indexErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rebuildToolIndexLocked()
}

func (m *MCPManager) clientToolCollisionLocked(client managedMCPClient) error {
	seen := make(map[string]struct{})
	for _, tool := range client.Tools() {
		name, ok := tool["name"].(string)
		if !ok || name == "" {
			return errors.New("MCP tool has no valid name")
		}
		qualifiedName := client.QualifiedName(name)
		if _, duplicate := seen[qualifiedName]; duplicate {
			return fmt.Errorf("MCP tool name collision: %s", qualifiedName)
		}
		if _, collision := m.toolIndex[qualifiedName]; collision {
			return fmt.Errorf("MCP tool name collision: %s", qualifiedName)
		}
		seen[qualifiedName] = struct{}{}
	}
	return nil
}

func (m *MCPManager) rebuildToolIndexLocked() error {
	index := make(map[string]managedMCPClient)
	for _, serverName := range m.clientOrder {
		client := m.clients[serverName]
		for _, tool := range client.Tools() {
			name, ok := tool["name"].(string)
			if !ok || name == "" {
				clear(m.toolIndex)
				m.indexErr = errors.New("MCP tool has no valid name")
				return m.indexErr
			}
			qualifiedName := client.QualifiedName(name)
			if _, exists := index[qualifiedName]; exists {
				clear(m.toolIndex)
				m.indexErr = fmt.Errorf("MCP tool name collision: %s", qualifiedName)
				return m.indexErr
			}
			index[qualifiedName] = client
		}
	}
	m.toolIndex = index
	m.indexErr = nil
	return nil
}

// ServerNames 返回启动成功的 server 名称，顺序与配置一致。
func (m *MCPManager) ServerNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.clientOrder...)
}

func classifyMCPError(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	var retryable *RetryableError
	if errors.As(err, &retryable) {
		return err
	}
	var fatal *FatalError
	if errors.As(err, &fatal) {
		return err
	}
	var networkError net.Error
	var pathError *os.PathError
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) ||
		errors.As(err, &networkError) || errors.As(err, &pathError) {
		return NewRetryableError(err.Error(), ErrorTypeRetryable, "", 0, false)
	}
	return NewFatalError(err.Error(), "mcp_error", "")
}
