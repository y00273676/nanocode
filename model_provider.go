package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultAPITimeout       = 120 * time.Second
	defaultMaxTokens        = 8192
	defaultCircuitThreshold = 5
	defaultCircuitCooldown  = 30 * time.Second
	maxSSELineBytes         = 16 << 20

	defaultAnthropicEndpoint  = "https://api.anthropic.com/v1/messages"
	defaultAnthropicModel     = "claude-opus-4-5"
	defaultOpenRouterEndpoint = "https://openrouter.ai/api/v1/messages"
	defaultOpenRouterModel    = "anthropic/claude-opus-4.5"
)

// TextCallback 接收流式文本增量。
type TextCallback func(string)

// UsageStats 累计模型请求和 token 用量。
type UsageStats struct {
	Requests     int
	InputTokens  int
	OutputTokens int
}

func (u *UsageStats) add(usage any) {
	u.Requests++
	values, ok := usage.(map[string]any)
	if !ok {
		return
	}
	u.InputTokens += usageInteger(values, "input_tokens", "prompt_tokens")
	u.OutputTokens += usageInteger(values, "output_tokens", "completion_tokens")
}

func usageInteger(values map[string]any, primary, fallback string) int {
	value, ok := values[primary]
	if !ok {
		value = values[fallback]
	}
	switch number := value.(type) {
	case json.Number:
		parsed, _ := strconv.Atoi(number.String())
		return parsed
	case float64:
		return int(number)
	case float32:
		return int(number)
	case int:
		return number
	case int64:
		return int(number)
	case string:
		parsed, _ := strconv.Atoi(number)
		return parsed
	default:
		return 0
	}
}

// ModelProvider 是模型 provider 的最小可注入协议。
type ModelProvider interface {
	Complete(context.Context, []map[string]any, string, []map[string]any, TextCallback) (map[string]any, error)
	ModelName() string
	UsageStats() UsageStats
}

// CircuitBreaker 在连续故障时短暂阻断 provider。
type CircuitBreaker struct {
	FailureThreshold int
	Cooldown         time.Duration

	mu       sync.Mutex
	failures int
	openedAt time.Time
	now      func() time.Time
}

// NewCircuitBreaker 创建带显式阈值和冷却时间的熔断器。
func NewCircuitBreaker(failureThreshold int, cooldown time.Duration) *CircuitBreaker {
	return &CircuitBreaker{FailureThreshold: failureThreshold, Cooldown: cooldown}
}

// BeforeRequest 在熔断期间返回带剩余等待时间的可重试错误。
func (b *CircuitBreaker) BeforeRequest() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.openedAt.IsZero() {
		return nil
	}
	remaining := b.Cooldown - b.currentTime().Sub(b.openedAt)
	if remaining > 0 {
		return NewRetryableError(
			"provider circuit is open",
			ErrorType("circuit_open"),
			"",
			remaining,
			true,
		)
	}
	b.failures = 0
	b.openedAt = time.Time{}
	return nil
}

// RecordSuccess 关闭熔断器并清空连续失败计数。
func (b *CircuitBreaker) RecordSuccess() {
	b.mu.Lock()
	b.failures = 0
	b.openedAt = time.Time{}
	b.mu.Unlock()
}

// RecordFailure 记录一次可重试失败，并在达到阈值时打开熔断器。
func (b *CircuitBreaker) RecordFailure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures++
	threshold := b.FailureThreshold
	if threshold <= 0 {
		threshold = defaultCircuitThreshold
	}
	if b.failures >= threshold {
		b.openedAt = b.currentTime()
	}
}

// Failures 返回当前连续失败次数。
func (b *CircuitBreaker) Failures() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failures
}

// OpenedAt 返回熔断器打开时间；未打开时为零值。
func (b *CircuitBreaker) OpenedAt() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.openedAt
}

