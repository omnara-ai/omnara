package modelprovider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/stretchr/testify/require"
)

var discoverWithLoopback = NewDiscoverer(nil, true, nil)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func discoveryProviderConfig(
	baseURL string,
	apiFormat modelprotocol.APIFormat,
	authKind, authOptions string,
) modelstore.ModelProviderConfigRecord {
	return modelstore.ModelProviderConfigRecord{
		APIFormat:   apiFormat,
		BaseURL:     baseURL,
		AuthKind:    authKind,
		AuthOptions: []byte(authOptions),
	}
}

func TestDiscoveryRejectsOversizedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", discoveryMaxResponseSize+1)))
	}))
	defer server.Close()

	_, err := getDiscoveryEndpoint(context.Background(), server.Client(), server.URL, "/models", "models endpoint",
		route.Headers{}, discoveryMaxResponseSize)
	require.Error(t, err, "discovery error")
	require.Contains(t, err.Error(), "response exceeds the byte limit", "discovery error")
}

func TestDiscoverModelsOpenAIBearer(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-good" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[
			{"id":"gpt-a","created":100},
			{"id":"gpt-b","created":300},
			{"id":"gpt-c","created":200},
			{"id":""},
			{"id":"whisper-1","created":900},
			{"id":"text-embedding-3-large","created":900},
			{"id":"gpt-4o-mini-tts","created":900},
			{"id":"gpt-4o-realtime-preview","created":900},
			{"id":"dall-e-3","created":900},
			{"id":"gpt-3.5-turbo-instruct","created":900}
		]}`))
	}))
	t.Cleanup(server.Close)

	config := discoveryProviderConfig(server.URL+"/v1", modelprotocol.APIFormatOpenAIResponses,
		modelstore.ModelProviderAuthKindBearerToken, `{}`)
	models, err := discoverWithLoopback(context.Background(), config, "sk-good", nil)
	require.NoError(t, err, "DiscoverModels")
	if len(models) != 3 || models[0].Slug != "gpt-b" || models[1].Slug != "gpt-c" || models[2].Slug != "gpt-a" {
		t.Fatalf("unexpected models: %+v", models)
	}

	_, err = discoverWithLoopback(context.Background(), config, "sk-bad", nil)
	if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "invalid api key") {
		t.Fatalf("expected 401 error with provider message, got %v", err)
	}
}

func TestDiscoverModelsSendsProviderHeadersWithoutOverridingAuth(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Gateway-Key") != "gw-secret" || r.Header.Get("Authorization") != "Bearer sk-good" {
			t.Errorf("discovery headers = %v", r.Header)
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-a","created":100}]}`))
	}))
	t.Cleanup(server.Close)

	config := discoveryProviderConfig(server.URL+"/v1", modelprotocol.APIFormatOpenAIResponses,
		modelstore.ModelProviderAuthKindBearerToken, `{}`)
	headers := map[string]string{"X-Gateway-Key": "gw-secret", "Authorization": "Bearer custom"}
	_, err := discoverWithLoopback(context.Background(), config, "sk-good", headers)
	require.NoError(t, err, "DiscoverModels")
}

