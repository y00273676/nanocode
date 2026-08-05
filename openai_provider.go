package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// OpenAI Chat Completions 兼容端点与默认模型。Ollama / LiteLLM 通过 OPENAI_API_URL 覆盖。
const (
	defaultOpenAIEndpoint = "https://api.openai.com/v1/chat/completions"
	defaultOpenAIModel    = "gpt-4o"
)

// OpenAIChatProvider 把 Anthropic 风格的消息与工具调用翻译成 OpenAI Chat Completions
// 格式发出，再把响应翻回 Anthropic content block，使 agent loop 无需感知格式差异。
type OpenAIChatProvider struct {
	Endpoint       string
	APIKey         string
	Model          string
	Timeout        time.Duration
	Client         *http.Client
	RetryOptions   RetryOptions
	CircuitBreaker *CircuitBreaker
	retryObserver  RetryObserver
	mu             sync.Mutex
	usage          UsageStats
}

// NewOpenAIChatProvider 构造一个 OpenAI 兼容 provider；APIKey 为空时不带 Authorization 头（Ollama 场景）。
func NewOpenAIChatProvider(endpoint, apiKey, model string, timeout time.Duration) *OpenAIChatProvider {
	if timeout <= 0 {
		timeout = defaultAPITimeout
	}
	return &OpenAIChatProvider{
		Endpoint:       endpoint,
		APIKey:         apiKey,
		Model:          model,
		Timeout:        timeout,
		Client:         newIdleTimeoutHTTPClient(timeout),
		CircuitBreaker: NewCircuitBreaker(defaultCircuitThreshold, defaultCircuitCooldown),
	}
}

func (p *OpenAIChatProvider) ModelName() string { return p.Model }

func (p *OpenAIChatProvider) UsageStats() UsageStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.usage
}

func (p *OpenAIChatProvider) SetRetryObserver(observer RetryObserver) {
	p.mu.Lock()
	p.retryObserver = observer
	p.mu.Unlock()
}

// Complete 执行一次包含内部 HTTP 重试与熔断的 Chat Completions 请求。
func (p *OpenAIChatProvider) Complete(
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

func (p *OpenAIChatProvider) complete(
	ctx context.Context,
	messages []map[string]any,
	systemPrompt string,
	toolsSchema []map[string]any,
	onText TextCallback,
) (map[string]any, error) {
	payload := map[string]any{
		"model":      p.Model,
		"max_tokens": defaultMaxTokens,
		"messages":   anthropicToOpenAIMessages(messages, systemPrompt),
		"stream":     onText != nil,
	}
	if tools := anthropicToOpenAITools(toolsSchema); tools != nil {
		payload["tools"] = tools
		payload["tool_choice"] = "auto"
	}
	if onText != nil {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	response, err := RetryWithBackoff(ctx, func() (*http.Response, error) {
		return p.open(ctx, payload)
	}, p.retryOptions())
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if onText != nil {
		return p.consumeOpenAIStream(ctx, response.Body, onText)
	}
	raw, err := readJSONResponse(response.Body)
	if err != nil {
		return nil, err
	}
	return openAIResponseToAnthropic(raw, p.Model), nil
}

func (p *OpenAIChatProvider) breaker() *CircuitBreaker {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.CircuitBreaker == nil {
		p.CircuitBreaker = NewCircuitBreaker(defaultCircuitThreshold, defaultCircuitCooldown)
	}
	return p.CircuitBreaker
}

func (p *OpenAIChatProvider) retryOptions() RetryOptions {
	p.mu.Lock()
	defer p.mu.Unlock()
	options := p.RetryOptions
	if p.retryObserver != nil {
		options.OnRetry = p.retryObserver
	}
	return options
}

func (p *OpenAIChatProvider) httpClient() *http.Client {
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = defaultAPITimeout
	}
	if p.Client == nil {
		return newIdleTimeoutHTTPClient(timeout)
	}
	return p.Client
}

func (p *OpenAIChatProvider) open(ctx context.Context, payload map[string]any) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encoding OpenAI request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("creating OpenAI request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	if p.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+p.APIKey)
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
			errorType, "", retryAfter, hasRetryAfter,
		)
	}
	errorBody, readErr := io.ReadAll(response.Body)
	response.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("reading HTTP %d error response: %w", response.StatusCode, readErr)
	}
	return nil, fmt.Errorf("HTTP %d: %s", response.StatusCode, string(errorBody))
}