func (b *CircuitBreaker) currentTime() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// MessagesAPIProvider 实现 Anthropic/OpenRouter Messages API。
type MessagesAPIProvider struct {
	Endpoint   string
	APIKey     string
	Model      string
	Timeout    time.Duration
	OpenRouter bool
	Client     *http.Client

	CircuitBreaker *CircuitBreaker
	RetryOptions   RetryOptions

	mu            sync.Mutex
	usage         UsageStats
	retryObserver RetryObserver
}

// NewMessagesAPIProvider 创建 Messages API provider。
func NewMessagesAPIProvider(endpoint, apiKey, model string, timeout time.Duration, openRouter bool) *MessagesAPIProvider {
	if timeout <= 0 {
		timeout = defaultAPITimeout
	}
	return &MessagesAPIProvider{
		Endpoint:       endpoint,
		APIKey:         apiKey,
		Model:          model,
		Timeout:        timeout,
		OpenRouter:     openRouter,
		Client:         newIdleTimeoutHTTPClient(timeout),
		CircuitBreaker: NewCircuitBreaker(defaultCircuitThreshold, defaultCircuitCooldown),
	}
}

// ModelName 返回当前请求使用的模型名。
func (p *MessagesAPIProvider) ModelName() string {
	return p.Model
}

// UsageStats 返回累计 usage 的并发安全快照。
func (p *MessagesAPIProvider) UsageStats() UsageStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.usage
}

// SetRetryObserver 设置当前模型请求的退避审计回调。
func (p *MessagesAPIProvider) SetRetryObserver(observer RetryObserver) {
	p.mu.Lock()
	p.retryObserver = observer
	p.mu.Unlock()
}

// Complete 执行一次包含内部 HTTP 重试的 Messages API 请求。
func (p *MessagesAPIProvider) Complete(
	ctx context.Context,
	messages []map[string]any,
	systemPrompt string,
	toolsSchema []map[string]any,
	onText TextCallback,
) (map[string]any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	breaker := p.breaker()
	if err := breaker.BeforeRequest(); err != nil {
		return nil, err
	}

	result, err := p.complete(ctx, messages, systemPrompt, toolsSchema, onText)
	if err != nil {
		var retryable *RetryableError
		if errors.As(err, &retryable) {
			breaker.RecordFailure()
		}
		return nil, err
	}
	breaker.RecordSuccess()
	p.mu.Lock()
	p.usage.add(result["usage"])
	p.mu.Unlock()
	return result, nil
}

func (p *MessagesAPIProvider) complete(
	ctx context.Context,
	messages []map[string]any,
	systemPrompt string,
	toolsSchema []map[string]any,
	onText TextCallback,
) (map[string]any, error) {
	payload := map[string]any{
		"model":      p.Model,
		"max_tokens": defaultMaxTokens,
		"system":     systemPrompt,
		"messages":   messages,
		"tools":      toolsSchema,
		"stream":     onText != nil,
	}
	if !p.OpenRouter {
		payload["tool_choice"] = map[string]any{
			"type":                      "auto",
			"disable_parallel_tool_use": false,
		}
	}

	options := p.retryOptions()
	response, err := RetryWithBackoff(ctx, func() (*http.Response, error) {
		return p.open(ctx, payload)
	}, options)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	if onText != nil {
		return p.consumeStream(ctx, response.Body, onText)
	}
	return readJSONResponse(response.Body)
}

func (p *MessagesAPIProvider) breaker() *CircuitBreaker {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.CircuitBreaker == nil {
		p.CircuitBreaker = NewCircuitBreaker(defaultCircuitThreshold, defaultCircuitCooldown)
	}
	return p.CircuitBreaker
}

func (p *MessagesAPIProvider) retryOptions() RetryOptions {
	p.mu.Lock()
	defer p.mu.Unlock()
	options := p.RetryOptions
	if p.retryObserver != nil {
		options.OnRetry = p.retryObserver
	}
	return options
}