func TestBedrockCatalogRoutes(t *testing.T) {
	t.Parallel()
	const runtime = "https://bedrock-runtime.us-west-2.amazonaws.com"
	const mantle = "https://bedrock-mantle.us-west-2.api.aws"
	const gateway = runtime + "/gateway/gw_example"
	const responses = modelprotocol.APIFormatOpenAIResponses
	const chat = modelprotocol.APIFormatOpenAIChatCompletions
	const messages = modelprotocol.APIFormatAnthropicMessages
	for _, tc := range []struct {
		base, path string
		format     modelprotocol.APIFormat
		want       string
	}{
		{runtime + "/openai/v1", "/responses", responses, ""},
		{mantle + "/v1", "/chat/completions", chat, mantle + "/v1/models"},
		{mantle + "/openai/v1", "/responses", responses, mantle + "/v1/models"},
		{mantle + "/anthropic/v1", "/messages", messages, mantle + "/v1/models"},
		{mantle, "/openai/v1/chat/completions", chat, mantle + "/v1/models"},
		{gateway + "/openai/v1", "/responses", responses, gateway + "/openai/v1/models"},
		{runtime, "/gateway/gw_example/openai/v1/responses", responses, gateway + "/openai/v1/models"},
		{gateway, "/openai/v1/chat/completions", chat, gateway + "/openai/v1/models"},
		{gateway + "/anthropic", "/v1/messages", messages, gateway + "/anthropic/v1/models"},
		{"https://proxy.example.com/openai/v1", "/responses", responses, "https://proxy.example.com/openai/v1/models"},
	} {
		config := modelstore.ModelProviderConfigRecord{
			APIFormat: tc.format, APIVariant: modelprotocol.APIVariantDefault,
			BaseURL: tc.base, EndpointPath: tc.path, AuthKind: modelstore.DefaultModelProviderAuthKind(tc.format),
		}
		config.AuthOptions = modelstore.DefaultModelProviderAuthOptions(tc.format, config.AuthKind)
		require.Equal(t, tc.want == "", config.SkipCatalogProbe(), tc.base+tc.path)
		if tc.want == "" {
			continue
		}
		isGateway := strings.HasPrefix(tc.want, gateway+"/")
		slug := "vendor.model"
		if isGateway || strings.HasPrefix(tc.want, mantle+"/") {
			slug = "team-instruct"
		}
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			require.Equal(t, http.MethodGet, req.Method)
			require.Equal(t, tc.want, req.URL.String(), tc.base+tc.path)
			if tc.want == gateway+"/anthropic/v1/models" {
				require.Equal(t, "test-key", req.Header.Get("X-Api-Key"))
				require.Empty(t, req.Header.Get("Authorization"))
				require.NotEmpty(t, req.Header.Get("Anthropic-Version"))
			} else {
				require.Equal(t, "Bearer test-key", req.Header.Get("Authorization"))
				require.Empty(t, req.Header.Get("X-Api-Key"))
				require.Empty(t, req.Header.Get("Anthropic-Version"))
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"` + slug + `"},
					{"id":"no-tools","architecture":{"output_modalities":["text"]},"supported_parameters":["temperature"]},
					{"id":"no-text","architecture":{"output_modalities":["image"]},"supported_parameters":["tools"]}]}`)),
			}, nil
		})}
		check := func() {
			t.Helper()
			require.False(t, config.SkipCatalogProbe())
			models, err := discoverModels(t.Context(), client, config, "test-key", nil)
			require.NoError(t, err)
			require.Len(t, models, 1)
			require.Equal(t, slug, models[0].Slug)
			if tc.format == messages {
				require.Nil(t, models[0].SupportsReasoning)
			}
		}
		check()
		if isGateway {
			config.APIVariant = modelprotocol.APIVariantBedrock
			check()
			config.AuthKind = modelstore.ModelProviderAuthKindSigV4
			require.True(t, config.SkipCatalogProbe())
		}
	}
}

func TestDiscovererPreservesBedrockGatewayAliasesWithoutCatalogEnrichment(t *testing.T) {
	t.Parallel()
	catalog, requests := testLimitsCatalog(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(catalogTestResponse))
	})
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body: io.NopCloser(strings.NewReader(`{"data":[
				{"id":"gpt-test"},
				{"id":"o-test","context_length":8192}
			]}`)),
		}, nil
	})}
	discover := newDiscoverer(catalog, client)
	config := discoveryProviderConfig("https://bedrock-runtime.us-west-2.amazonaws.com",
		modelprotocol.APIFormatOpenAIChatCompletions, modelstore.ModelProviderAuthKindBearerToken, `{}`)
	config.EndpointPath = "/gateway/gw_example/openai/v1/chat/completions"
	for _, variant := range []modelprotocol.APIVariant{modelprotocol.APIVariantDefault, modelprotocol.APIVariantBedrock} {
		config.APIVariant = variant
		models, err := discover(t.Context(), config, "test-key", nil)
		require.NoError(t, err)
		require.Equal(t, []DiscoveredModel{
			{Slug: "gpt-test"},
			{Slug: "o-test", ContextWindowTokens: new(8192)},
		}, models)
	}
	require.Zero(t, requests.Load())
}

func TestMantleDiscoveryPreservesCustomAuthHeader(t *testing.T) {
	t.Parallel()
	config := discoveryProviderConfig("https://bedrock-mantle.us-west-2.api.aws/anthropic/v1",
		modelprotocol.APIFormatAnthropicMessages, modelstore.ModelProviderAuthKindAPIKeyHeader,
		`{"header_name":"X-Custom-Key"}`)
	config.APIVariant = modelprotocol.APIVariantDefault
	config.EndpointPath = "/messages"
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "test-key", req.Header.Get("X-Custom-Key"))
		require.Empty(t, req.Header.Get("Authorization"))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"data":[]}`))}, nil
	})}
	_, err := discoverModels(t.Context(), client, config, "test-key", nil)
	require.NoError(t, err)
}

