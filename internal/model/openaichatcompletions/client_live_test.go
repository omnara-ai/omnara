//go:build live

package openaichatcompletions

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/stretchr/testify/require"
)

func TestLiveOpenAIChatCompletionsText(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	require.NotEmpty(t, apiKey, "OPENAI_API_KEY is required for live OpenAI Chat Completions test")
	runLiveChatCompletionsText(t, Client{
		Auth:              route.BearerToken{Token: apiKey},
		BaseURL:           os.Getenv("OPENAI_BASE_URL"),
		EndpointPath:      modelstore.DefaultModelProviderEndpointPath(modelprotocol.APIFormatOpenAIChatCompletions),
		ProviderModelSlug: modeltest.LiveOpenAIProviderModelSlug,
	}, model.RequestPolicy{MaxOutputTokens: 64, CacheRetention: model.CacheRetentionLong})
}

func TestLiveOpenRouterChatCompletionsText(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY"))
	require.NotEmpty(t, apiKey, "OPENROUTER_API_KEY is required for live OpenRouter Chat Completions test")

	// This account/model matrix must exercise both OpenRouter shared capacity and BYOK.
	var sawBYOK, sawNonBYOK bool
	for _, tc := range []struct {
		name              string
		providerModelSlug string
		apiVariantOptions json.RawMessage
	}{
		{
			name:              "z-ai",
			providerModelSlug: modeltest.LiveOpenRouterProviderModelSlug,
			apiVariantOptions: json.RawMessage(`{"reasoning":{"enabled":false}}`),
		},
		{
			name:              "openai",
			providerModelSlug: "openai/" + modeltest.LiveOpenAIProviderModelSlug,
			apiVariantOptions: json.RawMessage(`{}`),
		},
		{
			name:              "mistral",
			providerModelSlug: "mistralai/ministral-3b-2512",
			apiVariantOptions: json.RawMessage(`{}`),
		},
		{
			name:              "anthropic",
			providerModelSlug: "anthropic/" + modeltest.LiveAnthropicProviderModelSlug,
			apiVariantOptions: json.RawMessage(`{}`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpClient, responseCapture := newLiveOpenRouterResponseCapture()
			response := runLiveChatCompletionsText(t, Client{
				Auth:              liveOpenRouterAuth(apiKey),
				BaseURL:           liveOpenRouterBaseURL(),
				EndpointPath:      modelstore.DefaultModelProviderEndpointPath(modelprotocol.APIFormatOpenAIChatCompletions),
				ProviderModelSlug: tc.providerModelSlug,
				HTTPClient:        httpClient,
				APIVariant:        modelprotocol.APIVariantOpenRouter,
				APIVariantOptions: tc.apiVariantOptions,
			}, model.RequestPolicy{MaxOutputTokens: 64})
			isBYOK := assertLiveOpenRouterReportedCost(t, response.ProviderReportedCostUSD, responseCapture)
			if isBYOK != nil {
				sawBYOK = sawBYOK || *isBYOK
				sawNonBYOK = sawNonBYOK || !*isBYOK
			}
		})
	}
	require.True(t, sawBYOK,
		"live OpenRouter account/model matrix must exercise both accounting routes; check BYOK apps or refresh the hardcoded models")
	require.True(t, sawNonBYOK,
		"live OpenRouter account/model matrix must exercise both accounting routes; check BYOK apps or refresh the hardcoded models")
}

func liveOpenRouterAuth(apiKey string) route.Chain {
	return route.Chain{
		route.BearerToken{Token: apiKey},
		route.Headers{"HTTP-Referer": "https://omnara.com", "X-OpenRouter-Title": "Omnara Live Test"},
	}
}

