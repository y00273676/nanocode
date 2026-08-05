package main

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"
)

type fakeManagedMCPClient struct {
	serverName string

	mu             sync.Mutex
	tools          []map[string]any
	refreshedTools []map[string]any
	refreshChanged bool
	refreshErr     error
	startErr       error
	callResult     ToolResult
	callErr        error
	startCalls     int
	shutdownCalls  int
	refreshCalls   int
}

func (c *fakeManagedMCPClient) Start(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.startCalls++
	return c.startErr
}

func (c *fakeManagedMCPClient) Shutdown(context.Context) error {
	c.mu.Lock()
	c.shutdownCalls++
	c.mu.Unlock()
	return nil
}

func (c *fakeManagedMCPClient) RefreshTools(context.Context) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshCalls++
	if c.refreshErr != nil {
		return false, c.refreshErr
	}
	if c.refreshChanged {
		c.tools = cloneToolSlice(c.refreshedTools)
	}
	return c.refreshChanged, nil
}

func (c *fakeManagedMCPClient) Tools() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return cloneToolSlice(c.tools)
}

func (c *fakeManagedMCPClient) QualifiedName(name string) string {
	return "mcp__" + c.serverName + "__" + name
}

func (c *fakeManagedMCPClient) CallToolResult(
	context.Context,
	string,
	map[string]any,
) (ToolResult, error) {
	return c.callResult, c.callErr
}

func (c *fakeManagedMCPClient) ServerName() string { return c.serverName }

func cloneToolSlice(source []map[string]any) []map[string]any {
	result := make([]map[string]any, len(source))
	for index, tool := range source {
		result[index] = cloneObject(tool)
	}
	return result
}

func TestMCPManagerApprovalPrecedesClientCreation(t *testing.T) {
	servers := []NormalizedMCPServer{
		{Name: "local", Command: "local-server", Args: []string{"--safe"}},
		{Name: "remote", URL: "https://example.test/mcp"},
	}
	policy := NewApprovalPolicy(nil, false, true, nil)
	manager := NewMCPManager(servers, nil, func(request ApprovalRequest) (ApprovalDecision, error) {
		return policy.DecideRequest(request), nil
	})
	created := 0
	manager.newClient = func(server NormalizedMCPServer, _ *SandboxPolicy) managedMCPClient {
		created++
		return &fakeManagedMCPClient{serverName: server.Name}
	}
	errorsList := manager.StartAll(t.Context())
	if created != 0 || len(errorsList) != 2 {
		t.Fatalf("created=%d errors=%v", created, errorsList)
	}
	for _, message := range errorsList {
		if !stringsContains(message, "approval denied") {
			t.Fatalf("approval error = %q", message)
		}
	}
}

func TestMCPManagerApprovalMetadataAndSessionReuse(t *testing.T) {
	servers := []NormalizedMCPServer{
		{Name: "local", Command: "local-server", Args: []string{"--safe"}},
		{Name: "remote", URL: "https://example.test/mcp"},
	}
	var requests []ApprovalRequest
	responderCalls := 0
	policy := NewApprovalPolicy(func(request ApprovalRequest) (ApprovalDecision, error) {
		responderCalls++
		requests = append(requests, request)
		return ApprovalDecision{Decision: DecisionSession}, nil
	}, false, true, nil)
	manager := NewMCPManager(servers, nil, func(request ApprovalRequest) (ApprovalDecision, error) {
		return policy.DecideRequest(request), nil
	})
	manager.newClient = func(server NormalizedMCPServer, _ *SandboxPolicy) managedMCPClient {
		return &fakeManagedMCPClient{serverName: server.Name}
	}
	if errorsList := manager.StartAll(t.Context()); len(errorsList) != 0 {
		t.Fatalf("StartAll() errors = %v", errorsList)
	}
	if err := manager.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if errorsList := manager.StartAll(t.Context()); len(errorsList) != 0 {
		t.Fatalf("second StartAll() errors = %v", errorsList)
	}
	if responderCalls != 2 {
		t.Fatalf("responder calls = %d, want one per side-effect class", responderCalls)
	}
	local, remote := requests[0], requests[1]
	if !local.SideEffects.Mutating || !local.SideEffects.External || local.SideEffects.Network || local.Targets[0] != "local-server --safe" {
		t.Fatalf("local approval = %#v", local)
	}
	if remote.SideEffects.Mutating || !remote.SideEffects.External || !remote.SideEffects.Network || remote.Targets[0] != servers[1].URL {
		t.Fatalf("remote approval = %#v", remote)
	}
}

