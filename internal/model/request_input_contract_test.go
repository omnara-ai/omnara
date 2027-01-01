package model_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/anthropicmessages"
	"github.com/omnara-ai/omnara/internal/model/geminiinteractions"
	"github.com/omnara-ai/omnara/internal/model/openaichatcompletions"
	"github.com/omnara-ai/omnara/internal/model/openairesponses"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/stretchr/testify/require"
)

func TestTextOnlyReplayPricesVisibleInputInsteadOfBilledOutput(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 100_000, DefaultMaxOutputTokens: 1_000, SupportsReasoning: true}
	providerID := uuid.New().String()
	for _, tc := range budgetWireClients(wireClientConfig{capabilities: caps, modelProviderConfigID: providerID}) {
		t.Run(tc.name, func(t *testing.T) {
			bundle := measuredInputBundle(t, tc.client)
			bundle.InputEventSequence = 3
			source := &bundle.Messages[1]
			source.StopReason = modelenvelope.StopReasonEndTurn
			source.ProviderReplaySource = model.ProviderReplayIdentityForClient(providerID, tc.client)
			setReplay := func(text string) string {
				t.Helper()
				content, err := json.Marshal([]map[string]string{{"type": "text", "text": text}})
				require.NoError(t, err)
				source.Content = content
				var replay any
				var replayDetail string
				switch tc.client.APIFormat() {
				case modelprotocol.APIFormatOpenAIChatCompletions:
					replay = map[string]any{"role": "assistant", "content": json.RawMessage(content)}
					replayDetail = `"content":[{"text":`
				case modelprotocol.APIFormatOpenAIResponses:
					replay = []any{map[string]any{
						"type": "message", "id": "text-replay", "role": "assistant",
						"content": []any{map[string]string{"type": "output_text", "text": text}},
					}}
					replayDetail = `"id":"text-replay"`
				case modelprotocol.APIFormatAnthropicMessages:
					replay = []any{map[string]any{"type": "text", "text": text, "citations": []any{}}}
					replayDetail = `"citations":[]`
				case modelprotocol.APIFormatGeminiInteractions:
					replay = []any{map[string]any{
						"type": "model_output", "content": []any{map[string]any{"type": "text", "text": text, "annotations": []any{}}},
					}}
					replayDetail = `"annotations":[]`
				}
				source.ProviderReplay, err = json.Marshal(replay)
				require.NoError(t, err)
				return replayDetail
			}
			prepare := func(outputTokens, reasoningTokens int, text string) model.PreparedRequest {
				t.Helper()
				source.Usage = modelenvelope.Usage{
					InputTokens:     modelenvelope.Reported(1_000),
					OutputTokens:    modelenvelope.Reported(outputTokens),
					ReasoningTokens: modelenvelope.Reported(reasoningTokens),
				}
				replayDetail := setReplay(text)
				prepared, err := model.PrepareForSend(t.Context(), tc.client, model.PrepareForSendInput{
					Context: bundle, Policy: model.RequestPolicyFromCapabilities(caps),
				})
				require.NoError(t, err)
				require.True(t, prepared.UsesProviderInputUsage)
				require.Contains(t, string(prepared.Body), replayDetail,
					"provider-specific content must survive: canonical fallback would hide a replay-accounting bug")
				return prepared
			}
			ordinary := prepare(10, 0, "answer")
			billedHiddenReasoning := prepare(50_000, 49_990, "answer")
			require.Equal(t, ordinary.Body, billedHiddenReasoning.Body)
			require.Equal(t, ordinary.InputTokenEstimate, billedHiddenReasoning.InputTokenEstimate,
				"billed reasoning absent from replay is not input to the next request")
			visibleGrowth := prepare(50_000, 49_990, "answer"+strings.Repeat("visible ", 500))
			require.InDelta(t, 1_000, visibleGrowth.InputTokenEstimate-billedHiddenReasoning.InputTokenEstimate, 1,
				"the text actually replayed remains locally priced")
		})
	}
}