func (p *MessagesAPIProvider) httpClient() *http.Client {
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = defaultAPITimeout
	}
	if p.Client == nil {
		return newIdleTimeoutHTTPClient(timeout)
	}
	return p.Client
}

type idleTimeoutConn struct {
	net.Conn
	timeout time.Duration
}

func (connection *idleTimeoutConn) Read(payload []byte) (int, error) {
	if connection.timeout > 0 {
		_ = connection.SetReadDeadline(time.Now().Add(connection.timeout))
	}
	return connection.Conn.Read(payload)
}

func (connection *idleTimeoutConn) Write(payload []byte) (int, error) {
	if connection.timeout > 0 {
		_ = connection.SetWriteDeadline(time.Now().Add(connection.timeout))
	}
	return connection.Conn.Write(payload)
}

func newIdleTimeoutHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		connection, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &idleTimeoutConn{Conn: connection, timeout: timeout}, nil
	}
	transport.ResponseHeaderTimeout = timeout
	transport.TLSHandshakeTimeout = timeout
	return &http.Client{Transport: transport}
}

func (p *MessagesAPIProvider) open(ctx context.Context, payload map[string]any) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encoding Messages API request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("creating Messages API request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("anthropic-version", "2023-06-01")
	if p.OpenRouter {
		request.Header.Set("Authorization", "Bearer "+p.APIKey)
	} else {
		request.Header.Set("x-api-key", p.APIKey)
	}

	response, err := p.httpClient().Do(request)
	if err != nil {
		if contextError := ctx.Err(); contextError != nil {
			return nil, contextError
		}
		return nil, NewRetryableError(err.Error(), ErrorType("provider_unavailable"), "", 0, false)
	}
	if response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
		return response, nil
	}

	if retryableHTTPStatus(response.StatusCode) {
		retryAfter, hasRetryAfter := retryAfterDuration(response.Header.Get("Retry-After"))
		response.Body.Close()
		errorType := ErrorType("provider_unavailable")
		if response.StatusCode == http.StatusTooManyRequests {
			errorType = ErrorType("rate_limit")
		}
		return nil, NewRetryableError(
			fmt.Sprintf("HTTP %d: %s", response.StatusCode, http.StatusText(response.StatusCode)),
			errorType,
			"",
			retryAfter,
			hasRetryAfter,
		)
	}

	errorBody, readErr := io.ReadAll(response.Body)
	response.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("reading HTTP %d error response: %w", response.StatusCode, readErr)
	}
	return nil, fmt.Errorf("HTTP %d: %s", response.StatusCode, string(errorBody))
}

func retryableHTTPStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout,
		http.StatusConflict,
		http.StatusTooEarly,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func retryAfterDuration(value string) (time.Duration, bool) {
	if value == "" {
		return 0, false
	}
	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return 0, false
	}
	if seconds < 0 {
		seconds = 0
	}
	return time.Duration(seconds * float64(time.Second)), true
}

func readJSONResponse(reader io.Reader) (map[string]any, error) {
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, NewRetryableError(
			fmt.Sprintf("reading provider response: %v", err),
			ErrorType("provider_unavailable"),
			"",
			0,
			false,
		)
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("decoding provider response: %w", err)
	}
	if result == nil {
		return nil, errors.New("provider response must be a JSON object")
	}
	return result, nil
}

type streamState struct {
	blocks               map[int]map[string]any
	inputBuffers         map[int]string
	openRouterToolBlocks map[int]int
	usage                map[string]any
	stopReason           any
}

func newStreamState() *streamState {
	return &streamState{
		blocks:               make(map[int]map[string]any),
		inputBuffers:         make(map[int]string),
		openRouterToolBlocks: make(map[int]int),
		usage:                make(map[string]any),
	}
}

