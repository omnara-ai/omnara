package modelstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestCreateModelProviderConfigTxRejectsInvalidNameBeforeDatabaseAccess(t *testing.T) {
	store := &Store{}
	_, err := store.createModelProviderConfigTx(context.Background(), nil, nil, CreateModelProviderConfigInput{
		OrgID:              uuid.New(),
		Name:               "unsafe\u200dname",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://api.example.com/v1",
		CredentialSecretID: uuid.New(),
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "error = %v, want ErrInvalidRequest", err)
}

func TestModelProviderAPIKeyHeaderRejectsTransportReplayHeaders(t *testing.T) {
	for _, headerName := range []string{
		"Idempotency-Key",
		"idempotency-key",
		"X-Idempotency-Key",
		"x-IDEMPOTENCY-key",
	} {
		t.Run(headerName, func(t *testing.T) {
			_, err := ModelProviderAPIKeyHeaderName(json.RawMessage(`{"header_name":"` + headerName + `"}`))
			require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig,
				"header %q error = %v, want storeerr.ErrInvalidModelProviderConfig", headerName, err)
		})
	}
}

func TestModelProviderHeadersFromColumns(t *testing.T) {
	secretID := uuid.New()
	parsed, err := ModelProviderHeadersFromColumns(json.RawMessage(`{"X-Team":"core"}`),
		json.RawMessage(`{"X-Gateway-Key":"`+secretID.String()+`"}`))
	require.NoError(t, err)
	require.Equal(t, ModelProviderHeaders{
		Headers:       map[string]string{"X-Team": "core"},
		SecretHeaders: map[string]uuid.UUID{"X-Gateway-Key": secretID},
	}, parsed)

	maxPlainHeaders := make(map[string]string, maxModelProviderHeaders)
	for i := range maxModelProviderHeaders {
		maxPlainHeaders[fmt.Sprintf("X-Header-%d", i)] = "v"
	}
	maxPlainHeadersJSON, err := json.Marshal(maxPlainHeaders)
	require.NoError(t, err)

	for name, input := range map[string][2]string{
		"reserved":                   {`{"Authorization":"Bearer x"}`, `{}`},
		"reserved accept":            {`{"accept":"text/plain"}`, `{}`},
		"reserved user agent":        {`{"User-Agent":"omnara"}`, `{}`},
		"reserved anthropic version": {`{"anthropic-version":"2023-06-01"}`, `{}`},
		"reserved content prefix":    {`{"Content-Encoding":"gzip"}`, `{}`},
		"reserved proxy prefix":      {`{}`, `{"Proxy-Authorization":"` + secretID.String() + `"}`},
		"reserved method override":   {`{"X-HTTP-Method-Override":"GET"}`, `{}`},
		"invalid name":               {`{"X Team":"core"}`, `{}`},
		"invalid value":              {`{"X-Team":"a\nb"}`, `{}`},
		"value whitespace":           {`{"X-Team":"core "}`, `{}`},
		"non-string value":           {`{"X-Team":1}`, `{}`},
		"duplicate across maps":      {`{"x-gateway-key":"a"}`, `{"X-Gateway-Key":"` + secretID.String() + `"}`},
		"invalid secret id":          {`{}`, `{"X-Gateway-Key":"not-a-uuid"}`},
		"secret headers not map":     {`{}`, `[]`},
		"too many headers":           {string(maxPlainHeadersJSON), `{"X-Gateway-Key":"` + secretID.String() + `"}`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ModelProviderHeadersFromColumns(json.RawMessage(input[0]), json.RawMessage(input[1]))
			require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig)
		})
	}

	_, err = ModelProviderHeadersFromColumns(json.RawMessage(`{"x-api-key":"k"}`), json.RawMessage(`{}`), "X-Api-Key")
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig)
	_, err = ModelProviderHeadersFromColumns(json.RawMessage(`{"x-api-key":"k"}`), json.RawMessage(`{}`))
	require.NoError(t, err)
}

func TestNormalizeModelProviderConfigUpdateValidatesHeaders(t *testing.T) {
	update := modelProviderConfigUpdate{
		OrgID:              uuid.New(),
		ID:                 uuid.New(),
		BaseURL:            "https://api.anthropic.com/v1",
		EndpointPath:       "/messages",
		RequestTimeoutMS:   1000,
		IdleTimeoutMS:      1000,
		AuthKind:           ModelProviderAuthKindAPIKeyHeader,
		AuthOptions:        json.RawMessage(`{"header_name":"x-api-key"}`),
		CredentialSecretID: uuid.New(),
		Headers:            json.RawMessage(`{"X-Team":"core"}`),
		APIFormat:          modelprotocol.APIFormatAnthropicMessages,
		APIVariant:         modelprotocol.APIVariantDefault,
	}
	validateCredential := func(context.Context, uuid.UUID, uuid.UUID, string) error { return nil }
	_, err := normalizeModelProviderConfigUpdate(context.Background(), update, nil, validateCredential)
	require.NoError(t, err)

	update.Headers = json.RawMessage(`{"X-Api-Key":"k"}`)
	_, err = normalizeModelProviderConfigUpdate(context.Background(), update, nil, validateCredential)
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig)
}

