package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultMCPProtocolVersion = "2025-06-18"
	defaultMCPTimeout         = 30 * time.Second
	maxMCPMessageBytes        = 16 << 20
	mcpFallbackJSONMaxChars   = 4096
	mcpTextMaxChars           = 4096
	maxMCPStderrBytes         = 64 << 10
)

var anthropicImageMIMETypes = map[string]struct{}{
	"image/jpeg": {},
	"image/png":  {},
	"image/gif":  {},
	"image/webp": {},
}

func mcpProtocolVersion() string {
	if version := os.Getenv("MCP_PROTOCOL_VERSION"); version != "" {
		return version
	}
	return defaultMCPProtocolVersion
}

// mcpSessionAdapter 将官方 SDK 类型限制在 MCP 边界内。
type mcpSessionAdapter interface {
	ListTools(context.Context) ([]map[string]any, error)
	CallTool(context.Context, string, map[string]any) (any, error)
	Close() error
}

type sdkMCPSession struct {
	session *mcp.ClientSession
}

func (s *sdkMCPSession) ListTools(ctx context.Context) ([]map[string]any, error) {
	tools := make([]map[string]any, 0)
	for tool, err := range s.session.Tools(ctx, nil) {
		if err != nil {
			return nil, err
		}
		object, err := sdkMCPObject(tool)
		if err != nil {
			return nil, fmt.Errorf("converting MCP tool: %w", err)
		}
		if name, ok := object["name"].(string); !ok || name == "" {
			return nil, errors.New("MCP tools/list returned a tool without a valid name")
		}
		tools = append(tools, object)
	}
	return tools, nil
}

func (s *sdkMCPSession) CallTool(ctx context.Context, name string, arguments map[string]any) (any, error) {
	result, err := s.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		return nil, err
	}
	return sdkMCPObject(result)
}

func (s *sdkMCPSession) Close() error {
	return s.session.Close()
}

func sdkMCPObject(value any) (map[string]any, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var object map[string]any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&object); err != nil {
		return nil, err
	}
	return object, nil
}

// MCPClient 负责官方 SDK session 与 nanocode 工具契约之间的转换。
type MCPClient struct {
	Server  NormalizedMCPServer
	sandbox *SandboxPolicy

	mu           sync.Mutex
	session      mcpSessionAdapter
	tools        []map[string]any
	dirtyVersion uint64
	cleanVersion uint64
	stderr       *boundedMCPStderr
}

// NewMCPClient 创建尚未连接的 MCP 客户端。
func NewMCPClient(server NormalizedMCPServer, sandbox *SandboxPolicy) *MCPClient {
	return &MCPClient{Server: server, sandbox: sandbox}
}

// ServerName 返回配置中的 MCP server 名称。
func (c *MCPClient) ServerName() string {
	return c.Server.Name
}

// Start 打开官方 SDK transport、握手并拉取完整工具列表。
func (c *MCPClient) Start(ctx context.Context) error {
	ctx, cancel := mcpRequestContext(ctx, c.Server.Timeout)
	defer cancel()

	c.mu.Lock()
	if c.session != nil {
		c.mu.Unlock()
		return errors.New("MCP client already started")
	}
	c.mu.Unlock()

	transport, err := c.makeTransport()
	if err != nil {
		return err
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "nanocode", Version: Version}, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {
			c.markToolsDirty()
		},
	})
	client.AddSendingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			if method == "initialize" {
				if params, ok := request.GetParams().(*mcp.InitializeParams); ok {
					params.ProtocolVersion = mcpProtocolVersion()
					params.Capabilities = &mcp.ClientCapabilities{}
				}
			}
			return next(ctx, method, request)
		}
	})
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return c.withStderr(err)
	}
	adapter := &sdkMCPSession{session: session}
	tools, err := adapter.ListTools(ctx)
	if err != nil {
		_ = adapter.Close()
		return c.withStderr(err)
	}
	c.mu.Lock()
	c.session = adapter
	c.tools = tools
	c.cleanVersion = c.dirtyVersion
	c.mu.Unlock()
	return nil
}

