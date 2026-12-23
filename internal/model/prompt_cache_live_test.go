//go:build live

package model_test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/anthropicmessages"
	"github.com/omnara-ai/omnara/internal/model/geminiinteractions"
	"github.com/omnara-ai/omnara/internal/model/openaichatcompletions"
	"github.com/omnara-ai/omnara/internal/model/openairesponses"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
)

type livePromptCacheRoute struct {
	name         string
	keyEnv       string
	client       func(apiKey string) model.Client
	geminiClient func(ctx context.Context) (model.Client, error)
	writesCache  bool
}

func livePromptCacheRoutes() []livePromptCacheRoute {
	openRouterAuth := func(apiKey string) route.Auth {
		return route.Chain{
			route.BearerToken{Token: apiKey},
			route.Headers{"HTTP-Referer": "https://omnara.com", "X-OpenRouter-Title": "Omnara Live Test"},
		}
	}
	openRouterBaseURL := os.Getenv("OPENROUTER_BASE_URL")
	if openRouterBaseURL == "" {
		openRouterBaseURL = "https://openrouter.ai/api/v1"
	}
	return []livePromptCacheRoute{
		{
			name: "anthropic", keyEnv: "ANTHROPIC_API_KEY", writesCache: true,
			client: func(apiKey string) model.Client {
				return anthropicmessages.Client{
					Auth:              route.HeaderAuth{Header: "x-api-key", Value: apiKey},
					BaseURL:           os.Getenv("ANTHROPIC_BASE_URL"),
					EndpointPath:      modelstore.DefaultModelProviderEndpointPath(modelprotocol.APIFormatAnthropicMessages),
					ProviderModelSlug: modeltest.LiveAnthropicProviderModelSlug,
				}
			},
		},
		{
			name: "openrouter claude", keyEnv: "OPENROUTER_API_KEY", writesCache: true,
			client: func(apiKey string) model.Client {
				return openaichatcompletions.Client{
					Auth:              openRouterAuth(apiKey),
					BaseURL:           openRouterBaseURL,
					EndpointPath:      modelstore.DefaultModelProviderEndpointPath(modelprotocol.APIFormatOpenAIChatCompletions),
					ProviderModelSlug: "anthropic/" + modeltest.LiveAnthropicProviderModelSlug,
					APIVariant:        modelprotocol.APIVariantOpenRouter,
				}
			},
		},
		{
			name: "openrouter qwen", keyEnv: "OPENROUTER_API_KEY", writesCache: true,
			client: func(apiKey string) model.Client {
				return openaichatcompletions.Client{
					Auth:              openRouterAuth(apiKey),
					BaseURL:           openRouterBaseURL,
					EndpointPath:      modelstore.DefaultModelProviderEndpointPath(modelprotocol.APIFormatOpenAIChatCompletions),
					ProviderModelSlug: "qwen/qwen3-coder-flash",
					APIVariant:        modelprotocol.APIVariantOpenRouter,
				}
			},
		},
		{
			name: "openrouter automatic", keyEnv: "OPENROUTER_API_KEY",
			client: func(apiKey string) model.Client {
				return openaichatcompletions.Client{
					Auth:              openRouterAuth(apiKey),
					BaseURL:           openRouterBaseURL,
					EndpointPath:      modelstore.DefaultModelProviderEndpointPath(modelprotocol.APIFormatOpenAIChatCompletions),
					ProviderModelSlug: modeltest.LiveOpenRouterProviderModelSlug,
					APIVariant:        modelprotocol.APIVariantOpenRouter,
					APIVariantOptions: json.RawMessage(`{"reasoning":{"enabled":false}}`),
				}
			},
		},
		{
			name: "openai responses", keyEnv: "OPENAI_API_KEY",
			client: func(apiKey string) model.Client {
				return openairesponses.Client{
					Auth:              route.BearerToken{Token: apiKey},
					BaseURL:           os.Getenv("OPENAI_BASE_URL"),
					EndpointPath:      modelstore.DefaultModelProviderEndpointPath(modelprotocol.APIFormatOpenAIResponses),
					ProviderModelSlug: modeltest.LiveOpenAIProviderModelSlug,
				}
			},
		},
		{
			name: "openai chat", keyEnv: "OPENAI_API_KEY",
			client: func(apiKey string) model.Client {
				return openaichatcompletions.Client{
					Auth:              route.BearerToken{Token: apiKey},
					BaseURL:           os.Getenv("OPENAI_BASE_URL"),
					EndpointPath:      modelstore.DefaultModelProviderEndpointPath(modelprotocol.APIFormatOpenAIChatCompletions),
					ProviderModelSlug: modeltest.LiveOpenAIProviderModelSlug,
				}
			},
		},
		{
			name: "gemini",
			geminiClient: func(ctx context.Context) (model.Client, error) {
				client, err := liveGeminiClient(ctx)
				if err != nil {
					return nil, err
				}
				client.ModelCapabilities = model.Capabilities{SupportsReasoning: true}
				return client, nil
			},
		},
	}
}