func TestMantleCatalogSkipsUnavailableModels(t *testing.T) {
	t.Parallel()
	config := discoveryProviderConfig("https://bedrock-mantle.us-west-2.api.aws/v1",
		modelprotocol.APIFormatOpenAIChatCompletions, modelstore.ModelProviderAuthKindBearerToken, `{}`)
	config.APIVariant = modelprotocol.APIVariantDefault
	config.EndpointPath = "/chat/completions"
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body: io.NopCloser(strings.NewReader(`{"data":[
				{"id":"vendor.first","status":"unavailable"},
				{"id":"vendor.second","status":"available"}
			]}`)),
		}, nil
	})}
	models, err := discoverModels(t.Context(), client, config, "test-key", nil)
	require.NoError(t, err)
	require.Equal(t, []DiscoveredModel{{Slug: "vendor.second"}}, models)
}

func TestBedrockDiscoveryValidatesSharedCatalogWithoutReturningModels(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("Bedrock discovery path = %q, want /v1/models", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer bedrock-key" {
			t.Errorf("Bedrock discovery authorization = %q", r.Header.Get("Authorization"))
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"provider.model"}]}`))
	}))
	t.Cleanup(server.Close)

	for _, tc := range []struct {
		apiFormat modelprotocol.APIFormat
		basePath  string
	}{
		{apiFormat: modelprotocol.APIFormatOpenAIChatCompletions, basePath: "/v1"},
		{apiFormat: modelprotocol.APIFormatOpenAIResponses, basePath: "/openai/v1"},
		{apiFormat: modelprotocol.APIFormatAnthropicMessages, basePath: "/anthropic/v1"},
	} {
		t.Run(string(tc.apiFormat), func(t *testing.T) {
			t.Parallel()
			config := discoveryProviderConfig(
				server.URL+tc.basePath,
				tc.apiFormat,
				modelstore.DefaultModelProviderAuthKind(tc.apiFormat),
				string(modelstore.DefaultModelProviderAuthOptions(tc.apiFormat,
					modelstore.DefaultModelProviderAuthKind(tc.apiFormat))),
			)
			config.APIVariant = modelprotocol.APIVariantBedrock
			models, err := discoverWithLoopback(context.Background(), config, "bedrock-key", nil)
			require.NoError(t, err, "DiscoverModels")
			require.Len(t, models, 0, "models")
		})
	}
}

func TestDiscoverModelsNormalizesLimitsAndDuplicateSlugs(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[
			{"id":"gpt-duplicate","created":100,"context_length":4096},
			{"id":" gpt-duplicate ","created":200,"context_length":8192},
			{"id":"gateway/auto","created":175,"context_window":65536,"max_tokens":4096},
			{"id":"mixed","created":160,"context_length":32768,"context_window":16384},
			{"id":"gpt-malformed","created":150,
			 "context_length":"unknown","context_window":{"unexpected":true},"max_output_tokens":{"unexpected":true}},
			{"id":"gpt-out-of-range","created":125,
			 "context_length":1,"max_output_tokens":2147483648}
		]}`))
	}))
	defer server.Close()

	config := discoveryProviderConfig(server.URL, modelprotocol.APIFormatOpenAIChatCompletions,
		modelstore.ModelProviderAuthKindBearerToken, `{}`)
	models, err := discoverWithLoopback(t.Context(), config, "sk", nil)
	require.NoError(t, err)
	require.Equal(t, []DiscoveredModel{
		{Slug: "gpt-duplicate", ContextWindowTokens: new(8192)},
		{Slug: "gateway/auto", ContextWindowTokens: new(65536), MaxOutputTokens: new(4096)},
		{Slug: "mixed", ContextWindowTokens: new(32768)},
		{Slug: "gpt-malformed"},
		{Slug: "gpt-out-of-range"},
	}, models)
}

