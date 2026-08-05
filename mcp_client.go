package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultMCPProtocolVersion = "2025-06-18"
	defaultMCPTimeout         = 30 * time.Second
	mcpFallbackJSONMaxChars   = 4096
	mcpTextMaxChars           = 4096
	maxMCPMessageBytes        = 16 << 20
	maxMCPStderrLines         = 200
	maxMCPStderrBytes         = 64 << 10
)

var anthropicImageMIMETypes = map[string]struct{}{
	"image/jpeg": {},
	"image/png":  {},
	"image/gif":  {},
	"image/webp": {},
}

// MCPNotificationHandler 消费服务端通知。
type MCPNotificationHandler func(string, map[string]any)

// MCPTransport 统一 stdio 与 streamable HTTP 传输。
type MCPTransport interface {
	Request(context.Context, string, map[string]any) (any, error)
	Notify(context.Context, string, map[string]any) error
	Shutdown(context.Context) error
}

func mcpProtocolVersion() string {
	if version := os.Getenv("MCP_PROTOCOL_VERSION"); version != "" {
		return version
	}
	return defaultMCPProtocolVersion
}

func mcpInitializeParams() map[string]any {
	return map[string]any{
		"protocolVersion": mcpProtocolVersion(),
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "nanocode",
			"version": Version,
		},
	}
}

// StdioTransport 通过子进程 stdin/stdout 传输换行分隔的 JSON-RPC。
type StdioTransport struct {
	Command             string
	Args                []string
	Env                 map[string]string
	Sandbox             *SandboxPolicy
	Timeout             time.Duration
	NotificationHandler MCPNotificationHandler

	mu  sync.Mutex
	cmd *exec.Cmd
	in  io.WriteCloser
	out io.ReadCloser
	err io.ReadCloser

	nextID       int64
	lines        chan stdioLine
	waitDone     chan error
	readerDone   chan struct{}
	stderrDone   chan struct{}
	stop         chan struct{}
	stopOnce     sync.Once
	ioGate       chan struct{}
	ioGeneration uint64

	stderrMu    sync.Mutex
	stderrLines []string
	stderrBytes int
}

type stdioLine struct {
	text string
	err  error
}

// NewStdioTransport 创建尚未启动的 stdio 传输。
func NewStdioTransport(
	command string,
	args []string,
	env map[string]string,
	sandbox *SandboxPolicy,
	timeout time.Duration,
	handler MCPNotificationHandler,
) *StdioTransport {
	if timeout <= 0 {
		timeout = defaultMCPTimeout
	}
	return &StdioTransport{
		Command: command, Args: append([]string(nil), args...), Env: cloneStringMap(env),
		Sandbox: sandbox, Timeout: timeout, NotificationHandler: handler,
	}
}