func TestMCPManagerRefreshRebuildsCompleteIndex(t *testing.T) {
	first := &fakeManagedMCPClient{
		serverName: "first", tools: []map[string]any{{"name": "old_first"}},
		refreshedTools: []map[string]any{{"name": "new_first"}}, refreshChanged: true,
	}
	second := &fakeManagedMCPClient{
		serverName: "second", tools: []map[string]any{{"name": "old_second"}},
		refreshedTools: []map[string]any{{"name": "new_second"}}, refreshChanged: true,
	}
	manager := NewMCPManager(nil, nil, nil)
	manager.clients = map[string]managedMCPClient{"first": first, "second": second}
	manager.clientOrder = []string{"first", "second"}
	manager.toolIndex = map[string]managedMCPClient{
		"mcp__first__old_first": first, "mcp__second__old_second": second,
	}
	if err := manager.refreshTools(t.Context()); err != nil {
		t.Fatal(err)
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if len(manager.toolIndex) != 2 || manager.toolIndex["mcp__first__new_first"] != first || manager.toolIndex["mcp__second__new_second"] != second {
		t.Fatalf("tool index = %#v", manager.toolIndex)
	}
}

func TestMCPManagerDoesNotRebuildStableIndex(t *testing.T) {
	client := &fakeManagedMCPClient{serverName: "stable", tools: []map[string]any{{"name": "tool"}}}
	manager := NewMCPManager(nil, nil, nil)
	manager.clients["stable"] = client
	manager.clientOrder = []string{"stable"}
	original := map[string]managedMCPClient{"mcp__stable__tool": client}
	manager.toolIndex = original
	if err := manager.refreshTools(t.Context()); err != nil {
		t.Fatal(err)
	}
	if manager.toolIndex["mcp__stable__tool"] != client || len(manager.toolIndex) != 1 {
		t.Fatalf("tool index = %#v", manager.toolIndex)
	}
	if client.refreshCalls != 1 {
		t.Fatalf("refresh calls = %d", client.refreshCalls)
	}
}

func TestMCPManagerRejectsNameCollisions(t *testing.T) {
	t.Run("duplicate server names", func(t *testing.T) {
		manager := NewMCPManager([]NormalizedMCPServer{{Name: "same"}, {Name: "same"}}, nil, nil)
		manager.newClient = func(server NormalizedMCPServer, _ *SandboxPolicy) managedMCPClient {
			return &fakeManagedMCPClient{serverName: server.Name}
		}
		errorsList := manager.StartAll(t.Context())
		if len(errorsList) != 1 {
			t.Fatalf("StartAll() errors = %v", errorsList)
		}
		if !stringsContains(errorsList[0], "name collision") {
			t.Fatalf("collision error = %q", errorsList[0])
		}
	})

	t.Run("duplicate qualified tools", func(t *testing.T) {
		client := &fakeManagedMCPClient{
			serverName: "demo", tools: []map[string]any{{"name": "same"}, {"name": "same"}},
		}
		manager := NewMCPManager([]NormalizedMCPServer{{Name: "demo", Command: "server"}}, nil, nil)
		manager.newClient = func(NormalizedMCPServer, *SandboxPolicy) managedMCPClient { return client }
		errorsList := manager.StartAll(t.Context())
		if len(errorsList) != 1 || !stringsContains(errorsList[0], "tool name collision") {
			t.Fatalf("StartAll() errors = %v", errorsList)
		}
		if client.shutdownCalls != 1 || len(manager.ServerNames()) != 0 {
			t.Fatalf("shutdown=%d servers=%v", client.shutdownCalls, manager.ServerNames())
		}
	})

	t.Run("collision after refresh clears stale index", func(t *testing.T) {
		client := &fakeManagedMCPClient{
			serverName: "demo", tools: []map[string]any{{"name": "old"}},
			refreshedTools: []map[string]any{{"name": "same"}, {"name": "same"}}, refreshChanged: true,
		}
		manager := NewMCPManager(nil, nil, nil)
		manager.clients["demo"] = client
		manager.clientOrder = []string{"demo"}
		manager.toolIndex["mcp__demo__old"] = client
		err := manager.refreshTools(t.Context())
		if err == nil || !stringsContains(err.Error(), "tool name collision") {
			t.Fatalf("refreshTools() error = %v", err)
		}
		if len(manager.toolIndex) != 0 {
			t.Fatalf("stale index = %#v", manager.toolIndex)
		}
		client.mu.Lock()
		client.refreshChanged = false
		client.mu.Unlock()
		err = manager.refreshTools(t.Context())
		if err == nil || !stringsContains(err.Error(), "tool name collision") {
			t.Fatalf("persistent refreshTools() error = %v", err)
		}
		client.mu.Lock()
		client.refreshedTools = []map[string]any{{"name": "fixed"}}
		client.refreshChanged = true
		client.mu.Unlock()
		if err := manager.refreshTools(t.Context()); err != nil {
			t.Fatalf("refreshTools() after repair = %v", err)
		}
		if manager.toolIndex["mcp__demo__fixed"] != client {
			t.Fatalf("repaired index = %#v", manager.toolIndex)
		}
	})
}

func TestMCPManagerSchemasAndCalls(t *testing.T) {
	client := &fakeManagedMCPClient{
		serverName: "demo",
		tools: []map[string]any{{
			"name": "lookup", "description": "Look up", "inputSchema": map[string]any{
				"type": "object", "required": []any{"id"},
			},
		}},
		callResult: SuccessResult("ok", nil, nil),
	}
	manager := NewMCPManager(nil, nil, nil)
	manager.clients["demo"] = client
	manager.clientOrder = []string{"demo"}
	manager.toolIndex["mcp__demo__lookup"] = client
	schemas, err := manager.ToolSchemas(t.Context())
	if err != nil || len(schemas) != 1 || schemas[0]["name"] != "mcp__demo__lookup" {
		t.Fatalf("ToolSchemas() = %#v, %v", schemas, err)
	}
	text, err := manager.Call(t.Context(), "mcp__demo__lookup", map[string]any{"id": "1"})
	if err != nil || text != "ok" {
		t.Fatalf("Call() = %q, %v", text, err)
	}
	_, err = manager.CallResult(t.Context(), "mcp__demo__missing", nil)
	var fatal *FatalError
	if !errors.As(err, &fatal) || fatal.Cause.Type != "tool_not_found" {
		t.Fatalf("missing tool error = %#v", err)
	}
}

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "network timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return true }

var _ net.Error = timeoutNetError{}

func TestMCPManagerClassifiesTransportErrors(t *testing.T) {
	client := &fakeManagedMCPClient{
		serverName: "demo", tools: []map[string]any{{"name": "lookup"}}, callErr: timeoutNetError{},
	}
	manager := NewMCPManager(nil, nil, nil)
	manager.clients["demo"] = client
	manager.clientOrder = []string{"demo"}
	manager.toolIndex["mcp__demo__lookup"] = client
	_, err := manager.CallResult(t.Context(), "mcp__demo__lookup", nil)
	var retryable *RetryableError
	if !errors.As(err, &retryable) {
		t.Fatalf("CallResult() error = %#v", err)
	}

	client.callErr = errors.New("bad protocol")
	_, err = manager.CallResult(t.Context(), "mcp__demo__lookup", nil)
	var fatal *FatalError
	if !errors.As(err, &fatal) || fatal.Cause.Type != "mcp_error" {
		t.Fatalf("CallResult() fatal = %#v", err)
	}
}

func TestMCPManagerSandboxDeniesRemoteBeforeConnection(t *testing.T) {
	policy, err := NewSandboxPolicy(SandboxPolicyConfig{
		Mode: SandboxModeStrict, WorkspaceRoot: t.TempDir(), NetworkMode: NetworkDeny, OSIsolation: "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	manager := NewMCPManager([]NormalizedMCPServer{{Name: "remote", URL: "https://example.test/mcp", Timeout: time.Second}}, &policy, nil)
	errorsList := manager.StartAll(t.Context())
	if len(errorsList) != 1 || !stringsContains(errorsList[0], "sandbox denied network endpoint") {
		t.Fatalf("StartAll() errors = %v", errorsList)
	}
}

func stringsContains(text, substring string) bool {
	return len(substring) == 0 || len(text) >= len(substring) && containsBytes(text, substring)
}

func containsBytes(text, substring string) bool {
	for index := 0; index+len(substring) <= len(text); index++ {
		if text[index:index+len(substring)] == substring {
			return true
		}
	}
	return false
}