func TestDiscoverModelsAnthropicHeadersAndDisplayNames(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-Api-Key") != "sk-ant" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid x-api-key"}}`))
			return
		}
		if r.Header.Get("Anthropic-Version") == "" {
			t.Error("anthropic discovery request missing Anthropic-Version header")
		}
		if r.URL.Query().Get("limit") != "1000" {
			t.Errorf("anthropic discovery limit = %q, want 1000", r.URL.Query().Get("limit"))
		}
		_, _ = w.Write([]byte(`{"data":[
			{"id":"claude-x","display_name":"Claude X","created_at":"2025-01-01T00:00:00Z"},
			{"id":"claude-y","display_name":"Claude Y","created_at":"2026-02-01T00:00:00Z",
			 "max_input_tokens":200000,"max_tokens":64000}
		],"has_more":false}`))
	}))
	defer server.Close()

	config := discoveryProviderConfig(server.URL+"/v1", modelprotocol.APIFormatAnthropicMessages,
		modelstore.ModelProviderAuthKindAPIKeyHeader, `{"header_name":"x-api-key"}`)
	models, err := discoverWithLoopback(context.Background(), config, "sk-ant", nil)
	require.NoError(t, err, "DiscoverModels")
	if len(models) != 2 || models[0].Slug != "claude-y" || models[1].Slug != "claude-x" ||
		models[1].DisplayName != "Claude X" {
		t.Fatalf("expected newest-first anthropic models: %+v", models)
	}
	if models[0].ContextWindowTokens == nil || *models[0].ContextWindowTokens != 200000 ||
		models[0].MaxOutputTokens == nil || *models[0].MaxOutputTokens != 64000 {
		t.Fatalf("anthropic token limits were not parsed: %+v", models[0])
	}
	if models[1].ContextWindowTokens != nil || models[1].MaxOutputTokens != nil {
		t.Fatalf("model without reported limits should stay unset: %+v", models[1])
	}
}

func TestDiscoverModelsAnthropicReasoningEfforts(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[
			{"id":"claude-adaptive","capabilities":{
			 "effort":{"supported":true,"low":{"supported":true},"medium":{"supported":true},
			           "high":{"supported":true},"xhigh":{"supported":false},"max":{"supported":true},
			           "ultra":{"supported":true}},
			 "thinking":{"supported":true,"types":{"adaptive":{"supported":true}}}}},
			{"id":"claude-manual","capabilities":{
			 "effort":{"supported":true,"low":{"supported":true}},
			 "thinking":{"supported":true,"types":{"enabled":{"supported":true},"adaptive":{"supported":false}}}}},
			{"id":"claude-no-thinking","capabilities":{"thinking":{"supported":false}}},
			{"id":"claude-no-effort","capabilities":{"effort":{"supported":false}}},
			{"id":"no-reasoning-parameter","supported_parameters":["tools"]},
			{"id":"claude-unreported"},
			{"id":"claude-unlisted-efforts","capabilities":{"thinking":{"types":{"adaptive":{"supported":true}}}}},
			{"id":"claude-malformed","capabilities":["effort"],
			 "supported_parameters":["reasoning"],"reasoning":{"supported_efforts":["minimal"]}}
		]}`))
	}))
	defer server.Close()

	config := discoveryProviderConfig(server.URL+"/v1", modelprotocol.APIFormatAnthropicMessages,
		modelstore.ModelProviderAuthKindAPIKeyHeader, `{"header_name":"x-api-key"}`)
	models, err := discoverWithLoopback(context.Background(), config, "sk-ant", nil)
	require.NoError(t, err, "DiscoverModels")
	require.Len(t, models, 8, "unexpected anthropic models")
	if models[0].SupportsReasoning == nil || !*models[0].SupportsReasoning ||
		!slices.Equal(models[0].SupportedReasoningEfforts, []string{"low", "medium", "high", "max"}) {
		t.Fatalf("adaptive model should list its supported efforts: %+v", models[0])
	}
	for i, want := range []*bool{new(false), new(false), new(false), new(false), nil, new(true), new(true)} {
		model := models[i+1]
		require.Equal(t, want, model.SupportsReasoning, model.Slug)
		require.Nil(t, model.SupportedReasoningEfforts, model.Slug)
	}
}