// Start 启动 MCP 子进程及有界输出读取循环。
func (t *StdioTransport) Start() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cmd != nil {
		return errors.New("MCP process already running")
	}
	if t.Command == "" {
		return errors.New("MCP command must not be empty")
	}

	argv := append([]string{t.Command}, t.Args...)
	environment := mergeProcessEnvironment(os.Environ(), t.Env)
	cwd := ""
	var childConfig ChildProcessConfig
	if t.Sandbox != nil {
		if err := t.Sandbox.CheckCommand(strings.Join(argv, " ")); err != nil {
			return err
		}
		if t.Sandbox.Enabled() {
			keys := make([]string, 0, len(t.Env))
			for key := range t.Env {
				keys = append(keys, key)
			}
			slices.Sort(keys)
			config, err := t.Sandbox.ChildProcessConfig("", environment, keys, true)
			if err != nil {
				return err
			}
			cwd = config.CWD
			environment = config.Env
			childConfig = config
			if strings.ToLower(strings.TrimSpace(t.Sandbox.OSIsolation)) != "none" {
				wrapped, active, err := t.Sandbox.WrapOSCommand(argv, cwd, environment)
				if err != nil {
					return err
				}
				if active {
					argv = wrapped
				}
			}
		}
	}
	var err error
	argv, err = childConfig.WrapCommand(argv)
	if err != nil {
		return err
	}

	command := exec.Command(argv[0], argv[1:]...)
	command.Env = environment
	command.Dir = cwd
	configureProcessGroup(command)
	stdin, err := command.StdinPipe()
	if err != nil {
		return fmt.Errorf("creating MCP stdin: %w", err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		stdin.Close()
		return fmt.Errorf("creating MCP stdout: %w", err)
	}
	stderr, err := command.StderrPipe()
	if err != nil {
		stdin.Close()
		stdout.Close()
		return fmt.Errorf("creating MCP stderr: %w", err)
	}
	if err := command.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		stderr.Close()
		return fmt.Errorf("starting MCP process: %w", err)
	}

	t.cmd = command
	t.in = stdin
	t.out = stdout
	t.err = stderr
	t.lines = make(chan stdioLine, 16)
	t.waitDone = make(chan error, 1)
	t.readerDone = make(chan struct{})
	t.stderrDone = make(chan struct{})
	t.stop = make(chan struct{})
	t.stopOnce = sync.Once{}
	t.ioGate = make(chan struct{}, 1)
	t.ioGate <- struct{}{}
	t.ioGeneration++
	t.stderrMu.Lock()
	t.stderrLines = nil
	t.stderrBytes = 0
	t.stderrMu.Unlock()
	go t.readStdout(stdout, t.lines, t.readerDone, t.stop)
	go t.readStderr(stderr, t.stderrDone)
	go func() {
		t.waitDone <- command.Wait()
		close(t.waitDone)
	}()
	return nil
}

// Request 发送请求并等待匹配 id 的响应。
func (t *StdioTransport) Request(ctx context.Context, method string, params map[string]any) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	gate, err := t.acquireIO(ctx)
	if err != nil {
		return nil, err
	}
	defer t.releaseIO(gate)

	t.mu.Lock()
	stdin, lines := t.in, t.lines
	if t.cmd == nil || stdin == nil || lines == nil {
		t.mu.Unlock()
		return nil, errors.New("MCP process not running")
	}
	t.nextID++
	requestID := t.nextID
	t.mu.Unlock()

	message := map[string]any{
		"jsonrpc": "2.0", "id": requestID, "method": method, "params": params,
	}
	encoded, err := json.Marshal(message)
	if err != nil {
		return nil, fmt.Errorf("encoding MCP request: %w", err)
	}
	if _, err := stdin.Write(append(encoded, '\n')); err != nil {
		return nil, fmt.Errorf("writing MCP request: %w", err)
	}

	timeout := t.Timeout
	if timeout <= 0 {
		timeout = defaultMCPTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, fmt.Errorf("MCP request timed out after %s: %w", timeout, context.DeadlineExceeded)
		case line, ok := <-lines:
			if !ok {
				return nil, errors.New(t.stderrMessage("MCP server closed stdout"))
			}
			if line.err != nil {
				return nil, fmt.Errorf("reading MCP stdout: %w", line.err)
			}
			var payload map[string]any
			if err := json.Unmarshal([]byte(line.text), &payload); err != nil {
				return nil, fmt.Errorf("MCP returned invalid JSON: %s", truncateRunes(line.text, 200))
			}
			if jsonRPCIDMatches(payload["id"], requestID) {
				if rpcError, exists := payload["error"]; exists {
					return nil, mcpRPCError(rpcError)
				}
				if result, exists := payload["result"]; exists {
					return result, nil
				}
				return map[string]any{}, nil
			}
			t.handleNotification(payload)
		}
	}
}

// Notify 发送无需响应的 JSON-RPC 通知。
func (t *StdioTransport) Notify(ctx context.Context, method string, params map[string]any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	gate, err := t.acquireIO(ctx)
	if err != nil {
		return err
	}
	defer t.releaseIO(gate)
	t.mu.Lock()
	stdin := t.in
	running := t.cmd != nil
	t.mu.Unlock()
	if !running || stdin == nil {
		return nil
	}
	message := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	encoded, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("encoding MCP notification: %w", err)
	}
	if _, err := stdin.Write(append(encoded, '\n')); err != nil {
		return fmt.Errorf("writing MCP notification: %w", err)
	}
	return nil
}