func TestValidateConfiguredModelOptionsUnknownCapacity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		context   int
		capacity  *int
		allowance *int
		wantErr   bool
	}{
		{name: "unknown", context: 128000},
		{name: "unknown with allowance", context: 128000, allowance: new(32000)},
		{name: "known without allowance", context: 128000, capacity: new(64000)},
		{name: "capacity exhausts configured context", context: 128000, capacity: new(128000), wantErr: true},
		{name: "zero capacity", context: 128000, capacity: new(0), wantErr: true},
		{name: "negative capacity", context: 128000, capacity: new(-1), wantErr: true},
		{name: "zero allowance", context: 128000, allowance: new(0), wantErr: true},
		{name: "allowance exhausts context", context: 128000, allowance: new(128000), wantErr: true},
		{name: "window too small", context: 1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateConfiguredModelOptions(modelprotocol.APIFormatOpenAIResponses, configuredModelOptions{
				ContextWindowTokens: tc.context, MaxOutputTokens: tc.capacity, DefaultMaxOutputTokens: tc.allowance,
			})
			if tc.wantErr {
				require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateConfiguredModelOptionsAnthropicReasoningEfforts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		format    modelprotocol.APIFormat
		effort    string
		supported []string
		wantErr   bool
	}{
		{
			name:      "all anthropic efforts",
			format:    modelprotocol.APIFormatAnthropicMessages,
			effort:    "high",
			supported: []string{"low", "medium", "high", "xhigh", "max"},
		},
		{name: "anthropic default only", format: modelprotocol.APIFormatAnthropicMessages, effort: "xhigh"},
		{
			name:      "anthropic without default",
			format:    modelprotocol.APIFormatAnthropicMessages,
			supported: []string{"low", "high"},
		},
		{name: "unknown anthropic default", format: modelprotocol.APIFormatAnthropicMessages, effort: "none", wantErr: true},
		{
			name:      "unknown anthropic supported",
			format:    modelprotocol.APIFormatAnthropicMessages,
			supported: []string{"minimal", "low"},
			wantErr:   true,
		},
		{
			name:      "openai efforts unchanged",
			format:    modelprotocol.APIFormatOpenAIResponses,
			effort:    "minimal",
			supported: []string{"none", "minimal"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateConfiguredModelOptions(tc.format, configuredModelOptions{
				ContextWindowTokens:       128000,
				SupportsReasoning:         true,
				DefaultReasoningEffort:    tc.effort,
				SupportedReasoningEfforts: tc.supported,
			})
			if tc.wantErr {
				require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "error = %v, want invalid configuration", err)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}

	_, err := EffectiveConfiguredModelRevisionForAgentOptions(modelprotocol.APIFormatAnthropicMessages,
		ConfiguredModelRevisionRecord{ContextWindowTokens: 128000, SupportsReasoning: true},
		agentconfig.ModelOverrides{ReasoningEffort: "none"})
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig,
		"agent reasoning.effort error = %v, want invalid configuration", err)
}

func TestValidateConfiguredModelOptionsTokenBounds(t *testing.T) {
	require.NoError(t, validateConfiguredModelOptions(modelprotocol.APIFormatOpenAIResponses, configuredModelOptions{
		ContextWindowTokens:    math.MaxInt32,
		MaxOutputTokens:        new(math.MaxInt32 - 1),
		DefaultMaxOutputTokens: new(math.MaxInt32 - 1),
	}), "valid token bounds rejected")

	for _, tc := range []struct {
		name            string
		input           configuredModelOptions
		messageContains string
	}{
		{
			name:            "positive field below minimum",
			input:           configuredModelOptions{ContextWindowTokens: 0, MaxOutputTokens: new(1)},
			messageContains: "context_window_tokens",
		},
		{
			name:            "int32 overflow",
			input:           configuredModelOptions{ContextWindowTokens: 100, MaxOutputTokens: new(math.MaxInt32 + 1)},
			messageContains: "max_output_tokens",
		},
		{
			name: "default exceeds max",
			input: configuredModelOptions{
				ContextWindowTokens:    100,
				MaxOutputTokens:        new(10),
				DefaultMaxOutputTokens: new(11),
			},
			messageContains: "default_max_output_tokens",
		},
		{
			name: "max output exhausts context",
			input: configuredModelOptions{
				ContextWindowTokens:    100,
				MaxOutputTokens:        new(100),
				DefaultMaxOutputTokens: new(100),
			},
			messageContains: "max_output_tokens",
		},
		{
			name: "invalid cache retention",
			input: configuredModelOptions{
				ContextWindowTokens:   100,
				MaxOutputTokens:       new(1),
				DefaultCacheRetention: "future",
			},
			messageContains: "default_cache_retention",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateConfiguredModelOptions(modelprotocol.APIFormatOpenAIResponses, tc.input)
			require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig,
				"error = %v, want storeerr.ErrInvalidModelProviderConfig", err)
			require.ErrorContains(t, err, tc.messageContains, "error = %v, want message containing %q", err,
				tc.messageContains)
		})
	}
}

