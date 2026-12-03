package compaction

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/anthropicmessages"
	"github.com/omnara-ai/omnara/internal/model/openaichatcompletions"
	"github.com/omnara-ai/omnara/internal/model/openairesponses"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

func TestCompactionPolicyPreservesResolvedReasoningAtProviderWireBoundary(t *testing.T) {
	highReasoning := model.Capabilities{
		ContextWindowTokens:    200_000,
		MaxOutputTokens:        new(64_000),
		DefaultMaxOutputTokens: 2_048,
		SupportsReasoning:      true,
		DefaultReasoningEffort: "high",
		SupportedReasoningEfforts: []string{
			"high", "low",
		},
	}
	opaqueReasoning := highReasoning
	opaqueReasoning.DefaultReasoningEffort = "vendor-deep"
	opaqueReasoning.SupportedReasoningEfforts = []string{"vendor-fast", "vendor-deep"}
	explicitNone := highReasoning
	explicitNone.DefaultReasoningEffort = "none"
	explicitNone.SupportedReasoningEfforts = []string{"none", "high"}
	providerDefaultReasoning := highReasoning
	providerDefaultReasoning.DefaultReasoningEffort = ""
	nonReasoning := highReasoning
	nonReasoning.SupportsReasoning = false
	nonReasoning.DefaultReasoningEffort = ""
	nonReasoning.SupportedReasoningEfforts = nil
	tests := []struct {
		name             string
		client           model.Client
		outputField      string
		wantFields       map[string]string
		wantAbsentFields []string
	}{
		{
			name: "OpenAI Chat Completions",
			client: openaichatcompletions.Client{
				EndpointPath:      "/chat/completions",
				ProviderModelSlug: "gpt-test",
				ModelCapabilities: highReasoning,
			},
			outputField:      "max_completion_tokens",
			wantFields:       map[string]string{"reasoning_effort": `"high"`},
			wantAbsentFields: []string{"reasoning"},
		},
		{
			name: "OpenRouter Chat Completions",
			client: openaichatcompletions.Client{
				EndpointPath:      "/chat/completions",
				ProviderModelSlug: "openai/gpt-test",
				ModelCapabilities: opaqueReasoning,
				APIVariant:        modelprotocol.APIVariantOpenRouter,
			},
			outputField:      "max_completion_tokens",
			wantFields:       map[string]string{"reasoning": `{"effort":"vendor-deep"}`},
			wantAbsentFields: []string{"reasoning_effort"},
		},
		{
			name: "OpenAI Responses",
			client: openairesponses.Client{
				EndpointPath:      "/responses",
				ProviderModelSlug: "gpt-test",
				ModelCapabilities: highReasoning,
			},
			outputField:      "max_output_tokens",
			wantFields:       map[string]string{"reasoning": `{"effort":"high"}`},
			wantAbsentFields: []string{"reasoning_effort"},
		},
		{
			name: "explicit model-supported none option",
			client: openaichatcompletions.Client{
				EndpointPath:      "/chat/completions",
				ProviderModelSlug: "gpt-test",
				ModelCapabilities: explicitNone,
			},
			outputField:      "max_completion_tokens",
			wantFields:       map[string]string{"reasoning_effort": `"none"`},
			wantAbsentFields: []string{"reasoning"},
		},
		{
			name: "OpenRouter adapter reasoning option with no selected effort",
			client: openaichatcompletions.Client{
				EndpointPath:      "/chat/completions",
				ProviderModelSlug: "openai/gpt-test",
				ModelCapabilities: providerDefaultReasoning,
				APIVariant:        modelprotocol.APIVariantOpenRouter,
				APIVariantOptions: json.RawMessage(`{"reasoning":{"enabled":false}}`),
			},
			outputField:      "max_completion_tokens",
			wantFields:       map[string]string{"reasoning": `{"enabled":false}`},
			wantAbsentFields: []string{"reasoning_effort"},
		},
		{
			name: "reasoning-capable Responses model with provider default",
			client: openairesponses.Client{
				EndpointPath:      "/responses",
				ProviderModelSlug: "gpt-test",
				ModelCapabilities: providerDefaultReasoning,
			},
			outputField:      "max_output_tokens",
			wantAbsentFields: []string{"reasoning", "reasoning_effort"},
		},
		{
			name: "non-reasoning OpenAI Chat Completions model",
			client: openaichatcompletions.Client{
				EndpointPath:      "/chat/completions",
				ProviderModelSlug: "gpt-test",
				ModelCapabilities: nonReasoning,
			},
			outputField:      "max_completion_tokens",
			wantAbsentFields: []string{"reasoning", "reasoning_effort"},
		},
		{
			name: "non-reasoning Anthropic Messages model",
			client: anthropicmessages.Client{
				EndpointPath:      "/messages",
				ProviderModelSlug: "claude-test",
				ModelCapabilities: nonReasoning,
			},
			outputField:      "max_tokens",
			wantAbsentFields: []string{"reasoning", "reasoning_effort", "thinking"},
		},
		{
			name: "Anthropic adaptive thinking",
			client: anthropicmessages.Client{
				EndpointPath: "/messages", ProviderModelSlug: "claude-opus-5-5", ModelCapabilities: highReasoning,
				APIVariantOptions: json.RawMessage(`{"thinking":{"type":"adaptive"}}`),
			},
			outputField: "max_tokens",
			wantFields: map[string]string{
				"thinking": `{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"drop_block"}}`,
			},
		},
		{
			name: "Anthropic future thinking mode",
			client: anthropicmessages.Client{
				EndpointPath: "/messages", ProviderModelSlug: "claude-test", ModelCapabilities: highReasoning,
				APIVariantOptions: json.RawMessage(`{"thinking":{"type":"future","budget_tokens":24576}}`),
			},
			outputField: "max_tokens",
			wantFields:  map[string]string{"thinking": `{"type":"future","budget_tokens":24576}`},
		},
	}
	bundle := modelcontext.Bundle{
		SystemPrompt: "Summarize the closed history.",
		Messages: []modelcontext.Message{{
			Role:     modelprotocol.RoleUser,
			Sequence: 1,
			Content:  json.RawMessage(`[{"type":"text","text":"closed history"}]`),
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			summaryClient, compactionPolicy, err := compactionModel(test.client, "test")
			require.NoError(t, err, "compaction request policy")
			compactionBody := preparePolicyWireBody(t, summaryClient, bundle, compactionPolicy)
			normalBody := preparePolicyWireBody(t, test.client, bundle,
				model.RequestPolicyFromCapabilities(model.CapabilitiesForClient(test.client)))
			require.Equal(t, "2048", string(compactionBody[test.outputField]), "wire %s", test.outputField)
			for _, field := range []string{"reasoning", "reasoning_effort", "include", "thinking"} {
				compactionValue, compactionHasField := compactionBody[field]
				normalValue, normalHasField := normalBody[field]
				require.Equal(t, normalHasField, compactionHasField, "compaction %s = %s normal = %s", field, compactionValue,
					normalValue)
				require.Equal(t, string(normalValue), string(compactionValue), "compaction %s = %s normal = %s", field,
					compactionValue, normalValue)
			}
			for field, want := range test.wantFields {
				require.JSONEq(t, want, string(compactionBody[field]), "wire field %s", field)
			}
			for _, field := range test.wantAbsentFields {
				if _, found := compactionBody[field]; found {
					t.Fatalf("unexpected %s in compaction request: %s", field, compactionBody[field])
				}
			}
		})
	}
}

