package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMCPHelperProcess(t *testing.T) {
	if os.Getenv("NANOCODE_MCP_HELPER") == "" {
		return
	}
	mode := os.Getenv("NANOCODE_MCP_HELPER")
	if mode == "file-limit" {
		err := os.WriteFile(os.Getenv("NANOCODE_MCP_LIMIT_PATH"), []byte("123456789"), 0o600)
		if err != nil {
			os.Exit(9)
		}
		os.Exit(0)
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var request map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
			os.Exit(2)
		}
		method, _ := request["method"].(string)
		if strings.HasPrefix(method, "notifications/") {
			continue
		}
		if mode == "timeout" {
			// 等待下一行，让父进程的请求超时；shutdown 会关闭管道并终止进程。
			scanner.Scan()
			return
		}
		if mode == "disconnect" {
			fmt.Fprintln(os.Stderr, "fixture stdio disconnected")
			return
		}
		var result any
		switch method {
		case "initialize":
			result = map[string]any{"protocolVersion": defaultMCPProtocolVersion}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{
				"name": "echo", "description": "Echo", "inputSchema": map[string]any{"type": "object"},
			}}}
		case "tools/call":
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "stdio"}}}
		default:
			result = map[string]any{}
		}
		response := map[string]any{"jsonrpc": "2.0", "id": request["id"], "result": result}
		if err := json.NewEncoder(os.Stdout).Encode(response); err != nil {
			os.Exit(3)
		}
		if mode == "oneshot" {
			return
		}
	}
	os.Exit(0)
}

func helperStdioTransport(t *testing.T, mode string, timeout time.Duration) *StdioTransport {
	t.Helper()
	return NewStdioTransport(
		os.Args[0],
		[]string{"-test.run=TestMCPHelperProcess"},
		map[string]string{"NANOCODE_MCP_HELPER": mode},
		nil,
		timeout,
		nil,
	)
}

func TestStdioTransportAndClientLifecycle(t *testing.T) {
	server := NormalizedMCPServer{
		Name: "stdio", Command: os.Args[0], Args: []string{"-test.run=TestMCPHelperProcess"},
		Env: map[string]string{"NANOCODE_MCP_HELPER": "server"}, Timeout: 2 * time.Second,
	}
	client := NewMCPClient(server, nil)
	if err := client.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	result, err := client.CallToolResult(t.Context(), "mcp__stdio__echo", map[string]any{})
	if err != nil {
		t.Fatalf("CallToolResult() error = %v", err)
	}
	if result.Content != "stdio" || result.IsFailure() {
		t.Fatalf("CallToolResult() = %#v", result)
	}
	if tools := client.Tools(); len(tools) != 1 || tools[0]["name"] != "echo" {
		t.Fatalf("Tools() = %#v", tools)
	}
	if err := client.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
}

func TestStdioTransportAppliesFileSizeLimit(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "limited.txt")
	policy, err := NewSandboxPolicy(SandboxPolicyConfig{
		Mode: SandboxModeWorkspace, WorkspaceRoot: root, OSIsolation: "none", MaxFileSizeBytes: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	transport := NewStdioTransport(
		os.Args[0],
		[]string{"-test.run=TestMCPHelperProcess"},
		map[string]string{"NANOCODE_MCP_HELPER": "file-limit", "NANOCODE_MCP_LIMIT_PATH": path},
		&policy,
		time.Second,
		nil,
	)
	if err := transport.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if _, err := transport.Request(t.Context(), "initialize", map[string]any{}); err == nil {
		t.Fatal("Request() unexpectedly survived file-size limit")
	}
	_ = transport.Shutdown(t.Context())
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat limited output: %v", err)
	}
	if info.Size() > 4 {
		t.Fatalf("limited output size = %d, want at most 4", info.Size())
	}
}