func (t *StdioTransport) acquireIO(ctx context.Context) (chan struct{}, error) {
	t.mu.Lock()
	gate := t.ioGate
	generation := t.ioGeneration
	t.mu.Unlock()
	return t.acquireIOGeneration(ctx, gate, generation)
}

func (t *StdioTransport) acquireIOGeneration(ctx context.Context, gate chan struct{}, generation uint64) (chan struct{}, error) {
	if gate == nil {
		return nil, errors.New("MCP process not running")
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-gate:
		t.mu.Lock()
		current := t.ioGate == gate && t.ioGeneration == generation
		t.mu.Unlock()
		if !current {
			gate <- struct{}{}
			return nil, errors.New("MCP process changed while waiting for request serialization")
		}
		return gate, nil
	}
}

func (t *StdioTransport) releaseIO(gate chan struct{}) {
	gate <- struct{}{}
}

// Shutdown 终止子进程树并关闭所有管道。
func (t *StdioTransport) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	t.mu.Lock()
	command := t.cmd
	stdin, stdout, stderr := t.in, t.out, t.err
	waitDone := t.waitDone
	if command == nil {
		t.mu.Unlock()
		return nil
	}
	t.stopOnce.Do(func() { close(t.stop) })
	t.ioGeneration++
	t.ioGate = nil
	t.mu.Unlock()

	if stdin != nil {
		_ = stdin.Close()
	}
	_ = terminateProcessGroup(command.Process)
	var waitErr error
	if waitDone != nil {
		select {
		case waitErr = <-waitDone:
		case <-ctx.Done():
			waitErr = ctx.Err()
		}
	}
	for _, stream := range []io.Closer{stdin, stdout, stderr} {
		if stream != nil {
			_ = stream.Close()
		}
	}

	t.mu.Lock()
	t.cmd, t.in, t.out, t.err = nil, nil, nil, nil
	t.mu.Unlock()
	if waitErr != nil && !errors.Is(waitErr, os.ErrProcessDone) && !strings.Contains(waitErr.Error(), "signal: killed") {
		return waitErr
	}
	return nil
}

// Stderr 返回有界的服务端诊断输出。
func (t *StdioTransport) Stderr() string {
	t.stderrMu.Lock()
	defer t.stderrMu.Unlock()
	return strings.Join(t.stderrLines, "")
}

func (t *StdioTransport) readStdout(reader io.Reader, lines chan<- stdioLine, done chan<- struct{}, stop <-chan struct{}) {
	defer close(done)
	defer close(lines)
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), maxMCPMessageBytes)
	for scanner.Scan() {
		select {
		case lines <- stdioLine{text: scanner.Text()}:
		case <-stop:
			return
		}
	}
	if err := scanner.Err(); err != nil {
		select {
		case lines <- stdioLine{err: err}:
		case <-stop:
		}
	}
}

func (t *StdioTransport) readStderr(reader io.Reader, done chan<- struct{}) {
	defer close(done)
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), maxMCPMessageBytes)
	for scanner.Scan() {
		t.stderrMu.Lock()
		if len(t.stderrLines) < maxMCPStderrLines && t.stderrBytes < maxMCPStderrBytes {
			remaining := maxMCPStderrBytes - t.stderrBytes
			entry := scanner.Text()
			if len(entry) >= remaining {
				entry = entry[:remaining]
			} else {
				entry += "\n"
			}
			t.stderrLines = append(t.stderrLines, entry)
			t.stderrBytes += len(entry)
		}
		t.stderrMu.Unlock()
	}
}

func (t *StdioTransport) handleNotification(payload map[string]any) {
	method, ok := payload["method"].(string)
	if !ok || method == "" || t.NotificationHandler == nil {
		return
	}
	params, _ := payload["params"].(map[string]any)
	if params == nil {
		params = map[string]any{}
	}
	t.NotificationHandler(method, params)
}