func TestOnlyTheRequestToSendRequiresCredentials(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 100_000, DefaultMaxOutputTokens: 1_000}
	auth := &inputMeasurementAuthCounter{}
	for _, tc := range adapterWireClients(wireClientConfig{capabilities: caps, auth: auth}) {
		t.Run(tc.name, func(t *testing.T) {
			client := tc.client
			bundle := measuredInputBundle(t, client)
			bundle.Messages = append(bundle.Messages, modelcontext.Message{
				Role: modelprotocol.RoleUser, Sequence: 4,
				Content: json.RawMessage(`[{"type":"text","text":"next question"}]`),
			})
			bundle.InputEventSequence = 4
			policy := model.RequestPolicyFromCapabilities(caps)
			input := model.PrepareInput{Context: bundle, Policy: policy}
			auth.calls, auth.err = 0, errors.New("missing credentials")
			projected, err := client.Project(t.Context(), input)
			require.NoError(t, err)
			require.Zero(t, auth.calls)
			_, err = client.Prepare(t.Context(), input)
			require.ErrorContains(t, err, "missing credentials")

			auth.calls, auth.err = 0, nil
			prepared, err := model.PrepareForSend(t.Context(), client, model.PrepareForSendInput{
				Context: bundle, Policy: policy,
			})
			require.NoError(t, err)
			require.Equal(t, projected.Body, prepared.Body)
			require.Equal(t, projected.InputFingerprint, prepared.InputFingerprint)
			require.True(t, prepared.UsesProviderInputUsage, "the measured prefix must actually be reconstructed")
			require.Equal(t, caps.DefaultMaxOutputTokens, prepared.MaxOutputTokens,
				"the fixture needs no output-limit reprepare")
			require.Equal(t, 1, auth.calls, "only preparation of the request to send may consult credentials")
		})
	}
}

type inputMeasurementAuthCounter struct {
	calls int
	err   error
}

func (a *inputMeasurementAuthCounter) Apply(*http.Request) error {
	a.calls++
	return a.err
}