func (c *MCPClient) makeTransport() (mcp.Transport, error) {
	switch {
	case c.Server.Command != "":
		return c.makeCommandTransport()
	case c.Server.URL != "":
		if c.sandbox != nil {
			if err := c.sandbox.CheckNetwork(c.Server.URL); err != nil {
				return nil, err
			}
		}
		timeout := c.Server.Timeout
		if timeout <= 0 {
			timeout = defaultMCPTimeout
		}
		base := http.DefaultTransport
		client := &http.Client{
			Transport: &mcpHeaderTransport{base: base, headers: cloneStringMap(c.Server.Headers)},
			Timeout:   timeout,
		}
		return &mcp.StreamableClientTransport{
			Endpoint: c.Server.URL, HTTPClient: client, MaxRetries: -1, DisableStandaloneSSE: true,
		}, nil
	default:
		return nil, fmt.Errorf("MCP server %s has no command or url", c.Server.Name)
	}
}

func (c *MCPClient) makeCommandTransport() (mcp.Transport, error) {
	argv := append([]string{c.Server.Command}, c.Server.Args...)
	if c.sandbox != nil {
		if err := c.sandbox.CheckCommand(strings.Join(argv, " ")); err != nil {
			return nil, err
		}
	}
	environment := mergeProcessEnvironment(os.Environ(), c.Server.Env)
	cwd := ""
	var childConfig ChildProcessConfig
	if c.sandbox != nil && c.sandbox.Enabled() {
		keys := make([]string, 0, len(c.Server.Env))
		for key := range c.Server.Env {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		config, err := c.sandbox.ChildProcessConfig("", environment, keys, true)
		if err != nil {
			return nil, err
		}
		cwd, environment, childConfig = config.CWD, config.Env, config
		if strings.ToLower(strings.TrimSpace(c.sandbox.OSIsolation)) != "none" {
			wrapped, active, err := c.sandbox.WrapOSCommand(argv, cwd, environment)
			if err != nil {
				return nil, err
			}
			if active {
				argv = wrapped
			}
		}
	}
	var err error
	argv, err = childConfig.WrapCommand(argv)
	if err != nil {
		return nil, err
	}
	command := exec.Command(argv[0], argv[1:]...)
	command.Env = environment
	command.Dir = cwd
	configureProcessGroup(command)
	stderr := &boundedMCPStderr{}
	command.Stderr = stderr
	c.mu.Lock()
	c.stderr = stderr
	c.mu.Unlock()
	return &mcpCommandTransport{command: command, terminateDuration: c.Server.Timeout}, nil
}

// mcpCommandTransport 在官方 IO transport 外保留消息上限和进程组清理。
type mcpCommandTransport struct {
	command           *exec.Cmd
	terminateDuration time.Duration
}

func (t *mcpCommandTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	stdout, err := t.command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stdin, err := t.command.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := t.command.Start(); err != nil {
		return nil, err
	}
	transport := &mcp.IOTransport{
		Reader: &mcpLineLimitReadCloser{ReadCloser: stdout, limit: maxMCPMessageBytes},
		Writer: stdin,
	}
	connection, err := transport.Connect(ctx)
	if err != nil {
		_ = terminateProcessGroup(t.command.Process)
		return nil, err
	}
	duration := t.terminateDuration
	if duration <= 0 {
		duration = defaultMCPTimeout
	}
	return &mcpCommandConnection{Connection: connection, command: t.command, terminateDuration: duration}, nil
}

type mcpCommandConnection struct {
	mcp.Connection
	command           *exec.Cmd
	terminateDuration time.Duration
	once              sync.Once
	closeErr          error
}

func (c *mcpCommandConnection) Close() error {
	c.once.Do(func() {
		connectionErr := c.Connection.Close()
		if errors.Is(connectionErr, os.ErrClosed) {
			connectionErr = nil
		}
		wait := make(chan error, 1)
		go func() { wait <- c.command.Wait() }()
		timer := time.NewTimer(c.terminateDuration)
		defer timer.Stop()
		select {
		case <-wait:
			c.closeErr = connectionErr
		case <-timer.C:
			killErr := terminateProcessGroup(c.command.Process)
			<-wait
			c.closeErr = errors.Join(connectionErr, killErr)
		}
	})
	return c.closeErr
}

type mcpHeaderTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (t *mcpHeaderTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.Header = request.Header.Clone()
	for name, value := range t.headers {
		clone.Header.Set(name, value)
	}
	response, err := t.base.RoundTrip(clone)
	if err != nil || response == nil {
		return response, err
	}
	if clone.Method == http.MethodDelete {
		closeErr := response.Body.Close()
		response.Body = http.NoBody
		if closeErr != nil {
			return nil, closeErr
		}
		return response, nil
	}
	if strings.HasPrefix(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream") {
		response.Body = &mcpLineLimitReadCloser{ReadCloser: response.Body, limit: maxMCPMessageBytes}
	} else {
		response.Body = &mcpTotalLimitReadCloser{ReadCloser: response.Body, remaining: maxMCPMessageBytes}
	}
	return response, nil
}

type mcpTotalLimitReadCloser struct {
	io.ReadCloser
	remaining int
}

func (r *mcpTotalLimitReadCloser) Read(payload []byte) (int, error) {
	if r.remaining == 0 {
		var probe [1]byte
		if count, err := r.ReadCloser.Read(probe[:]); count > 0 {
			return 0, fmt.Errorf("MCP message exceeds %d bytes", maxMCPMessageBytes)
		} else {
			return 0, err
		}
	}
	if len(payload) > r.remaining {
		payload = payload[:r.remaining]
	}
	count, err := r.ReadCloser.Read(payload)
	r.remaining -= count
	return count, err
}

type mcpLineLimitReadCloser struct {
	io.ReadCloser
	limit int
	line  int
}

func (r *mcpLineLimitReadCloser) Read(payload []byte) (int, error) {
	count, err := r.ReadCloser.Read(payload)
	for index, character := range payload[:count] {
		if character == '\n' {
			r.line = 0
			continue
		}
		r.line++
		if r.line > r.limit {
			return index, fmt.Errorf("MCP message exceeds %d bytes", r.limit)
		}
	}
	return count, err
}

type boundedMCPStderr struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (w *boundedMCPStderr) Write(payload []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	written := len(payload)
	remaining := maxMCPStderrBytes - w.buffer.Len()
	if remaining > 0 {
		_, _ = w.buffer.Write(payload[:min(len(payload), remaining)])
	}
	return written, nil
}

func (w *boundedMCPStderr) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buffer.String()
}