func (t *StdioTransport) stderrMessage(fallback string) string {
	details := strings.TrimSpace(t.Stderr())
	if details == "" {
		return fallback
	}
	return fallback + ": " + truncateRunes(details, 500)
}

// HTTPTransport 通过 HTTP POST 和可选 SSE 响应传输 JSON-RPC。
type HTTPTransport struct {
	URL                 string
	ProtocolVersion     string
	Headers             map[string]string
	Timeout             time.Duration
	Client              *http.Client
	NotificationHandler MCPNotificationHandler

	nextID              atomic.Int64
	mu                  sync.Mutex
	sessionID           string
	lastResponseHeaders http.Header
}

// NewHTTPTransport 创建 streamable HTTP 传输。
func NewHTTPTransport(
	url string,
	protocolVersion string,
	headers map[string]string,
	timeout time.Duration,
	handler MCPNotificationHandler,
) *HTTPTransport {
	if protocolVersion == "" {
		protocolVersion = mcpProtocolVersion()
	}
	if timeout <= 0 {
		timeout = defaultMCPTimeout
	}
	return &HTTPTransport{
		URL: url, ProtocolVersion: protocolVersion, Headers: cloneStringMap(headers), Timeout: timeout,
		Client: &http.Client{Timeout: timeout}, NotificationHandler: handler,
	}
}

// Request 发送 HTTP JSON-RPC 请求并读取 JSON 或 SSE 结果。
func (t *HTTPTransport) Request(ctx context.Context, method string, params map[string]any) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	requestID := t.nextID.Add(1)
	body := map[string]any{"jsonrpc": "2.0", "id": requestID, "method": method, "params": params}
	response, err := t.post(ctx, body, true)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if strings.EqualFold(mediaType, "text/event-stream") {
		return t.readSSE(ctx, response.Body, requestID)
	}
	return readMCPJSON(response.Body)
}

// Notify 尽力发送通知；服务端显式拒绝通知不影响已建立会话。
func (t *HTTPTransport) Notify(ctx context.Context, method string, params map[string]any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	body := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	response, err := t.post(ctx, body, true)
	if err != nil {
		var statusError *mcpHTTPStatusError
		if errors.As(err, &statusError) {
			return nil
		}
		return err
	}
	response.Body.Close()
	return nil
}

// Shutdown 尽力删除服务端 session。
func (t *HTTPTransport) Shutdown(ctx context.Context) error {
	return t.DeleteSession(ctx)
}

// DeleteSession 尽力清理基于 session 的 HTTP 服务状态。
func (t *HTTPTransport) DeleteSession(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	t.mu.Lock()
	sessionID := t.sessionID
	protocolVersion := t.ProtocolVersion
	t.mu.Unlock()
	if sessionID == "" {
		return nil
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.URL, nil)
	if err != nil {
		return nil
	}
	for name, value := range t.Headers {
		request.Header.Set(name, value)
	}
	request.Header.Set("Mcp-Session-Id", sessionID)
	request.Header.Set("MCP-Protocol-Version", protocolVersion)
	response, err := t.httpClient().Do(request)
	if err != nil {
		return nil
	}
	response.Body.Close()
	return nil
}

// SessionID 返回当前 HTTP session id。
func (t *HTTPTransport) SessionID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sessionID
}

// LastResponseHeaders 返回最近一次 POST 响应头的副本。
func (t *HTTPTransport) LastResponseHeaders() http.Header {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lastResponseHeaders.Clone()
}

// SetProtocolVersion 更新 initialize 协商后的协议版本。
func (t *HTTPTransport) SetProtocolVersion(version string) {
	t.mu.Lock()
	t.ProtocolVersion = version
	t.mu.Unlock()
}