func TestDiscoverModelsOpenRouterCapabilityMetadata(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-or" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
			return
		}
		if r.URL.Path == "/api/v1/key" {
			_, _ = w.Write([]byte(`{"data":{"label":"sk-or-v1-..."}}`))
			return
		}
		if r.URL.Path != "/api/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":[
			{"id":"maker/old-tools","created":100,
			 "context_length":32768,
			 "architecture":{"output_modalities":["text"]},"supported_parameters":["tools","temperature"],
			 "top_provider":{"context_length":32768,"max_completion_tokens":2048}},
			{"id":"maker/new-tools","created":200,
			 "context_length":131072,
			 "pricing":{"prompt":"0.000003","completion":"0.000015",
			            "input_cache_read":"0.0000003","input_cache_write":"0.00000375","request":"0"},
			 "architecture":{"output_modalities":["text"]},"supported_parameters":["tools","reasoning"],
			 "reasoning":{"mandatory":false,"supported_efforts":["high","low"]},
			 "top_provider":{"context_length":131072,"max_completion_tokens":8192}},
			{"id":"maker/equal-limits","created":150,
			 "context_length":8192,
			 "architecture":{"output_modalities":["text"]},"supported_parameters":["tools"],
			 "top_provider":{"context_length":8192,"max_completion_tokens":8192}},
			{"id":"maker/no-tools","created":300,
			 "architecture":{"output_modalities":["text"]},"supported_parameters":["temperature"]},
			{"id":"maker/image-gen","created":300,
			 "architecture":{"output_modalities":["image"]},"supported_parameters":["tools"]}
		]}`))
	}))
	defer server.Close()

	config := discoveryProviderConfig(server.URL+"/api/v1", modelprotocol.APIFormatOpenAIChatCompletions,
		modelstore.ModelProviderAuthKindBearerToken, `{}`)
	config.APIVariant = modelprotocol.APIVariantOpenRouter
	models, err := discoverWithLoopback(context.Background(), config, "sk-or", nil)
	require.NoError(t, err, "DiscoverModels")
	if len(models) != 3 || models[0].Slug != "maker/new-tools" ||
		models[1].Slug != "maker/equal-limits" || models[2].Slug != "maker/old-tools" {
		t.Fatalf("unexpected openrouter models: %+v", models)
	}
	if models[0].ContextWindowTokens == nil || *models[0].ContextWindowTokens != 131072 ||
		models[0].MaxOutputTokens == nil || *models[0].MaxOutputTokens != 8192 ||
		models[1].ContextWindowTokens == nil || *models[1].ContextWindowTokens != 8192 ||
		models[1].MaxOutputTokens != nil ||
		models[2].ContextWindowTokens == nil || *models[2].ContextWindowTokens != 32768 ||
		models[2].MaxOutputTokens == nil || *models[2].MaxOutputTokens != 2048 {
		t.Fatalf("unexpected OpenRouter token limits: %+v", models)
	}

	if pricing := models[0].Pricing; pricing == nil ||
		pricing.InputUSDPerMillion != "3" || pricing.OutputUSDPerMillion != "15" ||
		pricing.CacheReadInputUSDPerMillion != "0.3" || pricing.CacheWriteInputUSDPerMillion != "3.75" {
		t.Fatalf("unexpected OpenRouter pricing: %+v", models[0].Pricing)
	}
	require.Nil(t, models[1].Pricing, "expected no pricing without a pricing object")
	require.Nil(t, models[2].Pricing, "expected no pricing without a pricing object")
	if models[0].SupportsReasoning == nil || !*models[0].SupportsReasoning ||
		!slices.Equal(models[0].SupportedReasoningEfforts, []string{"high", "low"}) {
		t.Fatalf("unexpected OpenRouter reasoning support: %+v", models[0])
	}
	if models[1].SupportsReasoning == nil || *models[1].SupportsReasoning {
		t.Fatalf("model without the reasoning parameter should not support reasoning: %+v", models[1])
	}

	if _, err := discoverWithLoopback(context.Background(), config, "sk-bad", nil); err == nil ||
		!strings.Contains(err.Error(), "OpenRouter key endpoint returned status 401") {
		t.Fatalf("expected OpenRouter key validation error, got %v", err)
	}
}

func TestDiscoverModelsRejectsUnrecognizedResponse(t *testing.T) {
	t.Parallel()
	testCases := map[string]string{
		"non-JSON":     `<html>not json</html>`,
		"missing data": `{"models":[]}`,
		"null data":    `{"data":null}`,
	}
	for name, response := range testCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(response))
			}))
			defer server.Close()

			config := discoveryProviderConfig(server.URL+"/v1", modelprotocol.APIFormatOpenAIChatCompletions,
				modelstore.ModelProviderAuthKindBearerToken, `{}`)
			_, err := discoverWithLoopback(context.Background(), config, "sk", nil)
			require.Error(t, err, "expected error for response %s", response)
		})
	}
}

func TestDiscoverModelsAcceptsEmptyDataArray(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer server.Close()

	config := discoveryProviderConfig(server.URL+"/v1", modelprotocol.APIFormatOpenAIChatCompletions,
		modelstore.ModelProviderAuthKindBearerToken, `{}`)
	models, err := discoverWithLoopback(context.Background(), config, "sk", nil)
	require.NoError(t, err, "DiscoverModels")
	require.NotNil(t, models, "models")
	require.Len(t, models, 0, "models")
}

func TestDiscoverModelsGeminiInteractions(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-Goog-Api-Key") != "AIza-test" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"message":"API key not valid","status":"UNAUTHENTICATED"}}`))
			return
		}
		if r.URL.Query().Get("pageSize") != "1000" {
			t.Errorf("gemini discovery pageSize = %q, want 1000", r.URL.Query().Get("pageSize"))
		}
		if r.URL.Query().Get("pageToken") == "" {
			_, _ = w.Write([]byte(`{"models":[
				{"name":"models/gemini-2.5-flash","displayName":"Gemini 2.5 Flash",
				 "inputTokenLimit":1048576,"outputTokenLimit":65536,
				 "supportedGenerationMethods":["generateContent","countTokens"],"thinking":true},
				{"name":"models/text-embedding-004","displayName":"Text Embedding",
				 "inputTokenLimit":2048,"outputTokenLimit":1,
				 "supportedGenerationMethods":["embedContent"]},
				{"name":"models/gemini-2.5-flash-tts","displayName":"Gemini TTS",
				 "inputTokenLimit":8192,"outputTokenLimit":8192,
				 "supportedGenerationMethods":["generateContent"]},
				{"name":"models/gemma-3-27b-it","displayName":"Gemma 3",
				 "inputTokenLimit":131072,"outputTokenLimit":8192,
				 "supportedGenerationMethods":["generateContent"]},
				{"name":"models/gemini-nano-banana-3","displayName":"Nano Banana 3",
				 "inputTokenLimit":32768,"outputTokenLimit":8192,
				 "supportedGenerationMethods":["generateContent"]}
			],"nextPageToken":"page-2"}`))
			return
		}
		if r.URL.Query().Get("pageToken") != "page-2" {
			t.Errorf("unexpected pageToken = %q", r.URL.Query().Get("pageToken"))
		}
		_, _ = w.Write([]byte(`{"models":[
			{"name":"models/gemini-2.0-flash","displayName":"Gemini 2.0 Flash",
			 "inputTokenLimit":1048576,"outputTokenLimit":8192,
			 "supportedGenerationMethods":["generateContent"],"thinking":false},
			{"name":"models/gemini-2.0-flash-lite-001","displayName":"Gemini 2.0 Flash-Lite",
			 "inputTokenLimit":1048576,"outputTokenLimit":8192,
			 "supportedGenerationMethods":["generateContent"]},
			{"name":"models/gemini-1.5-pro","displayName":"Gemini 1.5 Pro",
			 "inputTokenLimit":2097152,"outputTokenLimit":8192,
			 "supportedGenerationMethods":["generateContent"]},
			{"name":"models/gemini-2.5-flash-lite","displayName":"Gemini 2.5 Flash-Lite",
			 "inputTokenLimit":1048576,"outputTokenLimit":65536,
			 "supportedGenerationMethods":["generateContent"],"thinking":true},
			{"name":"models/gemini-3.1-pro-preview","displayName":"Gemini 3.1 Pro",
			 "inputTokenLimit":1048576,"outputTokenLimit":65536,
			 "supportedGenerationMethods":["generateContent"],"thinking":true}
		]}`))
	}))
	defer server.Close()

	config := discoveryProviderConfig(
		server.URL+"/v1beta",
		modelprotocol.APIFormatGeminiInteractions,
		modelstore.ModelProviderAuthKindAPIKeyHeader,
		`{"header_name":"x-goog-api-key"}`,
	)
	models, err := discoverWithLoopback(context.Background(), config, "AIza-test", nil)
	require.NoError(t, err, "DiscoverModels")
	require.Len(t, models, 3, "unexpected gemini models: %+v", models)
	require.Equal(t, "gemini-2.5-flash", models[0].Slug)
	require.Equal(t, "Gemini 2.5 Flash", models[0].DisplayName)
	require.NotNil(t, models[0].ContextWindowTokens)
	require.Equal(t, 1048576, *models[0].ContextWindowTokens)
	require.NotNil(t, models[0].MaxOutputTokens)
	require.Equal(t, 65536, *models[0].MaxOutputTokens)
	require.NotNil(t, models[0].SupportsReasoning)
	require.True(t, *models[0].SupportsReasoning)
	require.Equal(t, []string{"low", "medium", "high"}, models[0].SupportedReasoningEfforts)

	require.Equal(t, "gemini-2.5-flash-lite", models[1].Slug)
	require.NotNil(t, models[1].SupportsReasoning)
	require.True(t, *models[1].SupportsReasoning)
	require.Equal(t, []string{"low", "medium", "high"}, models[1].SupportedReasoningEfforts)

	require.Equal(t, "gemini-3.1-pro-preview", models[2].Slug)
	require.Equal(t, []string{"low", "medium", "high"}, models[2].SupportedReasoningEfforts)
}