func TestCompactionPolicyUsesReconciledOutputLimitForWireAndAdmission(t *testing.T) {
	capabilities := model.Capabilities{
		ContextWindowTokens:    200_000,
		MaxOutputTokens:        new(64_000),
		DefaultMaxOutputTokens: 32_768,
	}
	tests := []struct {
		name        string
		client      model.Client
		outputField string
		absentField string
		optionField string
		wantOutput  int
	}{
		{
			name: "Anthropic Messages",
			client: anthropicmessages.Client{
				EndpointPath:      "/messages",
				ProviderModelSlug: "claude-sonnet-4",
				ModelCapabilities: capabilities,
				APIVariantOptions: json.RawMessage(`{"thinking":{"type":"enabled","budget_tokens":24576}}`),
			},
			outputField: "max_tokens",
			absentField: "thinking",
			wantOutput:  preferredSummaryOutputTokens,
		},
		{
			name: "Bedrock Messages pointer client",
			client: &anthropicmessages.Client{
				EndpointPath: "/messages", ProviderModelSlug: "claude-test", ModelCapabilities: capabilities,
				APIVariant:        modelprotocol.APIVariantBedrock,
				APIVariantOptions: json.RawMessage(`{"thinking":{"type":"enabled","budget_tokens":24576},"temperature":1}`),
			},
			outputField: "max_tokens", absentField: "thinking", optionField: "temperature",
			wantOutput: preferredSummaryOutputTokens,
		},
		{
			name: "OpenRouter Chat Completions",
			// OpenRouter owns reasoning semantics per routed model; for example,
			// Claude 4.7 accepts reasoning.max_tokens but ignores it. Keep the
			// passthrough value opaque even when it exceeds Omnara's output cap.
			// https://openrouter.ai/docs/cookbook/evaluate-and-optimize/model-migrations/claude-4-7
			client: openaichatcompletions.Client{
				EndpointPath:      "/chat/completions",
				ProviderModelSlug: "anthropic/claude-sonnet-4",
				ModelCapabilities: capabilities,
				APIVariant:        modelprotocol.APIVariantOpenRouter,
				APIVariantOptions: json.RawMessage(`{"models":["~anthropic/claude-opus-4"],"max_tokens":10000,` +
					`"max_completion_tokens":11000,"reasoning":{"max_tokens":24576}}`),
			},
			outputField: "max_completion_tokens",
			absentField: "max_tokens",
			optionField: "reasoning",
			wantOutput:  preferredSummaryOutputTokens,
		},
	}
	bundle := modelcontext.Bundle{Messages: []modelcontext.Message{{
		Role:     modelprotocol.RoleUser,
		Sequence: 1,
		Content:  json.RawMessage(`[{"type":"text","text":"summarize this history"}]`),
	}}}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			summaryClient, policy, err := compactionModel(test.client, "test")
			require.NoError(t, err, "compaction request policy")
			require.Equal(t, test.wantOutput, policy.MaxOutputTokens, "max output")
			prepared, err := model.PrepareForSend(context.Background(), summaryClient,
				model.PrepareForSendInput{Context: bundle, Policy: policy, ErrorSource: "test"})
			require.NoError(t, err, "prepare reconciled request")
			var body map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(prepared.Body, &body), "decode provider request")
			wantOutput := fmt.Sprintf("%d", test.wantOutput)
			require.Equal(t, wantOutput, string(body[test.outputField]), "wire %s", test.outputField)
			if test.absentField != "" {
				_, found := body[test.absentField]
				require.False(t, found, "alternate output field %s remained on wire: %s", test.absentField, prepared.Body)
			}
			if _, found := body[test.optionField]; test.optionField != "" && !found {
				t.Fatalf("provider-owned %s option was removed: %s", test.optionField, prepared.Body)
			}
			if test.absentField == "thinking" {
				normalBody := preparePolicyWireBody(t, test.client, bundle, model.RequestPolicyFromCapabilities(capabilities))
				_, found := normalBody["thinking"]
				require.True(t, found, "compaction mutated the ordinary client's thinking configuration")
			}
			wantUsable := model.UsableInputTokensForRequest(capabilities, policy)
			require.Equal(t, wantUsable, prepared.InputBudget.UsableInputTokens, "admission = %+v", prepared.InputBudget)
			require.Greater(t, prepared.InputBudget.EstimatedInputTokens, 0, "admission = %+v", prepared.InputBudget)
		})
	}
}