func (t *HTTPTransport) post(ctx context.Context, body map[string]any, includeSession bool) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encoding MCP HTTP request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, t.URL, bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("creating MCP HTTP request: %w", err)
	}
	for name, value := range t.Headers {
		request.Header.Set(name, value)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	t.mu.Lock()
	protocolVersion := t.ProtocolVersion
	sessionID := t.sessionID
	t.mu.Unlock()
	request.Header.Set("MCP-Protocol-Version", protocolVersion)
	if includeSession && sessionID != "" {
		request.Header.Set("Mcp-Session-Id", sessionID)
	}
	response, err := t.httpClient().Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		response.Body.Close()
		return nil, &mcpHTTPStatusError{status: response.Status}
	}
	t.mu.Lock()
	t.lastResponseHeaders = response.Header.Clone()
	if value := response.Header.Get("Mcp-Session-Id"); value != "" {
		t.sessionID = value
	}
	t.mu.Unlock()
	return response, nil
}

type mcpHTTPStatusError struct {
	status string
}

func (e *mcpHTTPStatusError) Error() string {
	return "MCP HTTP: " + e.status
}

func (t *HTTPTransport) httpClient() *http.Client {
	timeout := t.Timeout
	if timeout <= 0 {
		timeout = defaultMCPTimeout
	}
	if t.Client == nil {
		return &http.Client{Timeout: timeout}
	}
	if t.Client.Timeout > 0 {
		return t.Client
	}
	client := *t.Client
	client.Timeout = timeout
	return &client
}

