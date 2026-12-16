//go:build live

package model_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/anthropicmessages"
	"github.com/omnara-ai/omnara/internal/model/geminigeneratecontent"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
)

func TestLiveAnthropicReasoningEffort(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY"))
	if apiKey == "" {
		t.Skip("ANTHROPIC_API_KEY is not set")
	}
	client := func(apiVariantOptions string) anthropicmessages.Client {
		return anthropicmessages.Client{
			Auth:              route.HeaderAuth{Header: "x-api-key", Value: apiKey},
			BaseURL:           os.Getenv("ANTHROPIC_BASE_URL"),
			EndpointPath:      modelstore.DefaultModelProviderEndpointPath(modelprotocol.APIFormatAnthropicMessages),
			ProviderModelSlug: modeltest.LiveAnthropicProviderModelSlug,
			APIVariantOptions: json.RawMessage(apiVariantOptions),
		}
	}

	// Claude 5+ models think by default, so the adapter always spells out
	// adaptive thinking with server-side dropping of prefix-mismatched blocks.
	const adaptiveThinking = `{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"drop_block"}}`
	for _, effort := range []string{"", "low", "high"} {
		name := "effort " + effort
		if effort == "" {
			name = "provider default effort"
		}
		t.Run(name, func(t *testing.T) {
			prepared, response := liveReasoningRespond(t, client(""), effort,
				"What is 17 * 23? Reply with only the number.")
			requireLiveReasoningRequest(t, prepared, effort, adaptiveThinking)
			require.Contains(t, response.Text(), "391", "response text")
			t.Logf("reasoning parts=%d usage=%+v", liveReasoningParts(response), response.Usage)
		})
	}

	t.Run("effort keeps api variant options", func(t *testing.T) {
		apiVariantOptions := `{
			"output_config": {
				"effort": "max",
				"format": {
					"type": "json_schema",
					"schema": {
						"type": "object",
						"properties": {"product": {"type": "integer"}},
						"required": ["product"],
						"additionalProperties": false
					}
				}
			}
		}`
		prepared, response := liveReasoningRespond(t, client(apiVariantOptions), "low", "What is 17 * 23?")
		requireLiveReasoningRequest(t, prepared, "low", adaptiveThinking)
		// The provider only returns schema-shaped JSON when output_config.format
		// survived alongside the adapter-owned effort.
		var answer struct {
			Product *int `json:"product"`
		}
		if err := json.Unmarshal([]byte(response.Text()), &answer); err != nil || answer.Product == nil {
			t.Fatalf("response text = %q, want JSON matching the output_config.format schema (%v)", response.Text(), err)
		}
		require.Equal(t, 391, *answer.Product, "product")
	})

	t.Run("effort keeps api variant thinking", func(t *testing.T) {
		prepared, response := liveReasoningRespond(
			t,
			client(`{"thinking":{"type":"adaptive","display":"summarized"}}`),
			"high",
			"How many positive integers below 1000 are divisible by 7 but not by 11? "+
				"Reply with only the number.",
		)
		requireLiveReasoningRequest(t, prepared, "high",
			`{"type":"adaptive","display":"summarized","block_binding":{"prefix_mismatch_behavior":"drop_block"}}`)
		require.Contains(t, response.Text(), "130", "response text")
		t.Logf("reasoning parts=%d usage=%+v", liveReasoningParts(response), response.Usage)
	})
}

func TestLiveGeminiReasoningEffort(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	if apiKey == "" {
		t.Skip("GEMINI_API_KEY is not set")
	}
	client := geminigeneratecontent.Client{
		Auth:              route.HeaderAuth{Header: "x-goog-api-key", Value: apiKey},
		BaseURL:           os.Getenv("GEMINI_BASE_URL"),
		EndpointPath:      modelstore.DefaultModelProviderEndpointPath(modelprotocol.APIFormatGeminiGenerateContent),
		ProviderModelSlug: modeltest.LiveGeminiProviderModelSlug,
		ModelCapabilities: model.Capabilities{SupportsReasoning: true},
	}
	for _, effort := range []string{"", "low", "high"} {
		name := "effort " + effort
		if effort == "" {
			name = "provider default effort"
		}
		t.Run(name, func(t *testing.T) {
			_, response := liveReasoningRespond(t, client, effort, "What is 17 * 23? Reply with only the number.")
			require.Contains(t, response.Text(), "391", "response text")
			t.Logf("reasoning parts=%d usage=%+v", liveReasoningParts(response), response.Usage)
		})
	}
}

func liveReasoningRespond(
	t *testing.T,
	client model.Client,
	effort string,
	prompt string,
) (model.PreparedRequest, model.Response) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	supportsReasoning := true
	prepared, err := client.Prepare(ctx, model.PrepareInput{
		Context: modelcontext.Bundle{
			SafetyIdentifier: modeltest.LiveSafetyIdentifier,
			AgentID:          uuid.New(),
			SystemPrompt:     "You are a careful arithmetic assistant.",
			Messages:         []modelcontext.Message{liveTextMessage(modelprotocol.RoleUser, 10, prompt)},
		},
		Policy: model.RequestPolicy{
			MaxOutputTokens:   4096,
			SupportsReasoning: &supportsReasoning,
			ReasoningEffort:   effort,
		},
	})
	require.NoError(t, err, "prepare")
	if client.APIFormat() != modelprotocol.APIFormatGeminiGenerateContent {
		modeltest.RequireSafetyIdentifier(t, prepared.Body)
	}
	response, err := client.Respond(ctx, model.Request{ProviderRequest: prepared.Body})
	require.NoError(t, err, "respond request: %s", prepared.Body)
	return prepared, response
}

func requireLiveReasoningRequest(
	t *testing.T,
	prepared model.PreparedRequest,
	effort string,
	wantThinking string,
) {
	t.Helper()
	var body map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(prepared.Body, &body), "decode request")
	if effort == "" {
		outputConfig, ok := body["output_config"]
		require.False(t, ok, "output_config = %s, want the provider default effort", outputConfig)
	} else {
		var outputConfig struct {
			Effort string `json:"effort"`
		}
		if err := json.Unmarshal(body["output_config"], &outputConfig); err != nil || outputConfig.Effort != effort {
			t.Fatalf("output_config = %s, want effort %q", body["output_config"], effort)
		}
	}
	require.JSONEq(t, wantThinking, string(body["thinking"]), "thinking")
}

func liveReasoningParts(response model.Response) int {
	count := 0
	for _, part := range response.Content {
		if part.Type == model.ResponsePartTypeReasoning {
			count++
		}
	}
	return count
}
