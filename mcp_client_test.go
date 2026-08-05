package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
		if mode == "call-timeout" && method == "tools/call" {
			scanner.Scan()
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
		if mode == "oneshot" && method == "tools/list" {
			return
		}
	}
	os.Exit(0)
}

func helperStdioClient(t *testing.T, mode string, timeout time.Duration) *MCPClient {
	t.Helper()
	return NewMCPClient(NormalizedMCPServer{
		Name: "stdio", Command: os.Args[0], Args: []string{"-test.run=TestMCPHelperProcess"},
		Env: map[string]string{"NANOCODE_MCP_HELPER": mode}, Timeout: timeout,
	}, nil)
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
	client := NewMCPClient(NormalizedMCPServer{
		Name: "limited", Command: os.Args[0], Args: []string{"-test.run=TestMCPHelperProcess"},
		Env: map[string]string{"NANOCODE_MCP_HELPER": "file-limit", "NANOCODE_MCP_LIMIT_PATH": path}, Timeout: time.Second,
	}, &policy)
	if err := client.Start(t.Context()); err == nil {
		t.Fatal("Start() unexpectedly survived file-size limit")
	}
	_ = client.Shutdown(t.Context())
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
		client := helperStdioClient(t, "timeout", 20*time.Millisecond)
		err := client.Start(t.Context())
		if err == nil || (!errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "deadline exceeded")) {
			t.Fatalf("Start() error = %v", err)
		}
		if err := client.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown() error = %v", err)
		}
	})

	t.Run("disconnect includes stderr", func(t *testing.T) {
		client := helperStdioClient(t, "disconnect", time.Second)
		err := client.Start(t.Context())
		if err == nil {
			t.Fatal("Start() error = nil")
		}
		if !strings.Contains(err.Error(), "fixture stdio disconnected") {
			t.Fatalf("disconnect diagnostics = %q", err)
		}
		if err := client.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown() error = %v", err)
		}
	})
}

func TestMCPClientCancellationAndOneShotResponse(t *testing.T) {
	t.Run("response is drained before process exit", func(t *testing.T) {
		client := helperStdioClient(t, "oneshot", time.Second)
		if err := client.Start(t.Context()); err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		if tools := client.Tools(); len(tools) != 1 || tools[0]["name"] != "echo" {
			t.Fatalf("Tools() = %#v", tools)
		}
		if err := client.Shutdown(t.Context()); err != nil && !strings.Contains(err.Error(), "already finished") {
			t.Fatalf("Shutdown() error = %v", err)
		}
	})

	t.Run("blocked call honors context cancellation", func(t *testing.T) {
		client := helperStdioClient(t, "call-timeout", time.Second)
		if err := client.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := client.CallToolResult(ctx, "mcp__stdio__echo", nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CallToolResult() error = %v, want context canceled", err)
		}
		_ = client.Shutdown(t.Context())
	})
}

func TestStdioTransportStderrHasTotalMemoryBound(t *testing.T) {
	stderr := &boundedMCPStderr{}
	input := strings.Repeat(strings.Repeat("x", 1024)+"\n", 300)
	if _, err := stderr.Write([]byte(input)); err != nil {
		t.Fatal(err)
	}
	if got := len(stderr.String()); got > maxMCPStderrBytes {
		t.Fatalf("stderr bytes = %d, want <= %d", got, maxMCPStderrBytes)
	}
}

type mcpTrackingReadCloser struct {
	io.Reader
	closed bool
}