// consumeOpenAIStream 复用 consumeOpenRouterDelta 解析 OpenAI 风格 SSE，最终输出与
// 非流式响应结构相同的 map（content/usage/stop_reason/model）。
func (p *OpenAIChatProvider) consumeOpenAIStream(ctx context.Context, reader io.Reader, onText TextCallback) (map[string]any, error) {
	state := newStreamState()
	err := iterateSSE(ctx, reader, func(_, data string) error {
		if data == "[DONE]" {
			return nil
		}
		var payload map[string]any
		if e := json.Unmarshal([]byte(data), &payload); e != nil || payload == nil {
			return nil
		}
		mergeUsage(state.usage, payload["usage"])
		if choices, ok := payload["choices"].([]any); ok && len(choices) > 0 {
			consumeOpenRouterDelta(choices, state, onText)
			if choice, ok := choices[0].(map[string]any); ok {
				if finishReason, ok := choice["finish_reason"].(string); ok && finishReason != "" {
					state.stopReason = stopReasonFromOpenAI(finishReason)
				}
			}
		}
		return nil
	})
	if err != nil {
		var transportError *sseTransportError
		if errors.As(err, &transportError) {
			if contextError := ctx.Err(); contextError != nil {
				return nil, contextError
			}
			return nil, NewRetryableError(
				fmt.Sprintf("reading provider stream: %v", transportError.err),
				ErrorType("provider_unavailable"), "", 0, false,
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

// anthropicToOpenAIMessages 将 Anthropic 消息序列翻译成 OpenAI Chat Completions 消息序列。
func anthropicToOpenAIMessages(messages []map[string]any, systemPrompt string) []map[string]any {
	result := make([]map[string]any, 0, len(messages)+1)
	if strings.TrimSpace(systemPrompt) != "" {
		result = append(result, map[string]any{"role": "system", "content": systemPrompt})
	}
	for _, message := range messages {
		switch role, _ := message["role"].(string); role {
		case "user":
			if text, ok := message["content"].(string); ok {
				result = append(result, map[string]any{"role": "user", "content": text})
				continue
			}
			var userText strings.Builder
			for _, raw := range anySlice(message["content"]) {
				block, _ := raw.(map[string]any)
				if block == nil {
					continue
				}
				switch block["type"] {
				case "tool_result":
					result = append(result, map[string]any{
						"role":         "tool",
						"tool_call_id": block["tool_use_id"],
						"content":      stringifyToolResult(block["content"]),
					})
				case "text":
					if t, ok := block["text"].(string); ok {
						userText.WriteString(t)
					}
				}
			}
			if userText.Len() > 0 {
				result = append(result, map[string]any{"role": "user", "content": userText.String()})
			}
		case "assistant":
			var asstText strings.Builder
			var toolCalls []map[string]any
			for _, raw := range anySlice(message["content"]) {
				block, _ := raw.(map[string]any)
				if block == nil {
					continue
				}
				switch block["type"] {
				case "text":
					if t, ok := block["text"].(string); ok {
						asstText.WriteString(t)
					}
				case "tool_use":
					encoded, _ := json.Marshal(block["input"])
					toolCalls = append(toolCalls, map[string]any{
						"id":   block["id"],
						"type": "function",
						"function": map[string]any{
							"name":      block["name"],
							"arguments": string(encoded),
						},
					})
				}
			}
			msg := map[string]any{"role": "assistant"}
			if asstText.Len() > 0 {
				msg["content"] = asstText.String()
			}
			if len(toolCalls) > 0 {
				msg["tool_calls"] = toolCalls
			}
			if _, ok := msg["content"]; !ok && len(toolCalls) == 0 {
				msg["content"] = ""
			}
			result = append(result, msg)
		default:
			if text, ok := message["content"].(string); ok {
				result = append(result, map[string]any{"role": role, "content": text})
			}
		}
	}
	return result
}

// stringifyToolResult 把 tool_result 的 content（字符串或 content block 列表）压成单字符串。
func stringifyToolResult(content any) string {
	if text, ok := content.(string); ok {
		return text
	}
	var b strings.Builder
	for _, raw := range anySlice(content) {
		if block, ok := raw.(map[string]any); ok {
			if t, ok := block["text"].(string); ok {
				b.WriteString(t)
			}
		}
	}
	return b.String()
}

// anthropicToOpenAITools 将 Anthropic tools schema 翻译成 OpenAI function-calling 格式；空集返回 nil。
func anthropicToOpenAITools(tools []map[string]any) []map[string]any {
	if len(tools) == 0 {
		return nil
	}
	result := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		name, _ := tool["name"].(string)
		if name == "" {
			continue
		}
		function := map[string]any{"name": name, "parameters": tool["input_schema"]}
		if desc, ok := tool["description"].(string); ok && desc != "" {
			function["description"] = desc
		}
		result = append(result, map[string]any{"type": "function", "function": function})
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// stopReasonFromOpenAI 把 OpenAI finish_reason 映射成 Anthropic stop_reason。
func stopReasonFromOpenAI(finishReason string) string {
	switch finishReason {
	case "stop":
		return "end_turn"
	case "tool_calls", "function_call":
		return "tool_use"
	case "length":
		return "max_tokens"
	default:
		return finishReason
	}
}

// openAIResponseToAnthropic 把非流式 OpenAI 响应翻回 Anthropic content block 结构。
func openAIResponseToAnthropic(response map[string]any, model string) map[string]any {
	content := []any{}
	stopReason := ""
	if choices, ok := response["choices"].([]any); ok && len(choices) > 0 {
		if choice, ok := choices[0].(map[string]any); ok {
			if message, ok := choice["message"].(map[string]any); ok {
				if text, ok := message["content"].(string); ok && text != "" {
					content = append(content, map[string]any{"type": "text", "text": text})
				}
				content = append(content, openAIToolCallsToBlocks(message["tool_calls"])...)
			}
			if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
				stopReason = stopReasonFromOpenAI(fr)
			}
		}
	}
	return map[string]any{
		"content":     content,
		"usage":       response["usage"],
		"stop_reason": stopReason,
		"model":       model,
	}
}

// openAIToolCallsToBlocks 把 OpenAI tool_calls 翻译成 Anthropic tool_use content block。
func openAIToolCallsToBlocks(raw any) []any {
	calls, ok := raw.([]any)
	if !ok {
		return nil
	}
	blocks := make([]any, 0, len(calls))
	for _, c := range calls {
		call, ok := c.(map[string]any)
		if !ok {
			continue
		}
		function, _ := call["function"].(map[string]any)
		name, _ := function["name"].(string)
		arguments, _ := function["arguments"].(string)
		input := map[string]any{}
		if arguments != "" {
			_ = json.Unmarshal([]byte(arguments), &input)
		}
		blocks = append(blocks, map[string]any{
			"type":  "tool_use",
			"id":    call["id"],
			"name":  name,
			"input": input,
		})
	}
	return blocks
}