func TestLiveOpenRouterChatCompletionsSettings(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY"))
	require.NotEmpty(t, apiKey, "OPENROUTER_API_KEY is required for live OpenRouter Chat Completions settings test")
	runLiveChatCompletionsText(t, Client{
		Auth:              liveOpenRouterAuth(apiKey),
		BaseURL:           liveOpenRouterBaseURL(),
		EndpointPath:      modelstore.DefaultModelProviderEndpointPath(modelprotocol.APIFormatOpenAIChatCompletions),
		ProviderModelSlug: modeltest.LiveOpenRouterProviderModelSlug,
		APIVariant:        modelprotocol.APIVariantOpenRouter,
		APIVariantOptions: json.RawMessage(
			`{"provider":{"sort":"price"},"temperature":0,"reasoning":{"enabled":false}}`,
		),
	}, model.RequestPolicy{MaxOutputTokens: 128, CacheRetention: model.CacheRetentionShort})
}

func TestLiveOpenRouterChatCompletionsStreamText(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY"))
	require.NotEmpty(t, apiKey, "OPENROUTER_API_KEY is required for live OpenRouter Chat Completions stream test")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	token := liveChatCompletionsToken()
	client := Client{
		Auth:              liveOpenRouterAuth(apiKey),
		BaseURL:           liveOpenRouterBaseURL(),
		EndpointPath:      modelstore.DefaultModelProviderEndpointPath(modelprotocol.APIFormatOpenAIChatCompletions),
		ProviderModelSlug: modeltest.LiveOpenRouterProviderModelSlug,
		APIVariant:        modelprotocol.APIVariantOpenRouter,
		APIVariantOptions: json.RawMessage(`{"reasoning":{"enabled":false}}`),
	}
	prepared, err := client.Prepare(ctx, model.PrepareInput{
		Context: modelcontext.Bundle{
			SafetyIdentifier: modeltest.LiveSafetyIdentifier,
			SystemPrompt:     "Follow the user response format exactly.",
			Messages: []modelcontext.Message{{
				Sequence: 1,
				Role:     modelprotocol.RoleUser,
				Content:  liveTextContent(t, "Reply with exactly this token and no extra words: "+token),
			}},
		},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	})
	require.NoError(t, err, "prepare live OpenRouter streaming request")
	modeltest.RequireSafetyIdentifier(t, prepared.Body)
	sink := &chatRecordingSink{}
	resp, err := client.Respond(ctx, model.Request{ProviderRequest: prepared.Body, DeltaSink: sink})
	require.NoError(t, err, "live OpenRouter streaming response")
	require.NotEmpty(t, strings.TrimSpace(resp.ID), "live streaming response id is empty: %+v", resp)
	require.Contains(t, resp.Text(), token, "live streaming response text")
	require.NotEqual(t, 0, resp.Usage.InputTokens.Count, "live streaming response usage not populated: %+v", resp.Usage)
	require.NotEqual(t, 0, resp.Usage.OutputTokens.Count, "live streaming response usage not populated: %+v", resp.Usage)
	require.NotEmpty(t, resp.ProviderReportedCostUSD, "live OpenRouter streaming response did not report cost")
	var streamedText strings.Builder
	for _, event := range sink.events {
		if event.Kind == model.StreamEventTextDelta {
			streamedText.WriteString(event.Delta)
		}
	}
	require.Contains(t, streamedText.String(), token, "streamed text")
	if len(sink.events) == 0 || sink.events[len(sink.events)-1].Kind != model.StreamEventMessageStop {
		t.Fatalf("expected terminal message stop event, got %+v", sink.events)
	}
}