func TestModelProviderOpenAIChatCompletionsAndOpenRouterOptions(t *testing.T) {
	require.NoError(t, validateModelProviderAPIFormat(modelprotocol.APIFormatOpenAIChatCompletions),
		"openai chat completions API format rejected")
	require.Equal(t, "/chat/completions", DefaultModelProviderEndpointPath(modelprotocol.APIFormatOpenAIChatCompletions),
		"chat completions endpoint path")
	require.Equal(t, ModelProviderAuthKindBearerToken, DefaultModelProviderAuthKind(
		modelprotocol.APIFormatOpenAIChatCompletions,
	), "chat completions auth kind")

	validOptions := json.RawMessage(`{"provider":{"only":["anthropic"],` +
		`"require_parameters":true,"data_collection":"deny",` +
		`"sort":{"by":"latency","partition":"model"},` +
		`"preferred_max_latency":{"p50":350,"p90":900},` +
		`"preferred_min_throughput":25,` +
		`"max_price":{"prompt":"0","completion":0,"request":"0.03","image":0.04,"audio":"0.05"}}}`)
	options, err := ValidateAPIVariantOptions(modelprotocol.APIFormatOpenAIChatCompletions, validOptions)
	require.NoError(t, err, "validate openrouter API variant options")
	require.True(t, json.Valid(options), "unexpected openrouter options: %+v", options)
	if _, err := ValidateAPIVariantOptions(
		modelprotocol.APIFormatOpenAIChatCompletions,
		json.RawMessage(`{"provider":{"unknown":true,"data_collection":"maybe","max_price":{"video":0.03},"sort":{"partition":"none"}}}`),
	); err != nil {
		t.Fatalf("provider pass-through rejected provider-owned fields: %v", err)
	}

	for _, tc := range []struct {
		name string
		raw  json.RawMessage
	}{
		{name: "rejects array", raw: json.RawMessage(`["anthropic"]`)},
		{name: "rejects null", raw: json.RawMessage(`null`)},
		{name: "rejects string", raw: json.RawMessage(`"temperature=0"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateAPIVariantOptions(modelprotocol.APIFormatOpenAIChatCompletions, tc.raw)
			require.Error(t, err, "API variant options unexpectedly accepted")
		})
	}
}

func TestModelProviderGeminiInteractionsDefaults(t *testing.T) {
	require.NoError(t, validateModelProviderAPIFormat(modelprotocol.APIFormatGeminiInteractions))
	require.Equal(t, "/interactions", DefaultModelProviderEndpointPath(modelprotocol.APIFormatGeminiInteractions))
	require.Equal(
		t,
		ModelProviderAuthKindAPIKeyHeader,
		DefaultModelProviderAuthKind(modelprotocol.APIFormatGeminiInteractions),
	)
	require.JSONEq(
		t,
		`{"header_name":"x-goog-api-key"}`,
		string(DefaultModelProviderAuthOptions(
			modelprotocol.APIFormatGeminiInteractions,
			ModelProviderAuthKindAPIKeyHeader,
		)),
	)
	require.Nil(
		t,
		acceptedReasoningEfforts(modelprotocol.APIFormatGeminiInteractions, nil),
	)
	require.NoError(
		t,
		validateModelProviderEndpointPath("/interactions"),
	)
}

func TestValidateModelProviderAPIVariant(t *testing.T) {
	const (
		chat      = modelprotocol.APIFormatOpenAIChatCompletions
		responses = modelprotocol.APIFormatOpenAIResponses
		anthropic = modelprotocol.APIFormatAnthropicMessages
		gemini    = modelprotocol.APIFormatGeminiInteractions

		defaultVariant = modelprotocol.APIVariantDefault
		openRouter     = modelprotocol.APIVariantOpenRouter
		bedrock        = modelprotocol.APIVariantBedrock
	)
	for _, tc := range []struct {
		format  modelprotocol.APIFormat
		variant modelprotocol.APIVariant
		valid   bool
	}{
		{format: chat, variant: defaultVariant, valid: true},
		{format: chat, variant: openRouter, valid: true},
		{format: chat, variant: bedrock, valid: true},
		{format: chat, variant: "bogus"},
		{format: responses, variant: defaultVariant, valid: true},
		{format: responses, variant: openRouter},
		{format: responses, variant: bedrock, valid: true},
		{format: responses, variant: "bogus"},
		{format: anthropic, variant: defaultVariant, valid: true},
		{format: anthropic, variant: openRouter},
		{format: anthropic, variant: bedrock, valid: true},
		{format: anthropic, variant: "bogus"},
		{format: gemini, variant: defaultVariant, valid: true},
		{format: gemini, variant: openRouter},
		{format: gemini, variant: bedrock},
		{format: gemini, variant: "bogus"},
		{format: "bogus", variant: defaultVariant},
	} {
		t.Run(fmt.Sprintf("%s/%s", tc.format, tc.variant), func(t *testing.T) {
			err := validateModelProviderAPIVariant(tc.format, tc.variant)
			if tc.valid {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig)
			require.ErrorContains(t, err, fmt.Sprintf("api_variant %q", tc.variant))
			require.ErrorContains(t, err, fmt.Sprintf("api_format %q", tc.format))
		})
	}
}

func TestValidateAPIVariantOptionsGeminiInteractions(t *testing.T) {
	for _, tc := range []struct {
		name            string
		format          modelprotocol.APIFormat
		raw             string
		messageContains string
	}{
		{name: "empty", format: modelprotocol.APIFormatGeminiInteractions},
		{
			name:   "supported options",
			format: modelprotocol.APIFormatGeminiInteractions,
			raw:    `{"generation_config":{"temperature":0.2},"response_format":{"type":"text"}}`,
		},
		{
			name:            "unsupported field",
			format:          modelprotocol.APIFormatGeminiInteractions,
			raw:             `{"background":true}`,
			messageContains: "api_variant_options.background",
		},
		{
			name:            "tool choice",
			format:          modelprotocol.APIFormatGeminiInteractions,
			raw:             `{"generation_config":{"tool_choice":"any"}}`,
			messageContains: "api_variant_options.generation_config.tool_choice",
		},
		{
			name:            "non-text response format",
			format:          modelprotocol.APIFormatGeminiInteractions,
			raw:             `{"response_format":{"type":"image"}}`,
			messageContains: "api_variant_options.response_format",
		},
		{
			name:   "rules do not apply to other formats",
			format: modelprotocol.APIFormatOpenAIResponses,
			raw:    `{"background":true,"generation_config":{"tool_choice":"any"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateAPIVariantOptions(tc.format, json.RawMessage(tc.raw))
			if tc.messageContains == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig)
			require.ErrorContains(t, err, tc.messageContains)
		})
	}
}

func TestDefaultModelProviderTemplateValidatesGeminiOptions(t *testing.T) {
	_, err := PrepareDefaultModelProviderTemplate(DefaultModelProviderTemplate{
		Provisioner:          "test",
		Name:                 "gemini",
		CredentialSecretName: "gemini-credentials",
		APIFormat:            modelprotocol.APIFormatGeminiInteractions,
		BaseURL:              "https://generativelanguage.googleapis.com/v1beta",
		Models: []DefaultConfiguredModelTemplate{{
			Name: "model", ProviderModelSlug: "model", ContextWindowTokens: 8192,
			APIVariantOptions: json.RawMessage(`{"generation_config":{"tool_choice":"any"}}`),
		}},
	}, nil)
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig)
	require.ErrorContains(t, err, "generation_config.tool_choice")
}

func TestModelProviderSigV4Validation(t *testing.T) {
	service, region, err := ModelProviderSigV4ServiceRegion(
		json.RawMessage(`{"service":" bedrock-mantle ","region":" us-west-2 "}`),
	)
	require.NoError(t, err, "validate SigV4 auth options")
	require.Equal(t, "bedrock-mantle", service, "SigV4 service and region")
	require.Equal(t, "us-west-2", region, "SigV4 service and region")
	for _, options := range []json.RawMessage{
		json.RawMessage(`{}`),
		json.RawMessage(`{"service":"bedrock-mantle","region":""}`),
		json.RawMessage(`{"service":"bedrock-mantle","region":"US-WEST-2"}`),
		json.RawMessage(`{"service":"bedrock/mantle","region":"us-west-2"}`),
		json.RawMessage(`{"service":"bedrock-mantle","region":"us-west-2","extra":true}`),
	} {
		require.Error(t, ValidateModelProviderAuth(ModelProviderAuthKindSigV4, options),
			"invalid SigV4 auth options accepted: %s", options)
	}
	require.Error(t, validateModelProviderAuthAPIVariant(ModelProviderAuthKindSigV4,
		modelprotocol.APIVariantDefault), "SigV4 auth accepted for a non-Bedrock provider")
	got, err := ModelProviderCredentialSecretKind(ModelProviderAuthKindSigV4)
	require.NoError(t, err, "SigV4 credential kind")
	require.Equal(t, secrets.KindAWSCredentials, got, "SigV4 credential kind")
}