// liveGeminiClient prefers GEMINI_API_KEY with the endpoint and auth of the app's
// Gemini preset, and falls back to Google Application Default Credentials.
func liveGeminiClient(ctx context.Context) (geminiinteractions.Client, error) {
	if apiKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY")); apiKey != "" {
		return geminiinteractions.Client{
			Auth:         route.HeaderAuth{Header: "x-goog-api-key", Value: apiKey},
			BaseURL:      "https://generativelanguage.googleapis.com/v1",
			EndpointPath: modelstore.DefaultModelProviderEndpointPath(modelprotocol.APIFormatGeminiInteractions),
			ProviderModelSlug: cmp.Or(
				strings.TrimSpace(os.Getenv("GEMINI_LIVE_MODEL")),
				modeltest.LiveGeminiProviderModelSlug,
			),
		}, nil
	}
	adc, err := modeltest.ResolveLiveGeminiADC(ctx)
	if err != nil {
		return geminiinteractions.Client{}, err
	}
	return geminiinteractions.Client{
		Auth:              adc.Auth(),
		BaseURL:           adc.BaseURL,
		EndpointPath:      adc.EndpointPath,
		ProviderModelSlug: adc.ModelSlug,
	}, nil
}

func TestLivePromptCacheSecondTurnReadsTheFirstTurnsPrefix(t *testing.T) {
	for _, r := range livePromptCacheRoutes() {
		t.Run(r.name, func(t *testing.T) {
			var client model.Client
			if r.geminiClient != nil {
				var err error
				client, err = r.geminiClient(context.Background())
				if err != nil {
					t.Skipf("neither GEMINI_API_KEY nor Google ADC is configured: %v", err)
				}
			} else {
				apiKey := strings.TrimSpace(os.Getenv(r.keyEnv))
				if apiKey == "" {
					t.Skipf("%s is not set", r.keyEnv)
				}
				client = r.client(apiKey)
			}
			var first, second model.Response
			for attempt := range 3 {
				first, second = liveConversationPair(t, client)
				if second.Usage.CacheReadTokens.Count > 0 {
					break
				}
				if attempt < 2 {
					time.Sleep(3 * time.Second) //nolint:omnaralint // provider cache propagation has no notification API
				}
			}
			if r.writesCache && first.Usage.CacheWriteTokens.Count == 0 {
				t.Fatalf("first turn wrote nothing to the cache: %+v", first.Usage)
			}
			require.NotEqual(t, 0, second.Usage.CacheReadTokens.Count, "second turn read nothing from the cache: %+v",
				second.Usage)
			if r.writesCache && second.Usage.CacheReadTokens.Count < first.Usage.CacheWriteTokens.Count {
				t.Fatalf("second turn reused less than the first turn's prefix: first=%+v second=%+v", first.Usage, second.Usage)
			}
			if client.ModelAPIVariant() == modelprotocol.APIVariantOpenRouter &&
				second.ProviderMetadata.OpenRouter.Provider == "" {
				t.Fatalf("openrouter response did not report the serving provider: %+v", second.ProviderMetadata)
			}
			t.Logf("first=%+v second=%+v", first.Usage, second.Usage)
		})
	}
}

func liveConversationPair(t *testing.T, client model.Client) (model.Response, model.Response) {
	t.Helper()
	ruleCount := 160
	if client.APIFormat() == modelprotocol.APIFormatGeminiInteractions {
		ruleCount = 400
	}
	bundle := modelcontext.Bundle{
		SafetyIdentifier: modeltest.LiveSafetyIdentifier,
		AgentID:          uuid.New(),
		SystemPrompt:     liveStableSystemPrompt(ruleCount),
		Messages: []modelcontext.Message{
			liveTextMessage(modelprotocol.RoleUser, 10, "Reply with the single word ready."),
		},
	}
	first := liveRespond(t, client, bundle)
	bundle.Messages = append(bundle.Messages, liveTextMessage(modelprotocol.RoleAssistant, 20, first.Text()),
		liveTextMessage(modelprotocol.RoleUser, 30, "Reply with the single word again."))
	return first, liveRespond(t, client, bundle)
}

func liveRespond(t *testing.T, client model.Client, bundle modelcontext.Bundle) model.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	policy := model.RequestPolicy{MaxOutputTokens: 16}
	if client.APIFormat() == modelprotocol.APIFormatGeminiInteractions {
		policy.MaxOutputTokens = 256
		policy.ReasoningEffort = "low"
	}
	prepared, err := client.Prepare(ctx, model.PrepareInput{
		Context: bundle,
		Policy:  policy,
	})
	require.NoError(t, err, "prepare")
	if client.APIFormat() != modelprotocol.APIFormatGeminiInteractions {
		modeltest.RequireSafetyIdentifier(t, prepared.Body)
	}
	response, err := client.Respond(ctx, model.Request{ProviderRequest: prepared.Body})
	require.NoError(t, err, "respond")
	return response
}

func liveStableSystemPrompt(ruleCount int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Run %s. You are a terse assistant that answers with exactly one word.\n", uuid.NewString())
	for index := range ruleCount {
		fmt.Fprintf(&b, "Rule %d: keep every answer to a single word and never explain your reasoning.\n", index)
	}
	return b.String()
}

func liveTextMessage(role modelprotocol.MessageRole, sequence int64, text string) modelcontext.Message {
	content, err := json.Marshal([]map[string]string{{"type": "text", "text": text}})
	if err != nil {
		panic(err)
	}
	return modelcontext.Message{Role: role, Sequence: sequence, Content: content}
}
