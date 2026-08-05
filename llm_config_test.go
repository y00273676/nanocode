package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMakeDefaultProviderUsesLiteLLMFileConfig(t *testing.T) {
	clearTestEnvironment(t, "OPENAI_API_URL", "OPENAI_API_KEY", "OPENAI_MODEL", "MODEL", "API_TIMEOUT")
	path := filepath.Join(t.TempDir(), "config.json")
	if err := SafeWrite(path, `{
  "llm": {
    "provider": "openai",
    "api_url": "http://127.0.0.1:4000/v1/chat/completions",
    "api_key": "sk-litellm",
    "model": "coding-model",
    "timeout_seconds": 45
  }
}`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NANOCODE_CONFIG_FILE", path)

	provider, err := MakeDefaultProvider()
	if err != nil {
		t.Fatalf("MakeDefaultProvider() error = %v", err)
	}
	openAI, ok := provider.(*OpenAIChatProvider)
	if !ok {
		t.Fatalf("provider = %T, want *OpenAIChatProvider", provider)
	}
	if openAI.Endpoint != "http://127.0.0.1:4000/v1/chat/completions" || openAI.APIKey != "sk-litellm" {
		t.Fatalf("OpenAI config = %#v", openAI)
	}
	if openAI.Model != "coding-model" || openAI.Timeout != 45*time.Second {
		t.Fatalf("model/timeout = %q/%s", openAI.Model, openAI.Timeout)
	}
}

func TestLLMFileConfigEnvironmentOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := SafeWrite(path, `{"llm":{"provider":"openai","api_url":"http://file.test/v1/chat/completions","model":"file-model"}}`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NANOCODE_CONFIG_FILE", path)
	t.Setenv("OPENAI_API_URL", "http://env.test/v1/chat/completions")
	t.Setenv("OPENAI_MODEL", "env-model")

	provider, err := MakeDefaultProvider()
	if err != nil {
		t.Fatalf("MakeDefaultProvider() error = %v", err)
	}
	openAI := provider.(*OpenAIChatProvider)
	if openAI.Endpoint != "http://env.test/v1/chat/completions" || openAI.Model != "env-model" {
		t.Fatalf("environment override = %q/%q", openAI.Endpoint, openAI.Model)
	}
}

func TestLoadLLMFileConfigRejectsInvalidProvider(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := SafeWrite(path, `{"llm":{"provider":"litellm","api_url":"http://localhost:4000"}}`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NANOCODE_CONFIG_FILE", path)

	_, err := LoadLLMFileConfig()
	if err == nil || !strings.Contains(err.Error(), "llm.provider must be one of") {
		t.Fatalf("LoadLLMFileConfig() error = %v", err)
	}
}

func TestLLMConfigurationStatusIncludesFileProvider(t *testing.T) {
	clearTestEnvironment(t, "OPENROUTER_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY")
	path := filepath.Join(t.TempDir(), "config.json")
	if err := SafeWrite(path, `{"llm":{"provider":"openai","api_url":"http://localhost:4000/v1/chat/completions","model":"test"}}`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NANOCODE_CONFIG_FILE", path)

	keys, available, err := llmConfigurationStatus()
	if err != nil {
		t.Fatal(err)
	}
	if len(available) != 1 || available[0] != "openai" || keys["openai"]["present"] {
		t.Fatalf("status = keys %#v, available %#v", keys, available)
	}
}

func clearTestEnvironment(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range names {
		value, present := os.LookupEnv(name)
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
		name, value, present := name, value, present
		t.Cleanup(func() {
			if present {
				_ = os.Setenv(name, value)
				return
			}
			_ = os.Unsetenv(name)
		})
	}
}