func TestBedrockEndpoints(t *testing.T) {
	const runtime = "https://bedrock-runtime.us-west-2.amazonaws.com"
	const mantle = "https://bedrock-mantle.us-west-2.api.aws"
	const chat = modelprotocol.APIFormatOpenAIChatCompletions
	const responses = modelprotocol.APIFormatOpenAIResponses
	const messages = modelprotocol.APIFormatAnthropicMessages
	for _, tc := range []struct {
		base, path string
		format     modelprotocol.APIFormat
		wantError  bool
	}{
		{runtime + "/openai/v1", "/chat/completions", chat, false},
		{runtime, "/openai/v1/responses", responses, false},
		{runtime + "/anthropic/v1", "/messages", messages, false},
		{runtime + "/v1", "/responses", responses, true},
		{runtime + "/openai/v1?", "/responses", responses, true},
		{runtime + "/openai/v1#", "/responses", responses, true},
		{runtime + "/openai/v1", "/messages", messages, true},
		{runtime + "/openai/v1", "/chat/completions", responses, true},
		{runtime + "/gateway/gw_example/openai/v1", "/responses", responses, false},
		{runtime + "/gateway/gw_example", "/openai/v1/chat/completions", chat, false},
		{runtime, "/gateway/gw_example/anthropic/v1/messages", messages, false},
		{runtime + "/gateway/gw_example/openai/v1", "/messages", messages, true},
		{runtime + "/gateway/gw_example/openai/v1", "/chat/completions", responses, true},
		{runtime + "/gateway/gw_example/v1", "/responses", responses, true},
		{runtime, "/gateway//openai/v1/responses", responses, true},
		{runtime, "/gateway/gw_example/extra/openai/v1/responses", responses, true},
		{mantle + "/v1", "/chat/completions", chat, false},
		{mantle + "/openai/v1", "/chat/completions", chat, false},
		{mantle + "/v1", "/responses", responses, false},
		{mantle + "/openai/v1", "/responses", responses, false},
		{mantle + "/anthropic/v1", "/messages", messages, false},
		{mantle, "/openai/v1", chat, true},
		{mantle + "/v1", "/messages", messages, true},
		{runtime + ".example.org", "/custom", messages, false},
	} {
		err := validateBedrockEndpoint(tc.base, tc.path, tc.format, ModelProviderAuthKindBearerToken, nil)
		if tc.wantError {
			require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, tc.base+tc.path)
		} else {
			require.NoError(t, err, tc.base+tc.path)
		}
	}
}

func TestBedrockRuntimeFIPS(t *testing.T) {
	const host = "https://bedrock-runtime-fips.us-east-1.amazonaws.com"
	config := ModelProviderConfigRecord{
		BaseURL: host + "/openai/v1", EndpointPath: "/responses",
		APIFormat: modelprotocol.APIFormatOpenAIResponses, AuthKind: ModelProviderAuthKindBearerToken,
	}
	require.True(t, config.SkipCatalogProbe())

	config.BaseURL = host + "/gateway/gw_example/openai/v1"
	require.True(t, config.SkipCatalogProbe())
	err := validateBedrockEndpoint(config.BaseURL, config.EndpointPath, config.APIFormat, config.AuthKind, nil)
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig)
	require.ErrorContains(t, err, "cannot use Bedrock Gateway with a FIPS endpoint")
}

func TestBedrockSigningScope(t *testing.T) {
	for _, tc := range []struct{ host, service string }{
		{"bedrock-mantle.us-west-2.api.aws", "bedrock-mantle"},
		{"bedrock-runtime.us-west-2.amazonaws.com", "bedrock"},
		{"bedrock-runtime-fips.us-west-2.amazonaws.com", "bedrock"},
		{"vpce-0example.bedrock-runtime.us-west-2.vpce.amazonaws.com", "bedrock"},
	} {
		check := func(service, region string) error {
			opts := json.RawMessage(fmt.Sprintf(`{"service":%q,"region":%q}`, service, region))
			return validateBedrockEndpoint("https://"+tc.host+"/openai/v1", "/responses",
				modelprotocol.APIFormatOpenAIResponses, ModelProviderAuthKindSigV4, opts)
		}
		require.NoError(t, check(tc.service, "us-west-2"))
		require.ErrorIs(t, check(tc.service, "us-east-1"), storeerr.ErrInvalidModelProviderConfig)
		require.ErrorIs(t, check("wrong", "us-west-2"), storeerr.ErrInvalidModelProviderConfig)
	}
	require.NoError(t, validateBedrockEndpoint("https://bedrock.example.com/v1", "/custom",
		modelprotocol.APIFormatOpenAIResponses, ModelProviderAuthKindSigV4,
		json.RawMessage(`{"service":"custom","region":"us-east-1"}`)))
}

func TestDefaultModelProviderTemplateRejectsSigV4(t *testing.T) {
	_, err := PrepareDefaultModelProviderTemplate(DefaultModelProviderTemplate{
		Provisioner:          "test",
		Name:                 "default-provider",
		CredentialSecretName: "default-provider-credentials",
		APIFormat:            modelprotocol.APIFormatOpenAIChatCompletions,
		APIVariant:           modelprotocol.APIVariantBedrock,
		BaseURL:              "https://bedrock-mantle.us-west-2.api.aws/v1",
		AuthKind:             ModelProviderAuthKindSigV4,
		AuthOptions:          json.RawMessage(`{"service":"bedrock-mantle","region":"us-west-2"}`),
		Models: []DefaultConfiguredModelTemplate{{
			Name: "model", ProviderModelSlug: "model", ContextWindowTokens: 8192,
		}},
	}, nil)
	require.Error(t, err, "PrepareDefaultModelProviderTemplate error")
	require.Contains(t, err.Error(), "do not support sigv4 authentication", "PrepareDefaultModelProviderTemplate error")
}

func TestAPIVariantOptionsPassThroughConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		format modelprotocol.APIFormat
		raw    json.RawMessage
	}{
		{
			name:   "chat completions provider params",
			format: modelprotocol.APIFormatOpenAIChatCompletions,
			raw: json.RawMessage(`{"temperature":0.2,"top_k":40,"stop_token_ids":[1,2],` +
				`"stream":true,"stream_options":{"include_usage":true},"n":2,` +
				`"max_tokens":16,"response_format":{"type":"json_object"},"reasoning":{"effort":"high"},` +
				`"cache_control":{"type":"ephemeral"}}`),
		},
		{
			name:   "core request fields accepted at config write",
			format: modelprotocol.APIFormatOpenAIChatCompletions,
			raw: json.RawMessage(`{"model":"override","messages":[],"provider":{"only":["anthropic"]},` +
				`"parallel_tool_calls":false,"store":false,"prompt_cache_retention":"24h",` +
				`"reasoning_effort":"high"}`),
		},
		{
			name:   "responses provider params",
			format: modelprotocol.APIFormatOpenAIResponses,
			raw: json.RawMessage(`{"stream":true,"stream_options":{"include_usage":true},` +
				`"reasoning_effort":"high","cache_control":{"type":"ephemeral"}}`),
		},
		{
			name:   "anthropic provider params",
			format: modelprotocol.APIFormatAnthropicMessages,
			raw: json.RawMessage(`{"stream":true,"thinking":{"type":"enabled","budget_tokens":1024},` +
				`"metadata":{"user_id":"u"},"cache_control":{"type":"ephemeral"}}`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateAPIVariantOptions(tc.format, tc.raw)
			require.NoError(t, err, "api_variant_options rejected")
		})
	}
}

func TestValidateOpenRouterAppCategories(t *testing.T) {
	require.NoError(t, ValidateOpenRouterAppCategories("OMNARA_OPENROUTER_APP_CATEGORIES",
		[]string{"cloud-agent", "programming-app"}), "valid categories rejected")
	for _, tc := range []struct {
		name       string
		categories []string
	}{
		{name: "empty category", categories: []string{""}},
		{name: "blank category", categories: []string{" "}},
		{name: "too many categories", categories: []string{"cli-agent", "cloud-agent", "programming-app"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, ValidateOpenRouterAppCategories("OMNARA_OPENROUTER_APP_CATEGORIES", tc.categories),
				"categories unexpectedly accepted")
		})
	}
	require.NoError(t, ValidateOpenRouterAppCategories("OMNARA_OPENROUTER_APP_CATEGORIES",
		[]string{"future-category"}), "future category rejected")
}