func (t *HTTPTransport) readSSE(ctx context.Context, reader io.Reader, requestID int64) (any, error) {
	var result any
	errComplete := errors.New("MCP SSE response complete")
	err := iterateSSE(ctx, reader, func(_ string, data string) error {
		payloadText := strings.TrimSpace(data)
		if payloadText == "" {
			return nil
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(payloadText), &payload); err != nil {
			return nil
		}
		if jsonRPCIDMatches(payload["id"], requestID) {
			if rpcError, exists := payload["error"]; exists {
				return mcpRPCError(rpcError)
			}
			if value, exists := payload["result"]; exists {
				result = value
			} else {
				result = map[string]any{}
			}
			return errComplete
		}
		method, ok := payload["method"].(string)
		if ok && method != "" && t.NotificationHandler != nil {
			params, _ := payload["params"].(map[string]any)
			if params == nil {
				params = map[string]any{}
			}
			t.NotificationHandler(method, params)
		}
		return nil
	})
	if errors.Is(err, errComplete) {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, errors.New("MCP HTTP stream ended before response")
}

func readMCPJSON(reader io.Reader) (any, error) {
	limited := io.LimitReader(reader, maxMCPMessageBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("reading MCP HTTP response: %w", err)
	}
	if len(data) > maxMCPMessageBytes {
		return nil, fmt.Errorf("MCP HTTP response exceeds %d bytes", maxMCPMessageBytes)
	}
	if strings.TrimSpace(string(data)) == "" {
		return map[string]any{}, nil
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("decoding MCP HTTP response: %w", err)
	}
	if rpcError, exists := payload["error"]; exists {
		return nil, mcpRPCError(rpcError)
	}
	if result, exists := payload["result"]; exists {
		return result, nil
	}
	return map[string]any{}, nil
}

// MCPClient 负责 initialize、工具发现与工具调用。
type MCPClient struct {
	Server  NormalizedMCPServer
	sandbox *SandboxPolicy

	mu           sync.Mutex
	transport    MCPTransport
	tools        []map[string]any
	dirtyVersion uint64
	cleanVersion uint64
}

// NewMCPClient 创建尚未连接的 MCP 客户端。
func NewMCPClient(server NormalizedMCPServer, sandbox *SandboxPolicy) *MCPClient {
	return &MCPClient{Server: server, sandbox: sandbox}
}

// ServerName 返回配置中的 MCP server 名称。
func (c *MCPClient) ServerName() string {
	return c.Server.Name
}

// Start 打开传输、完成握手并拉取工具列表。
func (c *MCPClient) Start(ctx context.Context) error {
	switch {
	case c.Server.Command != "":
		return c.startStdio(ctx)
	case c.Server.URL != "":
		return c.startHTTP(ctx)
	default:
		return fmt.Errorf("MCP server %s has no command or url", c.Server.Name)
	}
}

func (c *MCPClient) startStdio(ctx context.Context) error {
	if c.sandbox != nil {
		if err := c.sandbox.CheckCommand(strings.Join(append([]string{c.Server.Command}, c.Server.Args...), " ")); err != nil {
			return err
		}
	}
	transport := NewStdioTransport(
		c.Server.Command, c.Server.Args, c.Server.Env, c.sandbox, c.Server.Timeout, c.handleNotification,
	)
	if err := transport.Start(); err != nil {
		return err
	}
	if err := c.initialize(ctx, transport, false); err != nil {
		_ = transport.Shutdown(context.Background())
		return err
	}
	return nil
}

func (c *MCPClient) startHTTP(ctx context.Context) error {
	if c.sandbox != nil {
		if err := c.sandbox.CheckNetwork(c.Server.URL); err != nil {
			return err
		}
	}
	transport := NewHTTPTransport(
		c.Server.URL, mcpProtocolVersion(), c.Server.Headers, c.Server.Timeout, c.handleNotification,
	)
	if err := c.initialize(ctx, transport, true); err != nil {
		_ = transport.Shutdown(context.Background())
		return err
	}
	return nil
}

func (c *MCPClient) initialize(ctx context.Context, transport MCPTransport, negotiateHTTP bool) error {
	result, err := transport.Request(ctx, "initialize", mcpInitializeParams())
	if err != nil {
		return err
	}
	initializeResult, ok := result.(map[string]any)
	if !ok {
		return errors.New("MCP initialize returned a non-object result")
	}
	if negotiateHTTP {
		if rawVersion, exists := initializeResult["protocolVersion"]; exists && rawVersion != nil {
			version, ok := rawVersion.(string)
			if !ok {
				return errors.New("MCP initialize returned a non-string protocolVersion")
			}
			if version == "" {
				return errors.New("MCP initialize returned an empty protocolVersion")
			}
			if httpTransport, ok := transport.(*HTTPTransport); ok {
				httpTransport.SetProtocolVersion(version)
			}
		}
	}
	if err := transport.Notify(ctx, "notifications/initialized", map[string]any{}); err != nil {
		return err
	}
	tools, err := c.listTools(ctx, transport)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.transport = transport
	c.tools = tools
	c.cleanVersion = c.dirtyVersion
	c.mu.Unlock()
	return nil
}

// Shutdown 关闭当前传输。
func (c *MCPClient) Shutdown(ctx context.Context) error {
	c.mu.Lock()
	transport := c.transport
	c.transport = nil
	c.mu.Unlock()
	if transport == nil {
		return nil
	}
	return transport.Shutdown(ctx)
}

// RefreshTools 在收到 tools/list_changed 后刷新缓存。
func (c *MCPClient) RefreshTools(ctx context.Context) (bool, error) {
	c.mu.Lock()
	transport := c.transport
	dirtyVersion, cleanVersion := c.dirtyVersion, c.cleanVersion
	c.mu.Unlock()
	if transport == nil || dirtyVersion == cleanVersion {
		return false, nil
	}
	tools, err := c.listTools(ctx, transport)
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	c.tools = tools
	c.cleanVersion = dirtyVersion
	c.mu.Unlock()
	return true, nil
}

func (c *MCPClient) listTools(ctx context.Context, transport MCPTransport) ([]map[string]any, error) {
	tools := make([]map[string]any, 0)
	cursor := ""
	for {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		result, err := transport.Request(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		page, ok := result.(map[string]any)
		if !ok {
			return nil, errors.New("MCP tools/list returned a non-object result")
		}
		rawTools, exists := page["tools"]
		if exists {
			items, ok := rawTools.([]any)
			if !ok {
				return nil, errors.New("MCP tools/list returned non-list tools")
			}
			for _, item := range items {
				tool, ok := item.(map[string]any)
				if !ok {
					return nil, errors.New("MCP tools/list returned a non-object tool")
				}
				name, ok := tool["name"].(string)
				if !ok || name == "" {
					return nil, errors.New("MCP tools/list returned a tool without a valid name")
				}
				tools = append(tools, cloneObject(tool))
			}
		}
		nextCursor := ""
		if rawCursor, exists := page["nextCursor"]; exists && rawCursor != nil {
			var ok bool
			nextCursor, ok = rawCursor.(string)
			if !ok {
				return nil, errors.New("MCP tools/list returned a non-string nextCursor")
			}
		}
		if nextCursor == "" || nextCursor == cursor {
			return tools, nil
		}
		cursor = nextCursor
	}
}

func (c *MCPClient) handleNotification(method string, _ map[string]any) {
	if method != "notifications/tools/list_changed" && method != "tools/list_changed" {
		return
	}
	c.mu.Lock()
	c.dirtyVersion++
	c.mu.Unlock()
}

// Tools 返回已发现工具的副本。
func (c *MCPClient) Tools() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	tools := make([]map[string]any, len(c.tools))
	for index, tool := range c.tools {
		tools[index] = cloneObject(tool)
	}
	return tools
}

// QualifiedName 生成不会和内置工具冲突的 MCP 工具名。
func (c *MCPClient) QualifiedName(toolName string) string {
	return "mcp__" + c.Server.Name + "__" + toolName
}

// CallToolResult 调用 MCP 工具并规范化富内容结果。
func (c *MCPClient) CallToolResult(ctx context.Context, qualifiedName string, arguments map[string]any) (ToolResult, error) {
	if _, err := c.RefreshTools(ctx); err != nil {
		return ToolResult{}, err
	}
	c.mu.Lock()
	transport := c.transport
	c.mu.Unlock()
	if transport == nil {
		return ToolResult{}, errors.New("MCP client not started")
	}
	prefix := "mcp__" + c.Server.Name + "__"
	if !strings.HasPrefix(qualifiedName, prefix) {
		return ToolResult{}, fmt.Errorf("unknown MCP tool: %s", qualifiedName)
	}
	result, err := transport.Request(ctx, "tools/call", map[string]any{
		"name": qualifiedName[len(prefix):], "arguments": arguments,
	})
	if err != nil {
		return ToolResult{}, err
	}
	return normalizeMCPToolResult(result), nil
}

// CallTool 兼容文本调用方，失败时返回结构化错误。
func (c *MCPClient) CallTool(ctx context.Context, qualifiedName string, arguments map[string]any) (string, error) {
	result, err := c.CallToolResult(ctx, qualifiedName, arguments)
	if err != nil {
		return "", err
	}
	if result.IsFailure() {
		return "", NewFatalError(result.Content, result.ErrorType, "")
	}
	return result.ToModelText()
}

func normalizeMCPToolResult(raw any) ToolResult {
	result, ok := raw.(map[string]any)
	if !ok {
		return FatalResult("mcp_protocol_error", "MCP tools/call returned a non-object result", "", nil, nil)
	}
	rawContent, exists := result["content"]
	if !exists {
		rawContent = []any{}
	}
	content, ok := rawContent.([]any)
	if !ok {
		return FatalResult("mcp_protocol_error", "MCP tools/call returned non-list content", "", nil, nil)
	}
	texts := make([]string, 0)
	for _, rawBlock := range content {
		block, ok := rawBlock.(map[string]any)
		if !ok || block["type"] != "text" {
			continue
		}
		if text, ok := block["text"].(string); ok {
			texts = append(texts, boundedMCPText(text))
		}
	}
	blocks := mcpContentToMessageBlocks(content)
	message := boundedMCPBlockJSON(result)
	if len(texts) > 0 {
		message = boundedMCPText(strings.Join(texts, "\n"))
	}
	if rawIsError, exists := result["isError"]; exists && pythonJSONTruthy(rawIsError) {
		return FatalResult("mcp_tool_error", message, "", nil, blocks)
	}
	return SuccessResult(message, nil, blocks)
}

func mcpContentToMessageBlocks(content any) []ContentBlock {
	items, ok := content.([]any)
	if !ok {
		return nil
	}
	blocks := make([]ContentBlock, 0, len(items))
	for _, rawBlock := range items {
		block, isObject := rawBlock.(map[string]any)
		if isObject && block["type"] == "text" {
			if text, ok := block["text"].(string); ok {
				blocks = append(blocks, ContentBlock{"type": "text", "text": boundedMCPText(text)})
				continue
			}
		}
		if isObject && block["type"] == "image" {
			data, dataOK := block["data"].(string)
			mimeType, mimeOK := block["mimeType"].(string)
			mimeType = strings.ToLower(mimeType)
			_, supported := anthropicImageMIMETypes[mimeType]
			if dataOK && mimeOK && supported {
				blocks = append(blocks, ContentBlock{
					"type":   "image",
					"source": map[string]any{"type": "base64", "media_type": mimeType, "data": data},
				})
				continue
			}
		}
		if isObject && block["type"] == "resource" {
			if resource, ok := block["resource"].(map[string]any); ok {
				if text, ok := resource["text"].(string); ok {
					uri := any("")
					if value, exists := resource["uri"]; exists {
						uri = value
					}
					normalized := map[string]any{"type": "resource", "uri": uri, "text": boundedMCPText(text)}
					if mimeType, exists := resource["mimeType"]; exists && mimeType != nil {
						normalized["mimeType"] = mimeType
					}
					blocks = append(blocks, ContentBlock{"type": "text", "text": boundedMCPBlockJSON(normalized)})
					continue
				}
			}
		}
		blocks = append(blocks, ContentBlock{"type": "text", "text": boundedMCPBlockJSON(rawBlock)})
	}
	return blocks
}

func boundedMCPText(text string) string {
	runes := []rune(text)
	if len(runes) <= mcpTextMaxChars {
		return text
	}
	suffix := fmt.Sprintf("\n(truncated after %d of %d characters)", mcpTextMaxChars, len(runes))
	allowed := mcpTextMaxChars - len([]rune(suffix))
	return string(runes[:allowed]) + suffix
}

func boundedMCPBlockJSON(block any) string {
	kind := "unknown"
	if object, ok := block.(map[string]any); ok {
		if value, ok := object["type"].(string); ok {
			kind = value
		}
	}
	encoded, err := marshalMCPJSON(block)
	if err != nil {
		encoded, _ = marshalMCPJSON(map[string]any{"type": kind, "repr": fmt.Sprintf("%#v", block)})
	}
	characters := []rune(string(encoded))
	if len(characters) <= mcpFallbackJSONMaxChars {
		return string(encoded)
	}
	prefixLength := mcpFallbackJSONMaxChars / 2
	for {
		bounded, _ := marshalMCPJSON(map[string]any{
			"type": kind, "truncated": true, "original_chars": len(characters),
			"json_prefix": string(characters[:prefixLength]),
		})
		if len([]rune(string(bounded))) <= mcpFallbackJSONMaxChars || prefixLength == 0 {
			return string(bounded)
		}
		prefixLength /= 2
	}
}

func marshalMCPJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte{'\n'}), nil
}

func jsonRPCIDMatches(value any, expected int64) bool {
	switch id := value.(type) {
	case float64:
		return id == float64(expected)
	case json.Number:
		parsed, err := id.Int64()
		return err == nil && parsed == expected
	case int64:
		return id == expected
	case int:
		return int64(id) == expected
	default:
		return false
	}
}

func mcpRPCError(value any) error {
	encoded, err := marshalMCPJSON(value)
	if err == nil {
		return fmt.Errorf("MCP JSON-RPC error: %s", encoded)
	}
	return fmt.Errorf("MCP JSON-RPC error: %v", value)
}

func cloneStringMap(source map[string]string) map[string]string {
	if len(source) == 0 {
		return map[string]string{}
	}
	result := make(map[string]string, len(source))
	for key, value := range source {
		result[key] = value
	}
	return result
}

func mergeProcessEnvironment(base []string, overrides map[string]string) []string {
	values := envMap(base)
	for key, value := range overrides {
		values[key] = value
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	result := make([]string, 0, len(keys))
	for _, key := range keys {
		result = append(result, key+"="+values[key])
	}
	return result
}

func truncateRunes(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit])
}
