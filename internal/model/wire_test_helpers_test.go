package model_test

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/anthropicmessages"
	"github.com/omnara-ai/omnara/internal/model/geminiinteractions"
	"github.com/omnara-ai/omnara/internal/model/openaichatcompletions"
	"github.com/omnara-ai/omnara/internal/model/openairesponses"
)

type wireClientConfig struct {
	baseURL               string
	modelProviderConfigID string
	capabilities          model.Capabilities
	httpClient            *http.Client
	idleTimeout           time.Duration
}

func adapterWireClients(config wireClientConfig) []struct {
	name, field string
	client      model.Client
} {
	baseURL := config.baseURL
	if baseURL == "" {
		baseURL = "https://example.test"
	}
	return []struct {
		name, field string
		client      model.Client
	}{
		{
			"chat",
			"max_completion_tokens",
			openaichatcompletions.Client{
				ModelProviderConfigID: config.modelProviderConfigID,
				EndpointPath:          "/chat/completions",
				ProviderModelSlug:     "test-model",
				ModelCapabilities:     config.capabilities,
				BaseURL:               baseURL,
				HTTPClient:            config.httpClient,
				IdleTimeout:           config.idleTimeout,
			},
		},
		{
			"responses",
			"max_output_tokens",
			openairesponses.Client{
				ModelProviderConfigID: config.modelProviderConfigID,
				EndpointPath:          "/responses",
				ProviderModelSlug:     "test-model",
				ModelCapabilities:     config.capabilities,
				BaseURL:               baseURL,
				HTTPClient:            config.httpClient,
				IdleTimeout:           config.idleTimeout,
			},
		},
		{
			"anthropic",
			"max_tokens",
			anthropicmessages.Client{
				ModelProviderConfigID: config.modelProviderConfigID,
				EndpointPath:          "/messages",
				ProviderModelSlug:     "test-model",
				ModelCapabilities:     config.capabilities,
				BaseURL:               baseURL,
				HTTPClient:            config.httpClient,
				IdleTimeout:           config.idleTimeout,
			},
		},
		{
			"gemini",
			"generation_config.max_output_tokens",
			geminiinteractions.Client{
				ModelProviderConfigID: config.modelProviderConfigID,
				EndpointPath:          "/interactions",
				ProviderModelSlug:     "test-model",
				ModelCapabilities:     config.capabilities,
				BaseURL:               baseURL,
				HTTPClient:            config.httpClient,
				IdleTimeout:           config.idleTimeout,
			},
		},
	}
}

func wireMaxOutputTokens(body json.RawMessage, field string) (int, bool, error) {
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(body, &wire); err != nil {
		return 0, false, err
	}
	if field == "generation_config.max_output_tokens" {
		rawCfg, ok := wire["generation_config"]
		if !ok {
			return 0, false, nil
		}
		var cfg map[string]json.RawMessage
		if err := json.Unmarshal(rawCfg, &cfg); err != nil {
			return 0, false, err
		}
		rawVal, ok := cfg["max_output_tokens"]
		if !ok {
			return 0, false, nil
		}
		var value int
		if err := json.Unmarshal(rawVal, &value); err != nil {
			return 0, false, err
		}
		return value, true, nil
	}
	rawVal, ok := wire[field]
	if !ok {
		return 0, false, nil
	}
	var value int
	if err := json.Unmarshal(rawVal, &value); err != nil {
		return 0, false, err
	}
	return value, true, nil
}