func TestEffectiveConfiguredModelRevisionForProjectGrant(t *testing.T) {
	configuredModelID := uuid.New()
	baseRevision := ConfiguredModelRevisionRecord{
		ID:                        uuid.New(),
		ConfiguredModelID:         configuredModelID,
		ContextWindowTokens:       1000,
		MaxOutputTokens:           new(200),
		DefaultMaxOutputTokens:    new(100),
		DefaultCacheRetention:     ModelCacheRetentionLong,
		SupportsTools:             true,
		SupportsReasoning:         true,
		DefaultReasoningEffort:    "medium",
		SupportedReasoningEfforts: []string{"low", "medium", "high"},
		InputModalities:           []string{"text", "image"},
		OutputModalities:          []string{"text"},
	}

	t.Run("inherits omitted grant fields", func(t *testing.T) {
		effective, err := EffectiveConfiguredModelRevisionForProjectGrant(modelprotocol.APIFormatOpenAIResponses,
			baseRevision, ProjectModelGrantRecord{ConfiguredModelID: configuredModelID})
		require.NoError(t, err, "effective grant")
		if effective.ContextWindowTokens != baseRevision.ContextWindowTokens || !effective.SupportsTools ||
			!effective.SupportsReasoning ||
			effective.DefaultReasoningEffort != "medium" ||
			!slices.Equal(effective.InputModalities, []string{"text", "image"}) {
			t.Fatalf("unexpected inherited effective revision: %+v", effective)
		}
	})

	t.Run("narrows token bounds and modalities", func(t *testing.T) {
		effective, err := EffectiveConfiguredModelRevisionForProjectGrant(
			modelprotocol.APIFormatOpenAIResponses,
			baseRevision,
			ProjectModelGrantRecord{
				ConfiguredModelID:         configuredModelID,
				ContextWindowTokens:       new(800),
				MaxOutputTokens:           new(150),
				DefaultMaxOutputTokens:    new(120),
				SupportsTools:             new(false),
				DefaultCacheRetention:     ModelCacheRetentionShort,
				SupportedReasoningEfforts: []string{"low", "medium"},
				InputModalities:           []string{"text"},
				OutputModalities:          []string{"text"},
			},
		)
		require.NoError(t, err, "effective grant")
		if effective.ContextWindowTokens != 800 ||
			(effective.MaxOutputTokens == nil ||
				*effective.MaxOutputTokens != 150) ||

			*effective.DefaultMaxOutputTokens != 120 ||
			effective.SupportsTools ||
			effective.DefaultCacheRetention != ModelCacheRetentionShort ||
			!slices.Equal(effective.SupportedReasoningEfforts, []string{"low", "medium"}) ||
			!slices.Equal(effective.InputModalities, []string{"text"}) {
			t.Fatalf("unexpected narrowed effective revision: %+v", effective)
		}
	})

	t.Run("disable reasoning clears inherited reasoning fields", func(t *testing.T) {
		effective, err := EffectiveConfiguredModelRevisionForProjectGrant(modelprotocol.APIFormatOpenAIResponses,
			baseRevision, ProjectModelGrantRecord{ConfiguredModelID: configuredModelID, SupportsReasoning: new(false)})
		require.NoError(t, err, "effective grant")
		require.False(t, effective.SupportsReasoning, "reasoning fields were not cleared: %+v", effective)
		require.Empty(t, effective.DefaultReasoningEffort, "reasoning fields were not cleared: %+v", effective)
		require.Len(t, effective.SupportedReasoningEfforts, 0, "reasoning fields were not cleared: %+v", effective)
	})

	for _, tc := range []struct {
		name     string
		revision ConfiguredModelRevisionRecord
		grant    ProjectModelGrantRecord
	}{
		{
			name:     "reject explicit capacity exhausting narrowed context",
			revision: baseRevision,
			grant: ProjectModelGrantRecord{
				ConfiguredModelID:   configuredModelID,
				ContextWindowTokens: new(150),
				MaxOutputTokens:     new(150),
			},
		},
		{
			name:     "reject wider context",
			revision: baseRevision,
			grant:    ProjectModelGrantRecord{ConfiguredModelID: configuredModelID, ContextWindowTokens: new(1001)},
		},
		{
			name:     "reject tool enable when revision disables tools",
			revision: revisionWithToolSupport(baseRevision, false),
			grant:    ProjectModelGrantRecord{ConfiguredModelID: configuredModelID, SupportsTools: new(true)},
		},
		{
			name:     "reject effort outside revision subset",
			revision: baseRevision,
			grant: ProjectModelGrantRecord{
				ConfiguredModelID:         configuredModelID,
				SupportedReasoningEfforts: []string{"xhigh"},
			},
		},
		{
			name:     "reject modality outside revision subset",
			revision: baseRevision,
			grant:    ProjectModelGrantRecord{ConfiguredModelID: configuredModelID, InputModalities: []string{"audio"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := EffectiveConfiguredModelRevisionForProjectGrant(modelprotocol.APIFormatOpenAIResponses,
				tc.revision, tc.grant); !errors.Is(err, storeerr.ErrInvalidModelProviderConfig) {
				t.Fatalf("error = %v, want storeerr.ErrInvalidModelProviderConfig", err)
			}
		})
	}
}

func TestProjectModelGrantReasoningDefault(t *testing.T) {
	const missingDefault = "requires default_reasoning_effort"
	const defaultNotAllowed = "default_reasoning_effort must be listed"
	for _, tc := range []struct {
		name            string
		modelDefault    string
		modelEfforts    []string
		grantDefault    string
		grantEfforts    []string
		want            string
		messageContains string
	}{
		{name: "explicit default", grantDefault: "low", grantEfforts: []string{"low", "medium"}, want: "low"},
		{name: "inherited default", modelDefault: "high", grantEfforts: []string{"medium", "high"}, want: "high"},
		{
			name:         "explicit default replaces disallowed inherited default",
			modelDefault: "high",
			grantDefault: "low",
			grantEfforts: []string{"low"},
			want:         "low",
		},
		{name: "no default", grantEfforts: []string{"low", "medium", "high"}, messageContains: missingDefault},
		{
			name:            "no default with the model's own efforts",
			modelEfforts:    []string{"low", "medium", "high"},
			grantEfforts:    []string{"low", "medium", "high"},
			messageContains: missingDefault,
		},
		{name: "blank default", grantDefault: "  ", grantEfforts: []string{"low"}, messageContains: missingDefault},
		{
			name:            "explicit default not allowed",
			modelDefault:    "low",
			grantDefault:    "high",
			grantEfforts:    []string{"low"},
			messageContains: defaultNotAllowed,
		},
		{
			name:            "inherited default not allowed",
			modelDefault:    "high",
			grantEfforts:    []string{"low"},
			messageContains: defaultNotAllowed,
		},
		{name: "unrestricted grant without default"},
		{name: "model efforts without grant restriction", modelEfforts: []string{"low", "high"}},
	} {
		for _, apiFormat := range []modelprotocol.APIFormat{
			modelprotocol.APIFormatOpenAIResponses,
			modelprotocol.APIFormatOpenAIChatCompletions,
			modelprotocol.APIFormatAnthropicMessages,
			modelprotocol.APIFormatGeminiInteractions,
		} {
			t.Run(tc.name+"/"+string(apiFormat), func(t *testing.T) {
				model := ConfiguredModelRecord{
					ID:                        uuid.New(),
					ContextWindowTokens:       128000,
					SupportsReasoning:         true,
					DefaultReasoningEffort:    tc.modelDefault,
					SupportedReasoningEfforts: tc.modelEfforts,
				}
				created := validateProjectModelGrantForConfiguredModel(
					apiFormat,
					model,
					normalizeProjectModelGrantInput(CreateProjectModelGrantInput{
						ConfiguredModelID:         model.ID,
						DefaultReasoningEffort:    tc.grantDefault,
						SupportedReasoningEfforts: tc.grantEfforts,
					}),
				)
				merged := applyProjectModelGrantPatch(
					ProjectModelGrantRecord{ConfiguredModelID: model.ID},
					UpdateProjectModelGrantInput{
						DefaultReasoningEffort:    &tc.grantDefault,
						SupportedReasoningEfforts: &tc.grantEfforts,
					},
				)
				patched := validateProjectModelGrantWrite(apiFormat, model, merged)
				for operation, err := range map[string]error{"create": created, "update": patched} {
					if tc.messageContains == "" {
						require.NoError(t, err, operation)
						continue
					}
					require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, operation)
					require.ErrorContains(t, err, tc.messageContains, operation)
				}
				if tc.messageContains == defaultNotAllowed {
					return
				}
				effective, err := EffectiveConfiguredModelForProjectGrant(apiFormat, model, merged)
				require.NoError(t, err, "a saved grant without a default must still resolve")
				require.Equal(t, tc.want, effective.DefaultReasoningEffort)
			})
		}
	}
}

func TestAgentReasoningEffortAppliesToRestrictedGrantWithoutDefault(t *testing.T) {
	model := ConfiguredModelRecord{ID: uuid.New(), ContextWindowTokens: 128000, SupportsReasoning: true}
	effective, err := EffectiveConfiguredModelForAgentOptions(
		modelprotocol.APIFormatOpenAIResponses,
		model,
		ProjectModelGrantRecord{ConfiguredModelID: model.ID, SupportedReasoningEfforts: []string{"low", "medium"}},
		agentconfig.ModelOverrides{ReasoningEffort: "low"},
	)
	require.NoError(t, err)
	require.Equal(t, "low", effective.DefaultReasoningEffort)
}