func (p *MessagesAPIProvider) consumeStream(ctx context.Context, reader io.Reader, onText TextCallback) (map[string]any, error) {
	state := newStreamState()
	err := iterateSSE(ctx, reader, func(eventName, data string) error {
		if data == "[DONE]" {
			return nil
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(data), &payload); err != nil || payload == nil {
			return nil
		}
		return p.consumeStreamPayload(payload, eventName, state, onText)
	})
	if err != nil {
		var transportError *sseTransportError
		if errors.As(err, &transportError) {
			if contextError := ctx.Err(); contextError != nil {
				return nil, contextError
			}
			return nil, NewRetryableError(
				fmt.Sprintf("reading provider stream: %v", transportError.err),
				ErrorType("provider_unavailable"),
				"",
				0,
				false,
			)
		}
		return nil, err
	}
	return map[string]any{
		"content":     validStreamBlocks(state.blocks),
		"usage":       state.usage,
		"stop_reason": state.stopReason,
		"model":       p.Model,
	}, nil
}

func (p *MessagesAPIProvider) consumeStreamPayload(
	payload map[string]any,
	eventName string,
	state *streamState,
	onText TextCallback,
) error {
	eventType, _ := payload["type"].(string)
	if eventName == "error" || eventType == "error" {
		errorPayload := payload["error"]
		if errorPayload == nil {
			errorPayload = payload
		}
		return raiseStreamError(errorPayload)
	}
	if errorPayload, exists := payload["error"]; exists {
		return raiseStreamError(errorPayload)
	}
	mergeUsage(state.usage, payload["usage"])

	switch eventType {
	case "message_start":
		if message, ok := payload["message"].(map[string]any); ok {
			mergeUsage(state.usage, message["usage"])
		}
	case "message_delta":
		if delta, ok := payload["delta"].(map[string]any); ok {
			if stopReason, exists := delta["stop_reason"]; exists {
				state.stopReason = stopReason
			}
		}
	case "content_block_start":
		index, ok := streamIndex(payload["index"], len(state.blocks))
		if !ok {
			return nil
		}
		contentBlock, ok := payload["content_block"].(map[string]any)
		if !ok {
			return nil
		}
		block := cloneObject(contentBlock)
		state.blocks[index] = block
		if block["type"] == "tool_use" {
			state.inputBuffers[index] = ""
		}
	case "content_block_delta":
		return consumeAnthropicDelta(payload, state, onText)
	case "content_block_stop":
		consumeAnthropicBlockStop(payload, state)
	default:
		if choices, ok := payload["choices"].([]any); ok && len(choices) > 0 {
			consumeOpenRouterDelta(choices, state, onText)
			if choice, ok := choices[0].(map[string]any); ok {
				if finishReason, ok := choice["finish_reason"].(string); ok && finishReason != "" {
					state.stopReason = finishReason
				}
			}
		}
	}
	return nil
}

func mergeUsage(target map[string]any, raw any) {
	usage, ok := raw.(map[string]any)
	if !ok {
		return
	}
	for key, value := range usage {
		target[key] = value
	}
}

func consumeAnthropicDelta(payload map[string]any, state *streamState, onText TextCallback) error {
	index, ok := streamIndex(payload["index"], 0)
	if !ok {
		return nil
	}
	delta, ok := payload["delta"].(map[string]any)
	if !ok {
		return nil
	}
	switch delta["type"] {
	case "text_delta":
		text, ok := delta["text"].(string)
		if !ok {
			return nil
		}
		block, exists := state.blocks[index]
		if !exists {
			block = map[string]any{"type": "text", "text": ""}
			state.blocks[index] = block
		}
		current, _ := block["text"].(string)
		block["text"] = current + text
		if text != "" && onText != nil {
			onText(text)
		}
	case "input_json_delta":
		if partial, ok := delta["partial_json"].(string); ok {
			state.inputBuffers[index] += partial
		}
	}
	return nil
}

