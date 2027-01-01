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
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

type wireClientConfig struct {
	baseURL               string
	modelProviderConfigID string
	capabilities          model.Capabilities
	auth                  route.Auth
	httpClient            *http.Client
	idleTimeout           time.Duration
}

type wireClient struct {
	name, field string
	client      model.Client
}

func adapterWireClients(config wireClientConfig) []wireClient {
	if config.baseURL == "" {
		config.baseURL = "https://example.test"
	}
	defaultRoute := wireRoute{"", config.baseURL, "test-model", modelprotocol.APIVariantDefault}
	return []wireClient{
		config.chat(defaultRoute), config.responses(defaultRoute), config.messages(defaultRoute),
		config.interactions(defaultRoute),
	}
}

type wireRoute struct {
	name          string
	baseURL, slug string
	variant       modelprotocol.APIVariant
}

func budgetWireClients(config wireClientConfig) []wireClient {
	const mantle = "https://bedrock-mantle.us-west-2.api.aws"
	openAI := wireRoute{"native/", "", "gpt-5.6-luna", modelprotocol.APIVariantDefault}
	claude := wireRoute{"native/", "", "claude-sonnet-5", modelprotocol.APIVariantDefault}
	bedrock := wireRoute{"bedrock/", mantle + "/v1", "openai.gpt-oss-20b", modelprotocol.APIVariantBedrock}
	bedrockClaude := wireRoute{
		"bedrock/", mantle + "/anthropic/v1", "anthropic.claude-haiku-4-5", modelprotocol.APIVariantBedrock,
	}
	router := wireRoute{
		"openrouter/", "https://openrouter.ai/api/v1", "anthropic/claude-sonnet-5", modelprotocol.APIVariantOpenRouter,
	}
	gemini := wireRoute{"native/", "", "gemini-4-hydrogen", modelprotocol.APIVariantDefault}
	compatible := wireRoute{"compatible/", "https://example.test/v1", "test-model", modelprotocol.APIVariantDefault}
	return []wireClient{
		config.chat(compatible), config.responses(compatible), config.messages(compatible),
		config.chat(openAI), config.responses(openAI), config.messages(claude),
		config.chat(bedrock), config.responses(bedrock), config.messages(bedrockClaude),
		config.chat(router), config.interactions(gemini),
	}
}

func (c wireClientConfig) chat(r wireRoute) wireClient {
	return wireClient{r.name + "chat", "max_completion_tokens", openaichatcompletions.Client{
		ModelProviderConfigID: c.modelProviderConfigID, ModelCapabilities: c.capabilities,
		BaseURL: r.baseURL, ProviderModelSlug: r.slug, APIVariant: r.variant, EndpointPath: "/chat/completions",
		Auth: c.auth, HTTPClient: c.httpClient, IdleTimeout: c.idleTimeout,
	}}
}

func (c wireClientConfig) responses(r wireRoute) wireClient {
	return wireClient{r.name + "responses", "max_output_tokens", openairesponses.Client{
		ModelProviderConfigID: c.modelProviderConfigID, ModelCapabilities: c.capabilities,
		BaseURL: r.baseURL, ProviderModelSlug: r.slug, APIVariant: r.variant, EndpointPath: "/responses",
		Auth: c.auth, HTTPClient: c.httpClient, IdleTimeout: c.idleTimeout,
	}}
}

func (c wireClientConfig) messages(r wireRoute) wireClient {
	return wireClient{r.name + "anthropic", "max_tokens", anthropicmessages.Client{
		ModelProviderConfigID: c.modelProviderConfigID, ModelCapabilities: c.capabilities,
		BaseURL: r.baseURL, ProviderModelSlug: r.slug, APIVariant: r.variant, EndpointPath: "/messages",
		Auth: c.auth, HTTPClient: c.httpClient, IdleTimeout: c.idleTimeout,
	}}
}

func (c wireClientConfig) interactions(r wireRoute) wireClient {
	return wireClient{r.name + "gemini", "generation_config.max_output_tokens", geminiinteractions.Client{
		ModelProviderConfigID: c.modelProviderConfigID, ModelCapabilities: c.capabilities,
		BaseURL: r.baseURL, ProviderModelSlug: r.slug, APIVariant: r.variant, EndpointPath: "/interactions",
		Auth: c.auth, HTTPClient: c.httpClient, IdleTimeout: c.idleTimeout,
	}}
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