func TestEffectiveConfiguredModelRevisionForAgentOptions(t *testing.T) {
	configuredModelID := uuid.New()
	projectEffectiveRevision := ConfiguredModelRevisionRecord{
		ID:                        uuid.New(),
		ConfiguredModelID:         configuredModelID,
		ContextWindowTokens:       1000,
		MaxOutputTokens:           new(200),
		DefaultMaxOutputTokens:    new(100),
		DefaultCacheRetention:     ModelCacheRetentionLong,
		SupportsTools:             true,
		SupportsReasoning:         true,
		DefaultReasoningEffort:    "medium",
		SupportedReasoningEfforts: []string{"low", "medium", "high"},
	}

	effective, err := EffectiveConfiguredModelRevisionForAgentOptions(
		modelprotocol.APIFormatOpenAIResponses,
		projectEffectiveRevision,
		agentconfig.ModelOverrides{
			ContextWindowTokens:    new(800),
			DefaultMaxOutputTokens: new(120),
			CacheRetention:         ModelCacheRetentionShort,
			ReasoningEffort:        "high",
		},
	)
	require.NoError(t, err, "effective runtime options")
	if effective.ContextWindowTokens != 800 || *effective.DefaultMaxOutputTokens != 120 ||
		effective.DefaultCacheRetention != ModelCacheRetentionShort ||
		effective.DefaultReasoningEffort != "high" {
		t.Fatalf("unexpected effective runtime options: %+v", effective)
	}
	require.NotNil(t, effective.MaxOutputTokens, "runtime max_output_tokens cleared ceiling, want 200")
	require.Equal(t, 200, *effective.MaxOutputTokens, "runtime max_output_tokens changed ceiling")

	for _, tc := range []struct {
		name    string
		options agentconfig.ModelOverrides
	}{
		{name: "reject wider context", options: agentconfig.ModelOverrides{ContextWindowTokens: new(1001)}},
		{
			name:    "reject default output over ceiling",
			options: agentconfig.ModelOverrides{DefaultMaxOutputTokens: new(201)},
		},
		{name: "reject unsupported reasoning", options: agentconfig.ModelOverrides{ReasoningEffort: "xhigh"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := EffectiveConfiguredModelRevisionForAgentOptions(modelprotocol.APIFormatOpenAIResponses,
				projectEffectiveRevision, tc.options)
			require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "error")
		})
	}
}

func revisionWithToolSupport(revision ConfiguredModelRevisionRecord, supportsTools bool) ConfiguredModelRevisionRecord {
	revision.SupportsTools = supportsTools
	return revision
}