func consumeAnthropicBlockStop(payload map[string]any, state *streamState) {
	index, ok := streamIndex(payload["index"], 0)
	if !ok {
		return
	}
	raw, exists := state.inputBuffers[index]
	if !exists {
		return
	}
	input := make(map[string]any)
	if raw != "" {
		var parsed map[string]any
		if json.Unmarshal([]byte(raw), &parsed) == nil && parsed != nil {
			input = parsed
		}
	}
	if block, ok := state.blocks[index]; ok {
		block["input"] = input
	}
}

func consumeOpenRouterDelta(choices []any, state *streamState, onText TextCallback) {
	choice, ok := choices[0].(map[string]any)
	if !ok {
		return
	}
	delta, ok := choice["delta"].(map[string]any)
	if !ok {
		return
	}
	if text, ok := delta["content"].(string); ok && text != "" {
		index, exists := firstTextBlock(state.blocks)
		if !exists {
			index = nextBlockIndex(state.blocks)
			state.blocks[index] = map[string]any{"type": "text", "text": ""}
		}
		current, _ := state.blocks[index]["text"].(string)
		state.blocks[index]["text"] = current + text
		if onText != nil {
			onText(text)
		}
	}
	toolCalls, ok := delta["tool_calls"].([]any)
	if !ok {
		return
	}
	for _, rawToolCall := range toolCalls {
		toolCall, ok := rawToolCall.(map[string]any)
		if !ok {
			continue
		}
		toolIndex, ok := streamIndex(toolCall["index"], len(state.openRouterToolBlocks))
		if !ok {
			continue
		}
		blockIndex, exists := state.openRouterToolBlocks[toolIndex]
		if !exists {
			blockIndex = nextBlockIndex(state.blocks)
			state.openRouterToolBlocks[toolIndex] = blockIndex
			state.blocks[blockIndex] = map[string]any{"type": "tool_use", "input": map[string]any{}}
		}
		function, ok := toolCall["function"].(map[string]any)
		if !ok {
			continue
		}
		block := state.blocks[blockIndex]
		if name, ok := function["name"].(string); ok && name != "" {
			block["name"] = name
		}
		if id, ok := toolCall["id"].(string); ok && id != "" {
			block["id"] = id
		}
		arguments, ok := function["arguments"].(string)
		if !ok || arguments == "" {
			continue
		}
		state.inputBuffers[toolIndex] += arguments
		var input map[string]any
		if json.Unmarshal([]byte(state.inputBuffers[toolIndex]), &input) == nil && input != nil {
			block["input"] = input
		}
	}
}

func streamIndex(value any, fallback int) (int, bool) {
	if value == nil {
		return fallback, true
	}
	switch index := value.(type) {
	case float64:
		return int(index), true
	case json.Number:
		parsed, err := strconv.Atoi(index.String())
		return parsed, err == nil
	case string:
		parsed, err := strconv.Atoi(index)
		return parsed, err == nil
	case int:
		return index, true
	default:
		return 0, false
	}
}

func nextBlockIndex(blocks map[int]map[string]any) int {
	next := 0
	for index := range blocks {
		if index >= next {
			next = index + 1
		}
	}
	return next
}

func firstTextBlock(blocks map[int]map[string]any) (int, bool) {
	indices := make([]int, 0, len(blocks))
	for index := range blocks {
		indices = append(indices, index)
	}
	slices.Sort(indices)
	for _, index := range indices {
		if blocks[index]["type"] == "text" {
			return index, true
		}
	}
	return 0, false
}

func validStreamBlocks(blocks map[int]map[string]any) []map[string]any {
	indices := make([]int, 0, len(blocks))
	for index := range blocks {
		indices = append(indices, index)
	}
	slices.Sort(indices)
	valid := make([]map[string]any, 0, len(indices))
	for _, index := range indices {
		block := blocks[index]
		switch block["type"] {
		case "text":
			if _, ok := block["text"].(string); ok {
				valid = append(valid, block)
			}
		case "tool_use":
			_, hasID := block["id"].(string)
			_, hasName := block["name"].(string)
			_, hasInput := block["input"].(map[string]any)
			if hasID && hasName && hasInput {
				valid = append(valid, block)
			}
		}
	}
	return valid
}

