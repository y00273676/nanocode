package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"strings"
	"time"
)

const defaultNanocodeConfigPath = "~/.nanocode/config.json"

// LLMFileConfig 描述用户级配置文件中的单一模型接入。
type LLMFileConfig struct {
	Provider       string  `json:"provider"`
	APIURL         string  `json:"api_url"`
	APIKey         string  `json:"api_key"`
	Model          string  `json:"model"`
	TimeoutSeconds float64 `json:"timeout_seconds"`
}

type nanocodeFileConfig struct {
	LLM *LLMFileConfig `json:"llm"`
}

// LoadLLMFileConfig 从用户级 nanocode 配置读取可选 LLM 配置。
func LoadLLMFileConfig() (*LLMFileConfig, error) {
	path := defaultNanocodeConfigPath
	if configuredPath, configured := os.LookupEnv("NANOCODE_CONFIG_FILE"); configured {
		if strings.TrimSpace(configuredPath) == "" {
			return nil, nil
		}
		path = configuredPath
	}
	path = ExpandPath(path)
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("checking nanocode config %s: %w", path, err)
	}
	content, err := SafeRead(path)
	if err != nil {
		return nil, fmt.Errorf("reading nanocode config %s: %w", path, err)
	}
	var config nanocodeFileConfig
	if err := json.Unmarshal([]byte(content), &config); err != nil {
		return nil, fmt.Errorf("decoding nanocode config %s: %w", path, err)
	}
	if config.LLM == nil {
		return nil, nil
	}
	config.LLM.Provider = strings.ToLower(strings.TrimSpace(config.LLM.Provider))
	if err := validateLLMFileConfig(*config.LLM); err != nil {
		return nil, fmt.Errorf("invalid nanocode config %s: %w", path, err)
	}
	copyConfig := *config.LLM
	return &copyConfig, nil
}

func validateLLMFileConfig(config LLMFileConfig) error {
	switch config.Provider {
	case "openai":
		if config.APIKey == "" && config.APIURL == "" {
			return errors.New("llm.api_key or llm.api_url is required for provider openai")
		}
	case "openrouter", "anthropic":
		if config.APIKey == "" {
			return fmt.Errorf("llm.api_key is required for provider %s", config.Provider)
		}
	default:
		return fmt.Errorf("llm.provider must be one of openai, openrouter, anthropic, got %q", config.Provider)
	}
	maxTimeoutSeconds := float64(math.MaxInt64) / float64(time.Second)
	if config.TimeoutSeconds < 0 || config.TimeoutSeconds > maxTimeoutSeconds {
		return errors.New("llm.timeout_seconds must be non-negative and fit in a time.Duration")
	}
	return nil
}

func providerFromFileConfig(config LLMFileConfig) (ModelProvider, error) {
	timeout, err := configuredAPITimeout(config.TimeoutSeconds)
	if err != nil {
		return nil, err
	}
	switch config.Provider {
	case "openai":
		return NewOpenAIChatProvider(
			environmentOrConfig("OPENAI_API_URL", config.APIURL, defaultOpenAIEndpoint),
			environmentOrConfig("OPENAI_API_KEY", config.APIKey, ""),
			environmentModelOrConfig("OPENAI_MODEL", config.Model, defaultOpenAIModel),
			timeout,
		), nil
	case "openrouter":
		return NewMessagesAPIProvider(
			environmentOrConfig("OPENROUTER_API_URL", config.APIURL, defaultOpenRouterEndpoint),
			environmentOrConfig("OPENROUTER_API_KEY", config.APIKey, ""),
			environmentModelOrConfig("OPENROUTER_MODEL", config.Model, defaultOpenRouterModel),
			timeout,
			true,
		), nil
	case "anthropic":
		return NewMessagesAPIProvider(
			environmentOrConfig("ANTHROPIC_API_URL", config.APIURL, defaultAnthropicEndpoint),
			environmentOrConfig("ANTHROPIC_API_KEY", config.APIKey, ""),
			environmentModelOrConfig("ANTHROPIC_MODEL", config.Model, defaultAnthropicModel),
			timeout,
			false,
		), nil
	default:
		return nil, fmt.Errorf("unsupported LLM provider %q", config.Provider)
	}
}

func configuredAPITimeout(configuredSeconds float64) (time.Duration, error) {
	if _, configured := os.LookupEnv("API_TIMEOUT"); configured {
		return apiTimeoutFromEnvironment()
	}
	if configuredSeconds > 0 {
		return time.Duration(configuredSeconds * float64(time.Second)), nil
	}
	return defaultAPITimeout, nil
}

func environmentOrConfig(name, configured, fallback string) string {
	if value, ok := os.LookupEnv(name); ok {
		return value
	}
	if configured != "" {
		return configured
	}
	return fallback
}

func environmentModelOrConfig(name, configured, fallback string) string {
	if value, ok := os.LookupEnv(name); ok {
		return value
	}
	if value, ok := os.LookupEnv("MODEL"); ok {
		return value
	}
	if configured != "" {
		return configured
	}
	return fallback
}

func llmConfigurationStatus() (map[string]map[string]bool, []string, error) {
	keys := map[string]map[string]bool{
		"openrouter": {"present": os.Getenv("OPENROUTER_API_KEY") != ""},
		"openai":     {"present": os.Getenv("OPENAI_API_KEY") != ""},
		"anthropic":  {"present": os.Getenv("ANTHROPIC_API_KEY") != ""},
	}
	fileConfig, err := LoadLLMFileConfig()
	if err != nil {
		return keys, nil, err
	}
	if fileConfig != nil {
		keyName := map[string]string{
			"openrouter": "OPENROUTER_API_KEY",
			"openai":     "OPENAI_API_KEY",
			"anthropic":  "ANTHROPIC_API_KEY",
		}[fileConfig.Provider]
		effectiveKey := environmentOrConfig(keyName, fileConfig.APIKey, "")
		keys[fileConfig.Provider]["present"] = effectiveKey != ""
		return keys, []string{fileConfig.Provider}, nil
	}

	available := make([]string, 0, 3)
	if keys["openrouter"]["present"] {
		available = append(available, "openrouter")
	}
	if keys["openai"]["present"] || os.Getenv("OPENAI_API_URL") != "" {
		available = append(available, "openai")
	}
	if keys["anthropic"]["present"] {
		available = append(available, "anthropic")
	}
	return keys, available, nil
}