func preparePolicyWireBody(
	t *testing.T,
	client model.Client,
	bundle modelcontext.Bundle,
	policy model.RequestPolicy,
) map[string]json.RawMessage {
	t.Helper()
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: bundle, Policy: policy})
	require.NoError(t, err, "prepare wire request")
	var body map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(prepared.Body, &body), "decode wire request")
	return body
}

func TestFirstClaudeRequestAfterCompactionKeepsSignedThinking(t *testing.T) {
	capabilities := model.Capabilities{
		ContextWindowTokens:    200_000,
		MaxOutputTokens:        new(64_000),
		DefaultMaxOutputTokens: 2_048,
		SupportsReasoning:      true,
		DefaultReasoningEffort: "high",
	}
	providerDefaultEffort := capabilities
	providerDefaultEffort.DefaultReasoningEffort = ""
	tests := []struct {
		name         string
		sourceSlug   string
		capabilities model.Capabilities
		replayCutoff int64
		wantReplay   bool
	}{
		{name: "configured effort", sourceSlug: "claude-opus-5-5", capabilities: capabilities, wantReplay: true},
		{
			name:         "provider default effort",
			sourceSlug:   "claude-opus-5-5",
			capabilities: providerDefaultEffort,
			wantReplay:   true,
		},
		{
			name:         "kept turn from another Claude model",
			sourceSlug:   "claude-sonnet-5-5",
			capabilities: capabilities,
			wantReplay:   true,
		},
		{
			name:         "kept turn behind an earlier replay rejection",
			sourceSlug:   "claude-opus-5-5",
			capabilities: capabilities,
			replayCutoff: 20,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := anthropicmessages.Client{
				ModelProviderConfigID: "mpc_1",
				EndpointPath:          "/messages",
				ProviderModelSlug:     "claude-opus-5-5",
				ModelCapabilities:     test.capabilities,
			}
			source := client
			source.ProviderModelSlug = test.sourceSlug
			bundle := modelcontext.Bundle{
				SystemPrompt: "system contract",
				ContextCheckpoint: &modelcontext.CheckpointRef{
					ID:                             "ccp_1",
					Sequence:                       12,
					SummarizedThroughEventSequence: 9,
					Summary:                        "closed history summary",
				},
				Messages: []modelcontext.Message{
					{
						Role:     modelprotocol.RoleUser,
						Sequence: 10,
						Content:  json.RawMessage(`[{"type":"text","text":"kept question"}]`),
					},
					{
						Role:     modelprotocol.RoleAssistant,
						Sequence: 20,
						Content:  json.RawMessage(`[{"type":"text","text":"kept answer"}]`),
						ProviderReplay: json.RawMessage(`[{"type":"thinking","thinking":"","signature":"sig_kept"},` +
							`{"type":"text","text":"kept answer"}]`),
						ProviderReplaySource: model.ProviderReplayIdentityForClient("mpc_1", source),
					},
					{
						Role:     modelprotocol.RoleUser,
						Sequence: 30,
						Content:  json.RawMessage(`[{"type":"text","text":"next question"}]`),
					},
				},
			}
			policy := model.RequestPolicyFromCapabilities(model.CapabilitiesForClient(client))
			policy.ProviderReplayCutoffEventSequence = test.replayCutoff
			body := preparePolicyWireBody(t, client, bundle, policy)

			require.JSONEq(t, `{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"drop_block"}}`,
				string(body["thinking"]))
			var messages []struct {
				Role    string `json:"role"`
				Content []struct {
					Type      string `json:"type"`
					Text      string `json:"text"`
					Signature string `json:"signature"`
				} `json:"content"`
			}
			require.NoError(t, json.Unmarshal(body["messages"], &messages))
			require.Len(t, messages, 3, "summary and kept question share the first user turn")
			require.Equal(t, "user", messages[0].Role)
			require.Contains(t, messages[0].Content[0].Text, "closed history summary")
			require.Equal(t, "kept question", messages[0].Content[len(messages[0].Content)-1].Text)
			assistant := messages[1]
			require.Equal(t, "assistant", assistant.Role)
			require.Equal(t, "kept answer", assistant.Content[len(assistant.Content)-1].Text)
			if test.wantReplay {
				require.Equal(t, "thinking", assistant.Content[0].Type)
				require.Equal(t, "sig_kept", assistant.Content[0].Signature)
			} else {
				require.NotContains(t, string(body["messages"]), "sig_kept")
			}
		})
	}
}