func TestValidateTenantModelOnClusterProvider(t *testing.T) {
	shared := func(slug, options string, wantErr bool) struct {
		modelKind, providerKind management.Kind
		variant                 modelprotocol.APIVariant
		slug, options           string
		wantErr                 bool
	} {
		return struct {
			modelKind, providerKind management.Kind
			variant                 modelprotocol.APIVariant
			slug, options           string
			wantErr                 bool
		}{management.Tenant, management.Cluster, modelprotocol.APIVariantOpenRouter, slug, options, wantErr}
	}
	cases := map[string]struct {
		modelKind, providerKind management.Kind
		variant                 modelprotocol.APIVariant
		slug, options           string
		wantErr                 bool
	}{
		"free variant":         shared("qwen/qwen3-coder-plus:free", `{}`, true),
		"free variant chained": shared("qwen/qwen3-coder-plus:nitro:free", `{}`, true),
		"free router":          shared("openrouter/free", `{}`, true),
		"online variant":       shared("qwen/qwen3-coder-plus:online", `{}`, true),
		"preset model":         shared("@preset/shared-thing", `{}`, true),
		"preset on a model":    shared("openai/gpt-5.6@preset/shared-thing", `{}`, true),
		"routing variant":      shared("qwen/qwen3-coder-plus:nitro", `{}`, false),
		"paid router":          shared("openrouter/auto", `{}`, false),
		"alias":                shared("~anthropic/claude-sonnet-latest", `{}`, false),
		"provider pin":         shared("moonshotai/kimi-k3", `{"provider":{"only":["moonshotai"]}}`, false),
		"paid fallback":        shared("qwen/qwen3-coder-plus", `{"models":["qwen/qwen3-max"],"route":"fallback"}`, false),
		"free fallback":        shared("qwen/qwen3-coder-plus", `{"models":["openrouter/free"]}`, true),
		"online fallback":      shared("qwen/qwen3-coder-plus", `{"models":["qwen/qwen3-max:online"]}`, true),
		"end-user identity":    shared("qwen/qwen3-coder-plus", `{"user":"someone-else"}`, true),
		"web plugin":           shared("qwen/qwen3-coder-plus", `{"plugins":[{"id":"web"}]}`, true),
		"web search options": shared("qwen/qwen3-coder-plus", `{"web_search_options":{"search_context_size":"low"}}`,
			true),
		"preset option":       shared("qwen/qwen3-coder-plus", `{"preset":"shared-thing"}`, true),
		"unclassified option": shared("qwen/qwen3-coder-plus", `{"future_knob":true}`, true),
		"tenant-scoped options": shared("qwen/qwen3-coder-plus",
			`{"temperature":0.2,"transforms":[],"session_id":"mine"}`, false),
		"tenant's own provider": {
			management.Tenant, management.Tenant, modelprotocol.APIVariantOpenRouter,
			"openrouter/free", `{"user":"x","plugins":[{"id":"web"}]}`, false,
		},
		"cluster model on shared provider": {
			management.Cluster, management.Cluster, modelprotocol.APIVariantOpenRouter,
			"qwen/qwen3-coder-plus:free", `{"user":"x"}`, false,
		},
		"bedrock version suffix": {
			management.Tenant, management.Cluster, modelprotocol.APIVariantBedrock,
			"anthropic.claude-sonnet-4-5-20250929-v1:0", `{}`, false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := validateTenantModelOnClusterProvider(tc.modelKind, tc.providerKind, tc.variant, tc.slug,
				json.RawMessage(tc.options))
			if tc.wantErr != (err != nil) || (err != nil && !errors.Is(err, storeerr.ErrInvalidModelProviderConfig)) {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}

func TestSharedOpenRouterSlugs(t *testing.T) {
	body, err := os.ReadFile("../../../testdata/shared-openrouter-slugs.json")
	require.NoError(t, err)
	var cases struct{ Allowed, Restricted []string }
	require.NoError(t, json.Unmarshal(body, &cases))
	validate := func(slug string) error {
		return validateTenantModelOnClusterProvider(
			management.Tenant, management.Cluster, modelprotocol.APIVariantOpenRouter, slug, nil,
		)
	}
	for _, slug := range cases.Allowed {
		require.NoError(t, validate(slug), slug)
	}
	for _, slug := range cases.Restricted {
		require.ErrorContains(t, validate(slug), "your own API key", slug)
	}
}

func TestReconciliationOutputCapacityComparisonRemainsStrict(t *testing.T) {
	input := normalizeCreateConfiguredModelInput(CreateConfiguredModelInput{
		ModelProviderConfigID: uuid.New(),
		Name:                  "model",
		ProviderModelSlug:     "model",
		ContextWindowTokens:   128000,
	})
	record := ConfiguredModelRecord{
		ModelProviderConfigID: input.ModelProviderConfigID,
		Name:                  input.Name,
		ProviderModelSlug:     input.ProviderModelSlug,
		ContextWindowTokens:   input.ContextWindowTokens,
		SupportsTools:         true,
	}
	require.True(t, sameConfiguredModelIntent(record, input), "equal unknown capacities differ")
	record.MaxOutputTokens = new(64000)
	require.False(t, sameConfiguredModelIntent(record, input), "reconciliation ignored desired unknown capacity")
	input.MaxOutputTokens = new(64000)
	require.True(t, sameConfiguredModelIntent(record, input), "equal known capacities differ")
	record.MaxOutputTokens = nil
	require.False(t, sameConfiguredModelIntent(record, input), "reconciliation ignored desired known capacity")
}

func TestUnknownCapacityPreservesOverrideAllowances(t *testing.T) {
	for _, tc := range []struct {
		name                                       string
		capacity, projectAllowance, agentAllowance *int
		wantAllowance                              *int
		invalid                                    bool
	}{
		{name: "project allowance", projectAllowance: new(32000), wantAllowance: new(32000)},
		{name: "agent allowance", agentAllowance: new(48000), wantAllowance: new(48000)},
		{name: "project capacity", capacity: new(64000)},
		{
			name:             "agent overrides project default",
			capacity:         new(64000),
			projectAllowance: new(32000),
			agentAllowance:   new(48000),
			wantAllowance:    new(48000),
		},
		{name: "project capacity exhausts context", capacity: new(100000), invalid: true},
		{name: "project allowance exhausts context", projectAllowance: new(100000), invalid: true},
		{name: "agent allowance exhausts context", agentAllowance: new(100000), invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			revision := ConfiguredModelRevisionRecord{ContextWindowTokens: 100000, ProviderModelSlug: "custom-model"}
			effective, err := EffectiveConfiguredModelRevisionForProjectGrant(
				modelprotocol.APIFormatAnthropicMessages,
				revision,
				ProjectModelGrantRecord{
					MaxOutputTokens:        tc.capacity,
					DefaultMaxOutputTokens: tc.projectAllowance,
				},
			)
			if err == nil {
				effective, err = EffectiveConfiguredModelRevisionForAgentOptions(
					modelprotocol.APIFormatAnthropicMessages,
					effective,
					agentconfig.ModelOverrides{DefaultMaxOutputTokens: tc.agentAllowance},
				)
			}
			if tc.invalid {
				require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "invalid allowance error=%v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "", cmp.Diff(tc.capacity, effective.MaxOutputTokens), "capacity (-want +got)")
			require.Equal(t, "", cmp.Diff(tc.wantAllowance, effective.DefaultMaxOutputTokens), "allowance (-want +got)")
			require.Equal(t, 100000, effective.ContextWindowTokens, "context")
		})
	}
}

func TestCapacityIncreasePreservesNarrowedContextOverrides(t *testing.T) {
	for _, level := range []string{"project", "agent", "both"} {
		for _, allowance := range []struct {
			name    string
			value   *int
			invalid bool
		}{
			{name: "capacity only"},
			{name: "fitting inherited default", value: new(4000)},
			{name: "inherited default exhausts context", value: new(32000), invalid: true},
		} {
			t.Run(level+"/"+allowance.name, func(t *testing.T) {
				for _, capacity := range []int{8192, 64000} {
					if allowance.invalid && capacity == 8192 {
						continue // The source default itself must fit the source capacity.
					}
					revision := ConfiguredModelRevisionRecord{
						ContextWindowTokens: 128000, MaxOutputTokens: new(capacity),
						DefaultMaxOutputTokens: allowance.value,
					}
					grant := ProjectModelGrantRecord{}
					overrides := agentconfig.ModelOverrides{}
					if level != "agent" {
						grant.ContextWindowTokens = new(32000)
					}
					if level != "project" {
						overrides.ContextWindowTokens = new(32000)
					}
					effective, err := EffectiveConfiguredModelRevisionForProjectGrant(
						modelprotocol.APIFormatAnthropicMessages, revision, grant,
					)
					if err == nil {
						effective, err = EffectiveConfiguredModelRevisionForAgentOptions(
							modelprotocol.APIFormatAnthropicMessages, effective, overrides,
						)
					}
					if allowance.invalid {
						require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "inherited allowance error=%v", err)
						continue
					}
					require.NoError(t, err, "capacity=%d", capacity)
					require.Equal(t, 32000, effective.ContextWindowTokens, "capacity=%d", capacity)
					require.Equal(t, "", cmp.Diff(new(capacity), effective.MaxOutputTokens), "capacity (-want +got)")
					require.Empty(t, cmp.Diff(allowance.value, effective.DefaultMaxOutputTokens), "capacity=%d", capacity)
				}
			})
		}
	}
}

func TestAcceptedReasoningEfforts(t *testing.T) {
	tests := []struct {
		name      string
		apiFormat modelprotocol.APIFormat
		supported []string
		want      []string
	}{
		{
			name:      "listed efforts win",
			apiFormat: modelprotocol.APIFormatAnthropicMessages,
			supported: []string{"low", "high"},
			want:      []string{"low", "high"},
		},
		{
			name:      "anthropic messages narrows an empty list",
			apiFormat: modelprotocol.APIFormatAnthropicMessages,
			want:      []string{"low", "medium", "high", "xhigh", "max"},
		},
		{name: "openai responses accepts any effort", apiFormat: modelprotocol.APIFormatOpenAIResponses},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, acceptedReasoningEfforts(tt.apiFormat, tt.supported))
		})
	}
}
