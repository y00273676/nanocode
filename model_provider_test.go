package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMessagesAPIProviderAnthropicRequestAndUsage(t *testing.T) {
	var requestBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", request.Method)
		}
		if got := request.Header.Get("x-api-key"); got != "secret" {
			t.Errorf("x-api-key = %q, want secret", got)
		}
		if got := request.Header.Get("Authorization"); got != "" {
			t.Errorf("Authorization = %q, want empty", got)
		}
		if got := request.Header.Get("anthropic-version"); got != "2023-06-01" {
			t.Errorf("anthropic-version = %q", got)
		}
		if err := json.NewDecoder(request.Body).Decode(&requestBody); err != nil {
			t.Errorf("decoding request: %v", err)
		}
		writer.Header().Set("Content-Type", "application/json")
		fmt.Fprint(writer, `{"content":[{"type":"text","text":"done"}],"usage":{"input_tokens":2,"output_tokens":3}}`)
	}))
	defer server.Close()

	provider := NewMessagesAPIProvider(server.URL, "secret", "test-model", time.Second, false)
	result, err := provider.Complete(
		t.Context(),
		[]map[string]any{{"role": "user", "content": "hello"}},
		"system",
		[]map[string]any{{"name": "read"}},
		nil,
	)
	if err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	if result["content"] == nil {
		t.Fatal("Complete() omitted content")
	}
	if requestBody["model"] != "test-model" || requestBody["system"] != "system" {
		t.Fatalf("request = %#v", requestBody)
	}
	if requestBody["stream"] != false {
		t.Fatalf("stream = %#v, want false", requestBody["stream"])
	}
	toolChoice, ok := requestBody["tool_choice"].(map[string]any)
	if !ok || toolChoice["type"] != "auto" || toolChoice["disable_parallel_tool_use"] != false {
		t.Fatalf("tool_choice = %#v", requestBody["tool_choice"])
	}
	if usage := provider.UsageStats(); usage != (UsageStats{Requests: 1, InputTokens: 2, OutputTokens: 3}) {
		t.Fatalf("UsageStats() = %#v", usage)
	}
}

func TestMessagesAPIProviderOpenRouterSSEBeyondScannerLimit(t *testing.T) {
	largeText := strings.Repeat("x", 70*1024)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if got := request.Header.Get("Authorization"); got != "Bearer router-secret" {
			t.Errorf("Authorization = %q", got)
		}
		var payload map[string]any
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Errorf("decoding request: %v", err)
		}
		if _, exists := payload["tool_choice"]; exists {
			t.Errorf("OpenRouter payload has tool_choice: %#v", payload["tool_choice"])
		}
		if payload["stream"] != true {
			t.Errorf("stream = %#v, want true", payload["stream"])
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		encoder := json.NewEncoder(writer)
		fmt.Fprint(writer, "data: ")
		if err := encoder.Encode(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": largeText}}}}); err != nil {
			t.Errorf("encoding SSE: %v", err)
		}
		fmt.Fprint(writer, "\n")
		fmt.Fprint(writer, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call-0","function":{"name":"read","arguments":"{\"path\":"}}]}}]}`+"\n\n")
		fmt.Fprint(writer, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.txt\"}"}}]}}],"usage":{"prompt_tokens":4,"completion_tokens":5}}`+"\n\n")
		fmt.Fprint(writer, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n")
		fmt.Fprint(writer, "data: [DONE]\n\n")
	}))
	defer server.Close()

	provider := NewMessagesAPIProvider(server.URL, "router-secret", "router-model", time.Second, true)
	var streamed strings.Builder
	result, err := provider.Complete(t.Context(), nil, "system", nil, func(text string) {
		streamed.WriteString(text)
	})
	if err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	if streamed.String() != largeText {
		t.Fatalf("streamed length = %d, want %d", streamed.Len(), len(largeText))
	}
	blocks, ok := result["content"].([]map[string]any)
	if !ok || len(blocks) != 2 {
		t.Fatalf("content = %#v", result["content"])
	}
	if blocks[0]["text"] != largeText {
		t.Fatalf("text block length = %d", len(blocks[0]["text"].(string)))
	}
	input, _ := blocks[1]["input"].(map[string]any)
	if blocks[1]["id"] != "call-0" || blocks[1]["name"] != "read" || input["path"] != "a.txt" {
		t.Fatalf("tool block = %#v", blocks[1])
	}
	if result["stop_reason"] != "tool_calls" {
		t.Fatalf("stop_reason = %#v", result["stop_reason"])
	}
	if usage := provider.UsageStats(); usage.InputTokens != 4 || usage.OutputTokens != 5 {
		t.Fatalf("UsageStats() = %#v", usage)
	}
}