func TestStdioTransportTimeoutAndDisconnect(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		transport := helperStdioTransport(t, "timeout", 20*time.Millisecond)
		if err := transport.Start(); err != nil {
			t.Fatal(err)
		}
		_, err := transport.Request(t.Context(), "initialize", map[string]any{})
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("Request() error = %v", err)
		}
		if err := transport.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown() error = %v", err)
		}
	})

	t.Run("disconnect includes stderr", func(t *testing.T) {
		transport := helperStdioTransport(t, "disconnect", time.Second)
		if err := transport.Start(); err != nil {
			t.Fatal(err)
		}
		_, err := transport.Request(t.Context(), "initialize", map[string]any{})
		if err == nil {
			t.Fatal("Request() error = nil")
		}
		if !strings.Contains(err.Error()+transport.Stderr(), "fixture stdio disconnected") {
			t.Fatalf("disconnect diagnostics = %q / %q", err, transport.Stderr())
		}
		if err := transport.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown() error = %v", err)
		}
	})
}

func TestStdioTransportWaiterCancellationAndOneShotResponse(t *testing.T) {
	t.Run("waiting for serialization honors context", func(t *testing.T) {
		transport := &StdioTransport{ioGate: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := transport.Request(ctx, "initialize", map[string]any{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Request() error = %v, want context canceled", err)
		}
	})

	t.Run("response is drained before process exit", func(t *testing.T) {
		transport := helperStdioTransport(t, "oneshot", time.Second)
		if err := transport.Start(); err != nil {
			t.Fatal(err)
		}
		result, err := transport.Request(t.Context(), "initialize", map[string]any{})
		if err != nil {
			t.Fatalf("Request() error = %v", err)
		}
		object, ok := result.(map[string]any)
		if !ok || object["protocolVersion"] != defaultMCPProtocolVersion {
			t.Fatalf("Request() = %#v", result)
		}
		if err := transport.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown() error = %v", err)
		}
	})
}

func TestStdioTransportOldGenerationWaiterCannotEnterRestartedProcess(t *testing.T) {
	oldGate := make(chan struct{}, 1)
	newGate := make(chan struct{}, 1)
	newGate <- struct{}{}
	transport := &StdioTransport{ioGate: newGate, ioGeneration: 2}
	oldGate <- struct{}{}

	_, err := transport.acquireIOGeneration(t.Context(), oldGate, 1)
	if err == nil || !strings.Contains(err.Error(), "process changed") {
		t.Fatalf("stale waiter error = %v", err)
	}
	select {
	case <-newGate:
		// 新代 gate 的唯一令牌仍在，旧 waiter 未进入新进程。
	default:
		t.Fatal("old generation waiter consumed restarted process gate")
	}
}

func TestStdioTransportStderrHasTotalMemoryBound(t *testing.T) {
	transport := &StdioTransport{}
	done := make(chan struct{})
	input := strings.Repeat(strings.Repeat("x", 1024)+"\n", 300)
	go transport.readStderr(strings.NewReader(input), done)
	<-done
	if got := len(transport.Stderr()); got > maxMCPStderrBytes {
		t.Fatalf("stderr bytes = %d, want <= %d", got, maxMCPStderrBytes)
	}
}

func TestHTTPMCPClientSessionPaginationCallAndShutdown(t *testing.T) {
	var mu sync.Mutex
	deleted := false
	requests := make([]map[string]any, 0)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodDelete {
			if request.Header.Get("Mcp-Session-Id") != "fixture-session" {
				t.Errorf("DELETE session = %q", request.Header.Get("Mcp-Session-Id"))
			}
			mu.Lock()
			deleted = true
			mu.Unlock()
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		if request.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("Authorization = %q", request.Header.Get("Authorization"))
		}
		var rpc map[string]any
		if err := json.NewDecoder(request.Body).Decode(&rpc); err != nil {
			t.Errorf("decode request: %v", err)
		}
		mu.Lock()
		requests = append(requests, rpc)
		mu.Unlock()
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("Mcp-Session-Id", "fixture-session")
		method, _ := rpc["method"].(string)
		var result any
		switch method {
		case "initialize":
			result = map[string]any{"protocolVersion": "fixture-version"}
		case "tools/list":
			params, _ := rpc["params"].(map[string]any)
			if params["cursor"] == "next" {
				result = map[string]any{"tools": []any{map[string]any{"name": "second"}}}
			} else {
				result = map[string]any{
					"tools":      []any{map[string]any{"name": "first", "inputSchema": map[string]any{"type": "object"}}},
					"nextCursor": "next",
				}
			}
		case "tools/call":
			result = map[string]any{"content": []any{
				map[string]any{"type": "text", "text": "fixture"},
				map[string]any{"type": "image", "data": "abc", "mimeType": "image/png"},
			}}
		default:
			writer.WriteHeader(http.StatusAccepted)
			return
		}
		json.NewEncoder(writer).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc["id"], "result": result})
	}))
	defer server.Close()

	client := NewMCPClient(NormalizedMCPServer{
		Name: "fixture", URL: server.URL, Headers: map[string]string{"Authorization": "Bearer secret"}, Timeout: time.Second,
	}, nil)
	if err := client.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	tools := client.Tools()
	if len(tools) != 2 || tools[0]["name"] != "first" || tools[1]["name"] != "second" {
		t.Fatalf("Tools() = %#v", tools)
	}
	result, err := client.CallToolResult(t.Context(), "mcp__fixture__first", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Content != "fixture" || len(result.ContentBlocks) != 2 {
		t.Fatalf("result = %#v", result)
	}
	if result.ContentBlocks[1]["type"] != "image" {
		t.Fatalf("image block = %#v", result.ContentBlocks[1])
	}
	if err := client.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !deleted {
		t.Fatal("HTTP session was not deleted")
	}
	if len(requests) < 5 {
		t.Fatalf("requests = %d, want initialize, notification, pages, call", len(requests))
	}
}