func TestCompactionPolicyDisablesPromptCacheControls(t *testing.T) {
	agentID := uuid.MustParse("0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b")
	capabilities := model.Capabilities{
		ContextWindowTokens:    200_000,
		MaxOutputTokens:        new(64_000),
		DefaultMaxOutputTokens: 2_048,
		DefaultCacheRetention:  model.CacheRetentionLong,
	}
	clients := []model.Client{
		anthropicmessages.Client{
			EndpointPath:      "/messages",
			ProviderModelSlug: "claude-test",
			ModelCapabilities: capabilities,
		},
		openaichatcompletions.Client{
			EndpointPath:      "/chat/completions",
			ProviderModelSlug: "anthropic/claude-test",
			ModelCapabilities: capabilities,
			APIVariant:        modelprotocol.APIVariantOpenRouter,
		},
		openairesponses.Client{
			EndpointPath:      "/responses",
			ProviderModelSlug: "gpt-test",
			ModelCapabilities: capabilities,
		},
	}
	bundle := modelcontext.Bundle{
		AgentID:      agentID,
		SystemPrompt: "Summarize the closed history.",
		Messages: []modelcontext.Message{{
			Role:     modelprotocol.RoleUser,
			Sequence: 1,
			Content:  json.RawMessage(`[{"type":"text","text":"closed history"}]`),
		}},
	}
	cacheFields := []string{"cache_control", "session_id", "prompt_cache_key", "prompt_cache_retention"}
	for _, client := range clients {
		t.Run(string(client.APIFormat())+"/"+string(client.ModelAPIVariant()), func(t *testing.T) {
			summaryClient, compactionPolicy, err := compactionModel(client, "test")
			require.NoError(t, err, "compaction request policy")
			normalBody := wireBodyText(t, preparePolicyWireBody(t, client, bundle,
				model.RequestPolicyFromCapabilities(capabilities)))
			compactionBody := wireBodyText(t, preparePolicyWireBody(t, summaryClient, bundle, compactionPolicy))
			normalHasCacheField := false
			for _, field := range cacheFields {
				normalHasCacheField = normalHasCacheField || strings.Contains(normalBody, field)
				require.NotContains(t, compactionBody, field, "compaction request carries %s: %s", field,
					compactionBody)
			}
			require.True(t, normalHasCacheField, "normal request should carry cache controls: %s", normalBody)
		})
	}
}

func wireBodyText(t *testing.T, body map[string]json.RawMessage) string {
	t.Helper()
	encoded, err := json.Marshal(body)
	require.NoError(t, err, "encode wire body")
	return string(encoded)
}