func TestMessagesAPIProviderTimeoutIsPerIdleRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		flusher := writer.(http.Flusher)
		for _, text := range []string{"a", "b", "c"} {
			fmt.Fprintf(writer, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", text)
			flusher.Flush()
			time.Sleep(40 * time.Millisecond)
		}
		fmt.Fprint(writer, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer server.Close()

	provider := NewMessagesAPIProvider(server.URL, "secret", "test", 75*time.Millisecond, false)
	var streamed strings.Builder
	if _, err := provider.Complete(t.Context(), nil, "", nil, func(text string) { streamed.WriteString(text) }); err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	if streamed.String() != "abc" {
		t.Fatalf("streamed = %q", streamed.String())
	}
}

func TestMessagesAPIProviderRetryAfterWithoutSleeping(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		attempts++
		attempt := attempts
		mu.Unlock()
		if attempt == 1 {
			writer.Header().Set("Retry-After", "7")
			http.Error(writer, "limited", http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(writer, `{"content":[],"usage":{}}`)
	}))
	defer server.Close()

	provider := NewMessagesAPIProvider(server.URL, "secret", "test", time.Second, false)
	var delays []time.Duration
	provider.RetryOptions = RetryOptions{
		MaxAttempts: 2,
		BaseDelay:   time.Second,
		Wait: func(_ context.Context, delay time.Duration) error {
			delays = append(delays, delay)
			return nil
		},
	}
	if _, err := provider.Complete(t.Context(), nil, "", nil, nil); err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	if len(delays) != 1 || delays[0] != 7*time.Second {
		t.Fatalf("retry delays = %v, want [7s]", delays)
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

func TestMessagesAPIProviderStatusAndStreamErrorClassification(t *testing.T) {
	tests := []struct {
		name          string
		status        int
		body          string
		contentType   string
		wantRetryable bool
	}{
		{name: "fatal HTTP", status: http.StatusBadRequest, body: "bad request"},
		{
			name: "retryable stream", status: http.StatusOK, contentType: "text/event-stream",
			body:          "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n",
			wantRetryable: true,
		},
		{
			name: "fatal stream", status: http.StatusOK, contentType: "text/event-stream",
			body: "data: {\"error\":{\"type\":\"invalid_request_error\",\"message\":\"bad request\"}}\n\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				if test.contentType != "" {
					writer.Header().Set("Content-Type", test.contentType)
				}
				writer.WriteHeader(test.status)
				fmt.Fprint(writer, test.body)
			}))
			defer server.Close()

			provider := NewMessagesAPIProvider(server.URL, "secret", "test", time.Second, false)
			provider.RetryOptions.MaxAttempts = 1
			onText := TextCallback(nil)
			if test.contentType != "" {
				onText = func(string) {}
			}
			_, err := provider.Complete(t.Context(), nil, "", nil, onText)
			if err == nil {
				t.Fatal("Complete() error = nil")
			}
			var retryable *RetryableError
			if got := errors.As(err, &retryable); got != test.wantRetryable {
				t.Fatalf("retryable = %t, want %t; error = %v", got, test.wantRetryable, err)
			}
			if !strings.Contains(err.Error(), "bad request") && !strings.Contains(err.Error(), "busy") {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

type scriptedProvider struct {
	model    string
	complete func(TextCallback) (map[string]any, error)
}

func (p *scriptedProvider) Complete(
	_ context.Context,
	_ []map[string]any,
	_ string,
	_ []map[string]any,
	onText TextCallback,
) (map[string]any, error) {
	return p.complete(onText)
}

func (p *scriptedProvider) ModelName() string {
	return p.model
}

func (*scriptedProvider) UsageStats() UsageStats {
	return UsageStats{}
}

func TestFallbackProviderDoesNotDuplicatePartialStream(t *testing.T) {
	primary := &scriptedProvider{model: "primary", complete: func(onText TextCallback) (map[string]any, error) {
		onText("partial")
		return nil, NewRetryableError("stream interrupted", ErrorTypeRetryable, "", 0, false)
	}}
	secondaryCalled := false
	secondary := &scriptedProvider{model: "secondary", complete: func(TextCallback) (map[string]any, error) {
		secondaryCalled = true
		return map[string]any{"content": []any{}}, nil
	}}
	provider, err := NewFallbackProvider([]ModelProvider{primary, secondary})
	if err != nil {
		t.Fatal(err)
	}

	var streamed []string
	_, err = provider.Complete(t.Context(), nil, "", nil, func(text string) {
		streamed = append(streamed, text)
	})
	var retryable *RetryableError
	if !errors.As(err, &retryable) {
		t.Fatalf("Complete() error = %v, want retryable", err)
	}
	if secondaryCalled {
		t.Fatal("secondary provider was called after partial output")
	}
	if len(streamed) != 1 || streamed[0] != "partial" {
		t.Fatalf("streamed = %v", streamed)
	}
}

func TestCircuitBreakerAndDefaultProvider(t *testing.T) {
	t.Run("circuit opens and recovers", func(t *testing.T) {
		now := time.Unix(100, 0)
		breaker := NewCircuitBreaker(1, time.Minute)
		breaker.now = func() time.Time { return now }
		breaker.RecordFailure()
		var retryable *RetryableError
		if err := breaker.BeforeRequest(); !errors.As(err, &retryable) || retryable.RetryAfter != time.Minute {
			t.Fatalf("BeforeRequest() error = %#v", err)
		}
		now = now.Add(time.Minute)
		if err := breaker.BeforeRequest(); err != nil {
			t.Fatalf("BeforeRequest() after cooldown = %v", err)
		}
		if breaker.Failures() != 0 || !breaker.OpenedAt().IsZero() {
			t.Fatalf("breaker did not reset: failures=%d opened=%v", breaker.Failures(), breaker.OpenedAt())
		}
	})

	t.Run("OpenRouter precedes Anthropic", func(t *testing.T) {
		t.Setenv("NANOCODE_CONFIG_FILE", "")
		t.Setenv("OPENROUTER_API_KEY", "router")
		t.Setenv("ANTHROPIC_API_KEY", "anthropic")
		t.Setenv("OPENROUTER_MODEL", "router-model")
		t.Setenv("ANTHROPIC_MODEL", "anthropic-model")
		t.Setenv("API_TIMEOUT", "1.5")
		provider, err := MakeDefaultProvider()
		if err != nil {
			t.Fatal(err)
		}
		fallback, ok := provider.(*FallbackProvider)
		if !ok {
			t.Fatalf("provider = %T, want *FallbackProvider", provider)
		}
		if fallback.ModelName() != "router-model -> anthropic-model" {
			t.Fatalf("ModelName() = %q", fallback.ModelName())
		}
		first := fallback.providers[0].(*MessagesAPIProvider)
		if !first.OpenRouter || first.Timeout != 1500*time.Millisecond || first.Client.Timeout != 0 {
			t.Fatalf("OpenRouter provider = %#v", first)
		}
	})
}