func TestHTTPTransportSSEAndEarlyDisconnect(t *testing.T) {
	t.Run("notification then matching response", func(t *testing.T) {
		var notification string
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			var rpc map[string]any
			json.NewDecoder(request.Body).Decode(&rpc)
			writer.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(writer, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\",\"params\":{}}\n\n")
			fmt.Fprintf(writer, "data: {\"jsonrpc\":\"2.0\",\"id\":%.0f,\"result\":{\"kind\":\"sse\"}}\n\n", rpc["id"])
		}))
		defer server.Close()
		transport := NewHTTPTransport(server.URL, "", nil, time.Second, func(method string, _ map[string]any) {
			notification = method
		})
		result, err := transport.Request(t.Context(), "probe", map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		object := result.(map[string]any)
		if object["kind"] != "sse" || notification != "notifications/tools/list_changed" {
			t.Fatalf("result=%#v notification=%q", result, notification)
		}
	})

	t.Run("stream ends before target", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(writer, "data: {\"jsonrpc\":\"2.0\",\"id\":999,\"result\":{}}\n\n")
		}))
		defer server.Close()
		transport := NewHTTPTransport(server.URL, "", nil, time.Second, nil)
		_, err := transport.Request(t.Context(), "probe", map[string]any{})
		if err == nil || !strings.Contains(err.Error(), "stream ended before response") {
			t.Fatalf("Request() error = %v", err)
		}
	})
}

func TestHTTPTransportAcceptsNilContextForRequestAndDelete(t *testing.T) {
	deleted := false
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodDelete {
			deleted = true
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("Mcp-Session-Id", "nil-context-session")
		fmt.Fprint(writer, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	}))
	defer server.Close()
	transport := NewHTTPTransport(server.URL, "", nil, time.Second, nil)
	if _, err := transport.Request(nil, "initialize", nil); err != nil {
		t.Fatalf("Request(nil) error = %v", err)
	}
	if err := transport.DeleteSession(nil); err != nil {
		t.Fatalf("DeleteSession(nil) error = %v", err)
	}
	if !deleted {
		t.Fatal("DeleteSession(nil) did not issue DELETE")
	}
}

type fakeMCPTransport struct {
	mu        sync.Mutex
	responses []any
	requests  []string
}

func (t *fakeMCPTransport) Request(_ context.Context, method string, _ map[string]any) (any, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.requests = append(t.requests, method)
	response := t.responses[0]
	t.responses = t.responses[1:]
	if err, ok := response.(error); ok {
		return nil, err
	}
	return response, nil
}