func TestLiveOpenRouterChatCompletionsToolCall(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY"))
	require.NotEmpty(t, apiKey, "OPENROUTER_API_KEY is required for live OpenRouter Chat Completions tool test")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	token := liveChatCompletionsToken()
	supportsTools := true
	client := Client{
		Auth:              liveOpenRouterAuth(apiKey),
		BaseURL:           liveOpenRouterBaseURL(),
		EndpointPath:      modelstore.DefaultModelProviderEndpointPath(modelprotocol.APIFormatOpenAIChatCompletions),
		ProviderModelSlug: modeltest.LiveOpenRouterProviderModelSlug,
		APIVariant:        modelprotocol.APIVariantOpenRouter,
		APIVariantOptions: json.RawMessage(`{"provider":{"sort":"price"}}`),
	}
	prepared, err := client.Prepare(ctx, model.PrepareInput{
		Context: modelcontext.Bundle{
			SafetyIdentifier: modeltest.LiveSafetyIdentifier,
			SystemPrompt:     "Use tools exactly when the user asks for a tool call.",
			Messages: []modelcontext.Message{{
				Sequence: 1,
				Role:     modelprotocol.RoleUser,
				Content: liveTextContent(t,
					"Call the record_token tool exactly once with token "+token+". Do not answer in text."),
			}},
			ToolSpecs: []modelcontext.ToolSpec{{
				Name:        "record_token",
				Description: "Records the exact token requested by the user.",
				InputSchema: json.RawMessage(
					`{"type":"object","additionalProperties":false,"properties":{"token":{"type":"string"}},"required":["token"]}`,
				),
			}},
		},
		Policy: model.RequestPolicy{MaxOutputTokens: 128, SupportsTools: &supportsTools},
	})
	require.NoError(t, err, "prepare live OpenRouter tool request")
	modeltest.RequireSafetyIdentifier(t, prepared.Body)
	resp, err := client.Respond(ctx, model.Request{ProviderRequest: prepared.Body})
	require.NoError(t, err, "live OpenRouter tool response")
	calls := resp.ToolCalls()
	if len(calls) == 0 {
		t.Fatalf("live OpenRouter response did not include a tool call: %+v text=%q", resp, resp.Text())
	}
	require.Equal(t, "record_token", calls[0].Name, "live OpenRouter tool name calls=%+v", calls)
	if !strings.Contains(string(calls[0].Input), token) {
		t.Fatalf("live OpenRouter tool input %s does not contain token %q", calls[0].Input, token)
	}
}

func runLiveChatCompletionsText(t *testing.T, client Client, policy model.RequestPolicy) model.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	token := liveChatCompletionsToken()
	prompt := "Reply with exactly this token and no extra words: " + token
	prepared, err := client.Prepare(ctx, model.PrepareInput{
		Context: modelcontext.Bundle{
			SafetyIdentifier: modeltest.LiveSafetyIdentifier,
			SystemPrompt:     "Follow the user response format exactly.",
			Messages: []modelcontext.Message{{
				Sequence: 1,
				Role:     modelprotocol.RoleUser,
				Content:  liveTextContent(t, prompt),
			}},
		},
		Policy: policy,
	})
	require.NoError(t, err, "prepare live chat completions request")
	modeltest.RequireSafetyIdentifier(t, prepared.Body)
	resp, err := client.Respond(ctx, model.Request{ProviderRequest: prepared.Body})
	require.NoError(t, err, "live chat completions response")
	require.NotEmpty(t, strings.TrimSpace(resp.ID), "live response id is empty: %+v", resp)
	require.Contains(t, resp.Text(), token, "live response text")
	require.NotEqual(t, 0, resp.Usage.InputTokens.Count, "live response usage not populated: %+v", resp.Usage)
	require.NotEqual(t, 0, resp.Usage.OutputTokens.Count, "live response usage not populated: %+v", resp.Usage)
	if client.APIVariant == modelprotocol.APIVariantOpenRouter && resp.ProviderReportedCostUSD == "" {
		t.Fatal("live OpenRouter response did not report cost")
	}
	return resp
}

func liveTextContent(t *testing.T, text string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal([]map[string]string{{"type": "text", "text": text}})
	require.NoError(t, err, "marshal live text content")
	return raw
}

func liveChatCompletionsToken() string {
	stamp := time.Now().UTC().Format("20060102T150405.000000000")
	return "OMNARA_LIVE_CHAT_" + stamp
}

func liveOpenRouterBaseURL() string {
	if baseURL := os.Getenv("OPENROUTER_BASE_URL"); baseURL != "" {
		return baseURL
	}
	return "https://openrouter.ai/api/v1"
}