func raiseStreamError(raw any) error {
	errorType := "unknown_error"
	message := fmt.Sprint(raw)
	var code any
	if payload, ok := raw.(map[string]any); ok {
		if value := payload["type"]; value != nil {
			errorType = fmt.Sprint(value)
		} else if value := payload["code"]; value != nil {
			errorType = fmt.Sprint(value)
		}
		if value := payload["message"]; value != nil {
			message = fmt.Sprint(value)
		} else if value := payload["error"]; value != nil {
			message = fmt.Sprint(value)
		}
		code = payload["code"]
	}

	normalized := strings.ToLower(errorType + " " + message)
	retryable := retryableStreamCode(code)
	for _, marker := range []string{
		"overload", "rate_limit", "rate limit", "ratelimit", "timeout", "timed out",
		"temporar", "unavailable", "api_error", "api error",
	} {
		if strings.Contains(normalized, marker) {
			retryable = true
			break
		}
	}
	errorMessage := fmt.Sprintf("Streaming API error (%s): %s", errorType, message)
	if retryable {
		return NewRetryableError(errorMessage, ErrorType("provider_unavailable"), "", 0, false)
	}
	return errors.New(errorMessage)
}

func retryableStreamCode(value any) bool {
	code, ok := streamIndex(value, 0)
	return ok && value != nil && retryableHTTPStatus(code)
}

type sseTransportError struct {
	err error
}

func (e *sseTransportError) Error() string {
	return e.err.Error()
}

func (e *sseTransportError) Unwrap() error {
	return e.err
}

func iterateSSE(ctx context.Context, source io.Reader, consume func(string, string) error) error {
	reader := bufio.NewReaderSize(source, 64*1024)
	eventName := "message"
	dataLines := make([]string, 0)
	dispatch := func() error {
		currentEvent := eventName
		eventName = "message"
		if len(dataLines) == 0 {
			return nil
		}
		err := consume(currentEvent, strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		return err
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, readErr := readSSELine(reader)
		if len(line) > 0 {
			line = strings.TrimSuffix(line, "\n")
			line = strings.TrimSuffix(line, "\r")
			if line == "" {
				if err := dispatch(); err != nil {
					return err
				}
			} else if strings.HasPrefix(line, "event:") {
				eventName = strings.TrimSpace(line[len("event:"):])
			} else if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimLeft(line[len("data:"):], " \t"))
			}
		}
		if readErr == nil {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			return dispatch()
		}
		if errors.Is(readErr, errSSELineTooLong) {
			return readErr
		}
		return &sseTransportError{err: readErr}
	}
}

var errSSELineTooLong = errors.New("SSE line exceeds 16 MiB limit")

func readSSELine(reader *bufio.Reader) (string, error) {
	var line []byte
	for {
		fragment, err := reader.ReadSlice('\n')
		line = append(line, fragment...)
		if len(line) > maxSSELineBytes {
			return "", errSSELineTooLong
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return string(line), err
	}
}

// FallbackProvider 在主 provider 不可用时按顺序切换到备用 provider。
type FallbackProvider struct {
	providers []ModelProvider
	model     string

	mu    sync.Mutex
	usage UsageStats
}

// NewFallbackProvider 创建至少包含一个 provider 的 fallback 链。
func NewFallbackProvider(providers []ModelProvider) (*FallbackProvider, error) {
	if len(providers) == 0 {
		return nil, errors.New("at least one provider is required")
	}
	copyProviders := append([]ModelProvider(nil), providers...)
	models := make([]string, len(copyProviders))
	for index, provider := range copyProviders {
		if provider == nil {
			return nil, errors.New("fallback provider must not be nil")
		}
		models[index] = provider.ModelName()
	}
	return &FallbackProvider{providers: copyProviders, model: strings.Join(models, " -> ")}, nil
}

// ModelName 返回按尝试顺序连接的模型名。
func (p *FallbackProvider) ModelName() string {
	return p.model
}

// UsageStats 返回 fallback 成功响应的累计 usage。
func (p *FallbackProvider) UsageStats() UsageStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.usage
}