func (*fakeMCPTransport) Notify(context.Context, string, map[string]any) error { return nil }
func (*fakeMCPTransport) Shutdown(context.Context) error                       { return nil }

func TestMCPClientRefreshAndMalformedResults(t *testing.T) {
	transport := &fakeMCPTransport{responses: []any{
		map[string]any{"tools": []any{map[string]any{"name": "new"}}},
		map[string]any{"content": "not a list"},
	}}
	client := NewMCPClient(NormalizedMCPServer{Name: "demo"}, nil)
	client.transport = transport
	client.tools = []map[string]any{{"name": "old"}}
	client.handleNotification("notifications/tools/list_changed", nil)
	changed, err := client.RefreshTools(t.Context())
	if err != nil || !changed || client.Tools()[0]["name"] != "new" {
		t.Fatalf("RefreshTools() = %t, %v, tools=%#v", changed, err, client.Tools())
	}
	result, err := client.CallToolResult(t.Context(), "mcp__demo__new", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsFailure() || result.ErrorType != "mcp_protocol_error" {
		t.Fatalf("malformed result = %#v", result)
	}
}

func TestMCPContentIsBoundedAndRichBlocksArePreserved(t *testing.T) {
	result := normalizeMCPToolResult(map[string]any{"content": []any{
		map[string]any{"type": "text", "text": strings.Repeat("界", 10_000)},
		map[string]any{"type": "resource", "resource": map[string]any{
			"uri": "file:///tmp/report.txt", "mimeType": "text/plain", "text": strings.Repeat("r", 10_000),
		}},
		map[string]any{"type": "image", "data": strings.Repeat("x", 10_000), "mimeType": "image/tiff"},
		map[string]any{"type": "future", "payload": strings.Repeat("y", 10_000)},
	}})
	if result.IsFailure() || len([]rune(result.Content)) > mcpTextMaxChars {
		t.Fatalf("result = %#v", result)
	}
	for _, block := range result.ContentBlocks {
		if block["type"] != "text" {
			t.Fatalf("unexpected block = %#v", block)
		}
		if text := block["text"].(string); len([]rune(text)) > mcpFallbackJSONMaxChars {
			t.Fatalf("block text length = %d", len([]rune(text)))
		}
	}
	if !strings.Contains(result.Content, "truncated") {
		t.Fatalf("content = %q", result.Content)
	}
}

func TestMCPToolErrorAndContextCancellation(t *testing.T) {
	result := normalizeMCPToolResult(map[string]any{
		"isError": true, "content": []any{map[string]any{"type": "text", "text": "remote failure"}},
	})
	if !result.IsFailure() || result.ErrorType != "mcp_tool_error" {
		t.Fatalf("result = %#v", result)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	transport := NewHTTPTransport("http://127.0.0.1:1", "", nil, time.Second, nil)
	_, err := transport.Request(ctx, "probe", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Request() error = %v, want context canceled", err)
	}
}

func TestMCPIsErrorUsesSourceJSONTruthiness(t *testing.T) {
	tests := []struct {
		name      string
		isError   any
		wantError bool
	}{
		{name: "boolean true", isError: true, wantError: true},
		{name: "nonempty string", isError: "false", wantError: true},
		{name: "nonempty object", isError: map[string]any{"value": false}, wantError: true},
		{name: "boolean false", isError: false},
		{name: "empty string", isError: ""},
		{name: "zero", isError: float64(0)},
		{name: "empty list", isError: []any{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := normalizeMCPToolResult(map[string]any{
				"isError": test.isError,
				"content": []any{map[string]any{"type": "text", "text": "result"}},
			})
			if result.IsFailure() != test.wantError {
				t.Fatalf("IsFailure() = %t, want %t: %#v", result.IsFailure(), test.wantError, result)
			}
			if test.wantError && result.ErrorType != "mcp_tool_error" {
				t.Fatalf("ErrorType = %q, want mcp_tool_error", result.ErrorType)
			}
		})
	}
}