func (c *MCPClient) withStderr(err error) error {
	c.mu.Lock()
	stderr := c.stderr
	c.mu.Unlock()
	if stderr == nil || strings.TrimSpace(stderr.String()) == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, truncateRunes(strings.TrimSpace(stderr.String()), 500))
}

func mcpRequestContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = defaultMCPTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

// Shutdown 关闭当前 SDK session；取消的 ctx 不阻止后台清理已开始的连接。
func (c *MCPClient) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	session := c.session
	c.session = nil
	c.mu.Unlock()
	if session == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- session.Close() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RefreshTools 在收到 tools/list_changed 后用 SDK pagination 刷新缓存。
func (c *MCPClient) RefreshTools(ctx context.Context) (bool, error) {
	c.mu.Lock()
	session := c.session
	dirtyVersion, cleanVersion := c.dirtyVersion, c.cleanVersion
	c.mu.Unlock()
	if session == nil || dirtyVersion == cleanVersion {
		return false, nil
	}
	requestCtx, cancel := mcpRequestContext(ctx, c.Server.Timeout)
	defer cancel()
	tools, err := session.ListTools(requestCtx)
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	if c.session != session {
		c.mu.Unlock()
		return false, errors.New("MCP session changed while refreshing tools")
	}
	c.tools = tools
	c.cleanVersion = dirtyVersion
	c.mu.Unlock()
	return true, nil
}

func (c *MCPClient) markToolsDirty() {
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

// CallToolResult 调用 SDK 工具并规范化富内容结果。
func (c *MCPClient) CallToolResult(ctx context.Context, qualifiedName string, arguments map[string]any) (ToolResult, error) {
	if _, err := c.RefreshTools(ctx); err != nil {
		return ToolResult{}, err
	}
	prefix := "mcp__" + c.Server.Name + "__"
	if !strings.HasPrefix(qualifiedName, prefix) {
		return ToolResult{}, fmt.Errorf("unknown MCP tool: %s", qualifiedName)
	}
	c.mu.Lock()
	session := c.session
	c.mu.Unlock()
	if session == nil {
		return ToolResult{}, errors.New("MCP client not started")
	}
	requestCtx, cancel := mcpRequestContext(ctx, c.Server.Timeout)
	defer cancel()
	result, err := session.CallTool(requestCtx, qualifiedName[len(prefix):], arguments)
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
					"type": "image", "source": map[string]any{"type": "base64", "media_type": mimeType, "data": data},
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