func (r *mcpTrackingReadCloser) Close() error {
	r.closed = true
	return nil
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestMCPTransportBoundsMessagesAndClosesDeleteBody(t *testing.T) {
	line := &mcpLineLimitReadCloser{ReadCloser: io.NopCloser(strings.NewReader("12345\n")), limit: 4}
	if _, err := io.ReadAll(line); err == nil || !strings.Contains(err.Error(), "exceeds 4 bytes") {
		t.Fatalf("line limit error = %v", err)
	}
	total := &mcpTotalLimitReadCloser{ReadCloser: io.NopCloser(strings.NewReader("12345")), remaining: 4}
	if _, err := io.ReadAll(total); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("total limit error = %v", err)
	}
	body := &mcpTrackingReadCloser{Reader: strings.NewReader("unused")}
	transport := &mcpHeaderTransport{base: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: body}, nil
	})}
	request, err := http.NewRequest(http.MethodDelete, "http://mcp.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	if !body.closed || response.Body != http.NoBody {
		t.Fatalf("DELETE body closed=%t response body=%T", body.closed, response.Body)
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
			params, _ := rpc["params"].(map[string]any)
			if params["protocolVersion"] != defaultMCPProtocolVersion {
				t.Errorf("initialize protocolVersion = %#v", params["protocolVersion"])
			}
			capabilities, _ := params["capabilities"].(map[string]any)
			if len(capabilities) != 0 {
				t.Errorf("initialize capabilities = %#v, want empty", capabilities)
			}
			result = map[string]any{
				"protocolVersion": defaultMCPProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{"listChanged": true}},
				"serverInfo":      map[string]any{"name": "fixture", "version": "1"},
			}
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
				map[string]any{"type": "image", "data": "YWJj", "mimeType": "image/png"},
			}}
			writer.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(writer, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\",\"params\":{}}\n\n")
			response := map[string]any{"jsonrpc": "2.0", "id": rpc["id"], "result": result}
			encoded, _ := json.Marshal(response)
			fmt.Fprintf(writer, "data: %s\n\n", encoded)
			return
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
	changed, err := client.RefreshTools(t.Context())
	if err != nil || !changed {
		t.Fatalf("RefreshTools() after SSE notification = %t, %v", changed, err)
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

func TestMCPClientHTTPAcceptsNilContextAndDeletesSession(t *testing.T) {
	deleted := false
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodDelete {
			deleted = true
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("Mcp-Session-Id", "nil-context-session")
		var rpc map[string]any
		if err := json.NewDecoder(request.Body).Decode(&rpc); err != nil {
			t.Error(err)
		}
		var result any
		switch rpc["method"] {
		case "initialize":
			result = map[string]any{
				"protocolVersion": defaultMCPProtocolVersion, "capabilities": map[string]any{},
				"serverInfo": map[string]any{"name": "nil-context", "version": "1"},
			}
		case "tools/list":
			result = map[string]any{"tools": []any{}}
		default:
			writer.WriteHeader(http.StatusAccepted)
			return
		}
		json.NewEncoder(writer).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc["id"], "result": result})
	}))
	defer server.Close()
	client := NewMCPClient(NormalizedMCPServer{Name: "nil", URL: server.URL, Timeout: time.Second}, nil)
	if err := client.Start(nil); err != nil {
		t.Fatalf("Start(nil) error = %v", err)
	}
	if err := client.Shutdown(nil); err != nil {
		t.Fatalf("Shutdown(nil) error = %v", err)
	}
	if !deleted {
		t.Fatal("DeleteSession(nil) did not issue DELETE")
	}
}

type fakeMCPSession struct {
	mu    sync.Mutex
	lists []any
	calls []any
}

func (s *fakeMCPSession) ListTools(context.Context) ([]map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	response := s.lists[0]
	s.lists = s.lists[1:]
	if err, ok := response.(error); ok {
		return nil, err
	}
	return response.([]map[string]any), nil
}

func (s *fakeMCPSession) CallTool(context.Context, string, map[string]any) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	response := s.calls[0]
	s.calls = s.calls[1:]
	if err, ok := response.(error); ok {
		return nil, err
	}
	return response, nil
}

func (*fakeMCPSession) Close() error { return nil }

func TestMCPClientRefreshAndMalformedResults(t *testing.T) {
	refreshError := errors.New("refresh failed")
	session := &fakeMCPSession{
		lists: []any{refreshError, refreshError, []map[string]any{{"name": "new"}}},
		calls: []any{map[string]any{"content": "not a list"}},
	}
	client := NewMCPClient(NormalizedMCPServer{Name: "demo"}, nil)
	client.session = session
	client.tools = []map[string]any{{"name": "old"}}
	client.markToolsDirty()
	for range 2 {
		changed, err := client.RefreshTools(t.Context())
		if changed || !errors.Is(err, refreshError) || client.Tools()[0]["name"] != "old" {
			t.Fatalf("failed RefreshTools() = %t, %v, tools=%#v", changed, err, client.Tools())
		}
	}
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

type blockingMCPSession struct{}

func (*blockingMCPSession) ListTools(context.Context) ([]map[string]any, error) { return nil, nil }
func (*blockingMCPSession) Close() error                                        { return nil }
func (*blockingMCPSession) CallTool(ctx context.Context, _ string, _ map[string]any) (any, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

type generationMCPSession struct {
	entered chan struct{}
	result  string
}

func (*generationMCPSession) ListTools(context.Context) ([]map[string]any, error) { return nil, nil }
func (*generationMCPSession) Close() error                                        { return nil }
func (s *generationMCPSession) CallTool(ctx context.Context, _ string, _ map[string]any) (any, error) {
	if s.entered != nil {
		close(s.entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": s.result}}}, nil
}

func TestMCPClientOldCallCannotEnterReplacementSession(t *testing.T) {
	oldSession := &generationMCPSession{entered: make(chan struct{})}
	client := NewMCPClient(NormalizedMCPServer{Name: "generation", Timeout: time.Second}, nil)
	client.session = oldSession
	ctx, cancel := context.WithCancel(t.Context())
	oldDone := make(chan error, 1)
	go func() {
		_, err := client.CallToolResult(ctx, "mcp__generation__probe", nil)
		oldDone <- err
	}()
	<-oldSession.entered

	client.mu.Lock()
	client.session = &generationMCPSession{result: "new"}
	client.mu.Unlock()
	cancel()
	if err := <-oldDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("old call error = %v, want context canceled", err)
	}
	result, err := client.CallToolResult(t.Context(), "mcp__generation__probe", nil)
	if err != nil || result.Content != "new" {
		t.Fatalf("replacement call = %#v, %v", result, err)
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
	client := NewMCPClient(NormalizedMCPServer{Name: "blocked", Timeout: time.Second}, nil)
	client.session = &blockingMCPSession{}
	_, err := client.CallToolResult(ctx, "mcp__blocked__probe", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CallToolResult() error = %v, want context canceled", err)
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