func TestProjectedOptionsHaveOneOwnerPerField(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 100_000, DefaultMaxOutputTokens: 1_000, SupportsReasoning: true}
	for _, tc := range adapterWireClients(wireClientConfig{capabilities: caps}) {
		t.Run(tc.name, func(t *testing.T) {
			var client model.Client
			switch c := tc.client.(type) {
			case openaichatcompletions.Client:
				c.BaseURL = "https://api.openai.com/v1"
				c.APIVariantOptions = json.RawMessage(`{
					"model":"override","messages":[],"max_completion_tokens":5,"max_tokens":6,"n":3,
					"stream":false,"stream_options":{"include_usage":false,"custom":true},
					"reasoning":{"effort":"low"},"reasoning_effort":"low","safety_identifier":"override",
					"user":"user","session_id":"custom","prompt_cache_key":"key","store":true,
					"tools":[],"tool_choice":"none","temperature":0.25
				}`)
				client = c
			case openairesponses.Client:
				c.BaseURL = "https://api.openai.com/v1"
				c.APIVariantOptions = json.RawMessage(`{
					"model":"override","instructions":"override","input":[],"max_output_tokens":5,
					"stream":false,"include":[],"reasoning":{"effort":"low"},"safety_identifier":"override",
					"prompt_cache_key":"key","store":true,"tools":[],"parallel_tool_calls":false,
					"tool_choice":"none","temperature":0.25
				}`)
				client = c
			case anthropicmessages.Client:
				c.BaseURL = "https://api.anthropic.com/v1"
				c.APIVariantOptions = json.RawMessage(`{
					"model":"override","system":"override","messages":[],"max_tokens":5,
					"stream":false,"output_config":{"effort":"low"},"thinking":{"type":"disabled"},
					"metadata":{"user_id":"override"},"user":"user","tools":[],"tool_choice":"none","temperature":0.25
				}`)
				client = c
			case geminiinteractions.Client:
				c.APIVariantOptions = json.RawMessage(`{
					"model":"override","system_instruction":"override","input":[],"stream":false,"store":true,"tools":[],
					"generation_config":{"max_output_tokens":5,"thinking_level":"low","temperature":0.25}
				}`)
				client = c
			default:
				t.Fatalf("unsupported adapter %T", tc.client)
			}
			in := model.PrepareInput{
				Context: modelcontext.Bundle{
					SystemPrompt: "system prompt", SafetyIdentifier: "test-user",
					Messages: []modelcontext.Message{{
						Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[{"type":"text","text":"question"}]`),
					}},
					ToolSpecs: []modelcontext.ToolSpec{{Name: "read", InputSchema: json.RawMessage(`{"type":"object"}`)}},
				},
				Policy: model.RequestPolicy{ReasoningEffort: "high", MaxOutputTokens: 1000},
			}
			projected, err := client.Project(t.Context(), in)
			require.NoError(t, err)
			require.True(t, projected.Body.IsValid(), "duplicate field in %s", projected.Body)
			require.NotEmpty(t, projected.InputFingerprint)
			if tc.client.APIFormat() != modelprotocol.APIFormatGeminiInteractions {
				require.Contains(t, string(projected.Body), "test-user")
			}
			require.Contains(t, string(projected.Body), "question")
			require.NotContains(t, string(projected.Body), "override")
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(projected.Body, &fields))
			require.Equal(t, `"test-model"`, string(fields["model"]))
			require.Equal(t, "true", string(fields["stream"]))
			limit, found, err := wireMaxOutputTokens(projected.Body, tc.field)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, 1000, limit)
			require.Equal(t, 1, strings.Count(string(projected.Body), `"temperature":0.25`))
			prepared, err := client.Prepare(t.Context(), in)
			require.NoError(t, err)
			require.Equal(t, projected.Body, prepared.Body)
			require.Equal(t, projected.InputTokenEstimate, prepared.InputTokenEstimate)
		})
	}
}

func TestUnloadedDeferredSchemaDoesNotConsumeLocalBudget(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 20_000, DefaultMaxOutputTokens: 1_000}
	for _, tc := range budgetWireClients(wireClientConfig{capabilities: caps}) {
		t.Run(tc.name, func(t *testing.T) {
			in := model.PrepareForSendInput{
				Policy: model.RequestPolicyFromCapabilities(caps),
				Context: modelcontext.Bundle{
					Messages: []modelcontext.Message{{
						Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[{"type":"text","text":"question"}]`),
					}},
					ToolSpecs: []modelcontext.ToolSpec{
						{Name: "tool_search", InputSchema: json.RawMessage(`{"type":"object"}`)},
						{Name: "get_weather", Deferred: true, InputSchema: json.RawMessage(`{"type":"object"}`)},
					},
				},
			}
			before, err := model.PrepareForSend(t.Context(), tc.client, in)
			require.NoError(t, err)
			in.Context.ToolSpecs[1].Description = strings.Repeat("unloaded description ", 2000)
			in.Context.ToolSpecs[1].InputSchema = json.RawMessage(`{"type":"object","description":"` +
				strings.Repeat("unloaded schema ", 4000) + `"}`)
			after, err := model.PrepareForSend(t.Context(), tc.client, in)
			require.NoError(t, err)
			require.False(t, after.UsesProviderInputUsage)
			projected, err := tc.client.Project(t.Context(), model.PrepareInput{Context: in.Context, Policy: in.Policy})
			require.NoError(t, err)
			require.Equal(t, after.Body, projected.Body)
			require.Equal(t, after.InputTokenEstimate, projected.InputTokenEstimate)
			require.Equal(t, before.InputTokenEstimate, after.InputTokenEstimate)
			require.True(t, after.InputBudget.Fits())
			if tc.client.APIFormat() == modelprotocol.APIFormatAnthropicMessages {
				require.Contains(t, string(after.Body), "unloaded schema")
				require.NotEqual(t, before.InputFingerprint, after.InputFingerprint)
			} else {
				require.NotContains(t, string(after.Body), "get_weather")
				require.Equal(t, before.Body, after.Body)
				require.Equal(t, before.InputFingerprint, after.InputFingerprint)
			}
		})
	}
}