// Complete 仅在未输出任何流式文本时切换到下一个 provider。
func (p *FallbackProvider) Complete(
	ctx context.Context,
	messages []map[string]any,
	systemPrompt string,
	toolsSchema []map[string]any,
	onText TextCallback,
) (map[string]any, error) {
	var lastError error
	for _, provider := range p.providers {
		emitted := false
		forwardText := TextCallback(nil)
		if onText != nil {
			forwardText = func(text string) {
				emitted = true
				onText(text)
			}
		}
		result, err := provider.Complete(ctx, messages, systemPrompt, toolsSchema, forwardText)
		if err != nil {
			var retryable *RetryableError
			if !errors.As(err, &retryable) || emitted {
				return nil, err
			}
			lastError = err
			continue
		}
		p.mu.Lock()
		p.usage.add(result["usage"])
		p.mu.Unlock()
		return result, nil
	}
	return nil, lastError
}

// MakeDefaultProvider 在调用时读取环境变量并创建默认 provider。
func MakeDefaultProvider() (ModelProvider, error) {
	fileConfig, err := LoadLLMFileConfig()
	if err != nil {
		return nil, err
	}
	if fileConfig != nil {
		return providerFromFileConfig(*fileConfig)
	}
	timeout, err := apiTimeoutFromEnvironment()
	if err != nil {
		return nil, err
	}
	openRouterKey := os.Getenv("OPENROUTER_API_KEY")
	anthropicKey := os.Getenv("ANTHROPIC_API_KEY")
	providers := make([]ModelProvider, 0, 3)
	if openRouterKey != "" {
		providers = append(providers, NewMessagesAPIProvider(
			environmentDefault("OPENROUTER_API_URL", defaultOpenRouterEndpoint),
			openRouterKey,
			environmentModel("OPENROUTER_MODEL", defaultOpenRouterModel),
			timeout,
			true,
		))
	}
	if openAIKey := os.Getenv("OPENAI_API_KEY"); openAIKey != "" || os.Getenv("OPENAI_API_URL") != "" {
		providers = append(providers, NewOpenAIChatProvider(
			environmentDefault("OPENAI_API_URL", defaultOpenAIEndpoint),
			openAIKey,
			environmentModel("OPENAI_MODEL", defaultOpenAIModel),
			timeout,
		))
	}
	if anthropicKey != "" || len(providers) == 0 {
		providers = append(providers, NewMessagesAPIProvider(
			environmentDefault("ANTHROPIC_API_URL", defaultAnthropicEndpoint),
			anthropicKey,
			environmentModel("ANTHROPIC_MODEL", defaultAnthropicModel),
			timeout,
			false,
		))
	}
	if len(providers) == 1 {
		return providers[0], nil
	}
	return NewFallbackProvider(providers)
}

func apiTimeoutFromEnvironment() (time.Duration, error) {
	raw := environmentDefault("API_TIMEOUT", "120")
	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
		return 0, fmt.Errorf("invalid API_TIMEOUT %q", raw)
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

func environmentDefault(name, fallback string) string {
	if value, ok := os.LookupEnv(name); ok {
		return value
	}
	return fallback
}

func environmentModel(name, fallback string) string {
	if value, ok := os.LookupEnv(name); ok {
		return value
	}
	if value, ok := os.LookupEnv("MODEL"); ok {
		return value
	}
	return fallback
}