func TestDiscoverModelsGeminiAllowsGemma4Instruct(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"models":[
			{"name":"models/gemma-3-27b-it","displayName":"Gemma 3",
			 "inputTokenLimit":131072,"outputTokenLimit":8192,
			 "supportedGenerationMethods":["generateContent"]},
			{"name":"models/gemma-4-31b-it","displayName":"Gemma 4 31B",
			 "inputTokenLimit":262144,"outputTokenLimit":8192,
			 "supportedGenerationMethods":["generateContent"],"thinking":true},
			{"name":"models/gemini-4-hydrogen","displayName":"Gemini 4 Hydrogen",
			 "inputTokenLimit":1048576,"outputTokenLimit":65536,
			 "supportedGenerationMethods":["generateContent"],"thinking":true}
		]}`))
	}))
	defer server.Close()

	config := discoveryProviderConfig(
		server.URL+"/v1beta",
		modelprotocol.APIFormatGeminiInteractions,
		modelstore.ModelProviderAuthKindAPIKeyHeader,
		`{"header_name":"x-goog-api-key"}`,
	)
	models, err := discoverWithLoopback(context.Background(), config, "AIza-test", nil)
	require.NoError(t, err)
	require.Len(t, models, 2)
	require.Equal(t, "gemma-4-31b-it", models[0].Slug)
	require.Equal(t, []string{"minimal", "high"}, models[0].SupportedReasoningEfforts)
	require.Equal(t, "gemini-4-hydrogen", models[1].Slug)
	require.Equal(t, []string{"low", "medium", "high", "xhigh"}, models[1].SupportedReasoningEfforts)
}

func TestDiscoverModelsGeminiRejectsPaginationCycle(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"models":[],"nextPageToken":"loop-token"}`))
	}))
	defer server.Close()

	config := discoveryProviderConfig(
		server.URL+"/v1beta",
		modelprotocol.APIFormatGeminiInteractions,
		modelstore.ModelProviderAuthKindAPIKeyHeader,
		`{"header_name":"x-goog-api-key"}`,
	)
	_, err := discoverWithLoopback(context.Background(), config, "AIza-test", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "repeated pagination token")
}

func TestDiscoverModelsBlocksLoopbackWithoutInsecureDev(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer server.Close()

	config := discoveryProviderConfig(server.URL+"/v1", modelprotocol.APIFormatOpenAIResponses,
		modelstore.ModelProviderAuthKindBearerToken, `{}`)
	_, err := NewDiscoverer(nil, false, nil)(context.Background(), config, "sk", nil)
	require.Error(t, err, "expected loopback models endpoint to be blocked outside insecure dev mode")
}
