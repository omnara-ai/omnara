package model_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/openairesponses"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/stretchr/testify/require"
)

func TestProviderBaselineLocallyPricesUnknownReasoningAndCancelsMeasuredPrefix(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 100_000, DefaultMaxOutputTokens: 1_000, SupportsReasoning: true}
	providerID := uuid.New().String()
	for _, tc := range adapterWireClients(wireClientConfig{capabilities: caps, modelProviderConfigID: providerID}) {
		t.Run(tc.name, func(t *testing.T) {
			bundle := measuredInputBundle(t, tc.client)
			setReasoningReplay(&bundle.Messages[1], tc.client, providerID, strings.Repeat("opaque", 20_000))
			bundle.Messages[1].Usage.OutputTokens = modelenvelope.Reported(0)
			bundle.InputEventSequence = 3
			policy := model.RequestPolicyFromCapabilities(caps)
			previous, err := model.PrepareForSend(t.Context(), tc.client, model.PrepareForSendInput{
				Context: bundle, Policy: policy,
			})
			require.NoError(t, err)
			require.True(t, previous.UsesProviderInputUsage)
			require.Greater(t, previous.InputTokenEstimate, 20_000, "unknown replay is still locally priced")
			bundle.Messages = append(bundle.Messages, modelcontext.Message{
				Role: modelprotocol.RoleAssistant, Sequence: 5, InputEventSequence: 3,
				AgentConfigID: bundle.AgentConfigID, ConfiguredModelRevisionID: bundle.ConfiguredModelRevisionID,
				Content: json.RawMessage(`[]`), StopReason: modelenvelope.StopReasonEndTurn,
				InputFingerprint: previous.InputFingerprint, Usage: modelenvelope.Usage{InputTokens: modelenvelope.Reported(2_000)},
				ProviderReplaySource: model.ProviderReplayIdentityForClient(providerID, tc.client),
			})
			bundle.InputEventSequence = 5
			prepared, err := model.PrepareForSend(t.Context(), tc.client, model.PrepareForSendInput{
				Context: bundle, Policy: policy,
			})
			require.NoError(t, err)
			require.True(t, prepared.UsesProviderInputUsage, "the provider measured the older unknown replay")
			require.Equal(t, 2_000, prepared.InputTokenEstimate)

			setReasoningReplay(&bundle.Messages[2], tc.client, providerID, strings.Repeat("new-unknown", 2_000))
			prepared, err = model.PrepareForSend(t.Context(), tc.client, model.PrepareForSendInput{
				Context: bundle, Policy: policy,
			})
			require.NoError(t, err)
			require.True(t, prepared.UsesProviderInputUsage, "unknown new reasoning does not invalidate measured prefix usage")
			require.InDelta(t, 7_500, prepared.InputTokenEstimate, 200, "new unknown reasoning remains locally priced")
		})
	}
}

func TestFallbackPricesActualReasoningReplayByUsage(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 100_000, DefaultMaxOutputTokens: 1_000, SupportsReasoning: true}
	providerID := uuid.New().String()
	for _, tc := range adapterWireClients(wireClientConfig{capabilities: caps, modelProviderConfigID: providerID}) {
		t.Run(tc.name, func(t *testing.T) {
			bundle := measuredInputBundle(t, tc.client)
			bundle.AgentConfigID = uuid.Nil // No eligible measured input: exercise fallback.
			bundle.Messages[1].Usage.OutputTokens = modelenvelope.Reported(500)
			prepare := func(opaque string) model.PreparedRequest {
				t.Helper()
				setReasoningReplay(&bundle.Messages[1], tc.client, providerID, opaque)
				prepared, err := model.PrepareForSend(t.Context(), tc.client, model.PrepareForSendInput{
					Context: bundle, Policy: model.RequestPolicyFromCapabilities(caps),
				})
				require.NoError(t, err)
				require.False(t, prepared.UsesProviderInputUsage)
				require.Contains(t, string(prepared.Body), opaque)
				return prepared
			}
			small := prepare("opaque-short")
			large := prepare(strings.Repeat("opaque", 20_000))
			require.Equal(t, small.InputTokenEstimate, large.InputTokenEstimate)
			require.InDelta(t, 500, large.InputTokenEstimate, 300)
		})
	}
}

func TestProviderBaselineAllowsReplacingSyntheticInputWithShorterContent(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 100_000, DefaultMaxOutputTokens: 1_000}
	for _, tc := range adapterWireClients(wireClientConfig{capabilities: caps}) {
		if tc.client.APIFormat() == modelprotocol.APIFormatOpenAIResponses {
			continue // Responses permits empty input and does not insert Continue.
		}
		t.Run(tc.name, func(t *testing.T) {
			bundle := measuredInputBundle(t, tc.client)
			bundle.Messages[0].Content = json.RawMessage(`[]`)
			bundle.Messages[1].Content = json.RawMessage(`[]`)
			policy := model.RequestPolicy{MaxOutputTokens: 1_000, CacheRetention: model.CacheRetentionNone}
			prefix := bundle
			prefix.Messages = prefix.Messages[:1]
			previous, err := tc.client.Prepare(t.Context(), model.PrepareInput{Context: prefix, Policy: policy})
			require.NoError(t, err)
			require.Contains(t, string(previous.Body), "Continue.")
			bundle.Messages[1].InputFingerprint = previous.InputFingerprint
			bundle.Messages = append(bundle.Messages, modelcontext.Message{
				Role: modelprotocol.RoleUser, Sequence: 4, Content: json.RawMessage(`[{"type":"text","text":"x"}]`),
			})
			bundle.InputEventSequence = 4
			prepared, err := model.PrepareForSend(t.Context(), tc.client, model.PrepareForSendInput{
				Context: bundle, Policy: policy,
			})
			require.NoError(t, err)
			require.NotContains(t, string(prepared.Body), "Continue.")
			require.True(t, prepared.UsesProviderInputUsage)
			require.Equal(t, 998, prepared.InputTokenEstimate, "the shorter rendered input has a signed negative delta")
		})
	}
}

func TestResponsesProviderOnlyResultsStayOutsideOutputUsage(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 100_000, DefaultMaxOutputTokens: 1_000, SupportsReasoning: true}
	providerID := uuid.New().String()
	client := openairesponses.Client{
		ModelProviderConfigID: providerID, ProviderModelSlug: "test-model",
		EndpointPath: "/responses", ModelCapabilities: caps,
	}
	for _, kind := range []string{"function_call_output", "tool_search_output"} {
		t.Run(kind, func(t *testing.T) {
			prepare := func(output string) int {
				t.Helper()
				bundle := measuredInputBundle(t, client)
				setReasoningReplay(&bundle.Messages[1], client, providerID, strings.Repeat("opaque", 2_000))
				bundle.Messages[1].Usage.OutputTokens = modelenvelope.Reported(500)
				var replay []json.RawMessage
				require.NoError(t, json.Unmarshal(bundle.Messages[1].ProviderReplay, &replay))
				item, err := json.Marshal(map[string]any{
					"type": kind, "id": "server-result", "call_id": "server-call", "output": output,
				})
				require.NoError(t, err)
				replay = append(replay, item)
				bundle.Messages[1].ProviderReplay, err = json.Marshal(replay)
				require.NoError(t, err)
				prepared, err := model.PrepareForSend(t.Context(), client, model.PrepareForSendInput{
					Context: bundle, Policy: model.RequestPolicyFromCapabilities(caps),
				})
				require.NoError(t, err)
				require.True(t, prepared.UsesProviderInputUsage)
				require.Contains(t, string(prepared.Body), "server-result", "actual replay must be admitted")
				return prepared.InputTokenEstimate
			}
			require.InDelta(t, 4_000, prepare(strings.Repeat("data", 4_000))-prepare(""), 1)
		})
	}
}

func TestUnknownReasoningDoesNotDiscardKnownPrefixBudget(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 20_000, DefaultMaxOutputTokens: 1_000, SupportsReasoning: true}
	providerID := uuid.New().String()
	for _, tc := range budgetWireClients(wireClientConfig{capabilities: caps, modelProviderConfigID: providerID}) {
		t.Run(tc.name, func(t *testing.T) {
			bundle := measuredInputBundle(t, tc.client)
			bundle.Messages[1].Usage = modelenvelope.Usage{InputTokens: modelenvelope.Reported(19_000)}
			bundle.Messages[1].StopReason = modelenvelope.StopReasonEndTurn
			setReasoningReplay(&bundle.Messages[1], tc.client, providerID, strings.Repeat("opaque", 1_333))
			setMeasuredInputFingerprint(t, tc.client, &bundle)
			bundle.InputEventSequence = bundle.Messages[1].Sequence
			policy := model.RequestPolicyFromCapabilities(caps)
			local, err := tc.client.Prepare(t.Context(), model.PrepareInput{Context: bundle, Policy: policy})
			require.NoError(t, err)
			prepared, err := model.PrepareForSend(t.Context(), tc.client, model.PrepareForSendInput{
				Context: bundle, Policy: policy,
			})
			require.NoError(t, err)
			require.Less(t, local.InputTokenEstimate, prepared.InputBudget.UsableInputTokens,
				"the local fallback alone would admit this request")
			require.True(t, prepared.UsesProviderInputUsage)
			require.Greater(t, prepared.InputTokenEstimate, 19_000,
				"unknown output remains locally priced on top of the measured input")
			require.True(t, prepared.InputBudget.OverBudget(),
				"missing output usage must not erase the known cost of the unchanged measured prefix")
		})
	}
}

func TestMeasurementSelectionVerifiesOnlyTheNewestCompatiblePrefix(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 100_000, DefaultMaxOutputTokens: 1_000}
	for _, tc := range adapterWireClients(wireClientConfig{capabilities: caps}) {
		for _, changed := range []struct {
			name       string
			edit       func(*modelcontext.Message)
			reuseOlder bool
		}{
			{"missing input usage", func(m *modelcontext.Message) { m.Usage = modelenvelope.Usage{} }, true},
			{"missing fingerprint", func(m *modelcontext.Message) { m.InputFingerprint = "" }, true},
			{"different model", func(m *modelcontext.Message) {
				m.ProviderReplaySource.RequestedProviderModelSlug = "other"
			}, true},
			{"different agent config", func(m *modelcontext.Message) { m.AgentConfigID = uuid.New() }, true},
			{"changed request", func(m *modelcontext.Message) { m.InputFingerprint = "changed-request" }, false},
		} {
			t.Run(tc.name+"/"+changed.name, func(t *testing.T) {
				bundle := measuredInputBundle(t, tc.client)
				policy := model.RequestPolicyFromCapabilities(caps)
				bundle.InputEventSequence = 3
				previous, err := tc.client.Prepare(t.Context(), model.PrepareInput{Context: bundle, Policy: policy})
				require.NoError(t, err)
				latest := modelcontext.Message{
					Role: modelprotocol.RoleAssistant, Sequence: 5, InputEventSequence: 3,
					AgentConfigID: bundle.AgentConfigID, ConfiguredModelRevisionID: bundle.ConfiguredModelRevisionID,
					StopReason: modelenvelope.StopReasonEndTurn, InputFingerprint: previous.InputFingerprint,
					Usage: modelenvelope.Usage{
						InputTokens:  modelenvelope.Reported(7_000),
						OutputTokens: modelenvelope.Reported(10),
					},
					Content:              json.RawMessage(`[{"type":"text","text":"` + strings.Repeat("later answer ", 400) + `"}]`),
					ProviderReplaySource: model.ProviderReplayIdentityForClient("", tc.client),
				}
				changed.edit(&latest)
				bundle.Messages = append(bundle.Messages, latest)
				bundle.InputEventSequence = 5
				prepared, err := model.PrepareForSend(t.Context(), tc.client, model.PrepareForSendInput{
					Context: bundle, Policy: policy,
				})
				require.NoError(t, err)
				require.Equal(t, changed.reuseOlder, prepared.UsesProviderInputUsage)
				if !changed.reuseOlder {
					local, err := tc.client.Project(t.Context(), model.PrepareInput{Context: bundle, Policy: policy})
					require.NoError(t, err)
					require.Equal(t, local.InputTokenEstimate, prepared.InputTokenEstimate)
					return
				}
				require.InDelta(t, 2_300, prepared.InputTokenEstimate, 100,
					"reuse the older 1000-token measurement and count the later successful output locally")
			})
		}
	}
}

func TestResponsesPreservesMeasuredInputAcrossUserTurns(t *testing.T) {
	caps := model.Capabilities{
		ContextWindowTokens: 128_000, DefaultMaxOutputTokens: 32_000,
		SupportsReasoning: true, DefaultReasoningEffort: "medium",
	}
	for _, tc := range []struct {
		name, mode, baseURL       string
		missingSplit, changeTools bool
	}{
		{name: "current turn", mode: "current_turn"},
		{name: "changed tools", mode: "current_turn", changeTools: true},
		{name: "all turns", mode: "all_turns"},
		{name: "model default", mode: "auto"},
		{name: "unknown split", mode: "current_turn", missingSplit: true},
		{name: "compatible endpoint", mode: "current_turn", baseURL: "https://example.test/v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			providerID := uuid.NewString()
			client := openairesponses.Client{
				EndpointPath: "/responses", ProviderModelSlug: "test-model", ModelCapabilities: caps,
				ModelProviderConfigID: providerID, BaseURL: tc.baseURL,
				APIVariantOptions: json.RawMessage(`{"reasoning":{"effort":"low","context":"` + tc.mode + `","summary":"auto"}}`),
			}
			bundle := measuredInputBundle(t, client)
			bundle.ToolSpecs = []modelcontext.ToolSpec{{Name: "read", Description: "Read a file."}}
			setMeasuredInputFingerprint(t, client, &bundle)
			source := &bundle.Messages[1]
			source.ModelCallContextID = "ctx"
			source.StopReason = modelenvelope.StopReasonToolUse
			source.Content = json.RawMessage(`[{"type":"reasoning","text":"thinking"},{"type":"tool_call","tool_call_id":"call"}]`)
			source.ProviderReplaySource = model.ProviderReplayIdentityForClient(providerID, client)
			source.ProviderReplay = json.RawMessage(`[
				{"type":"reasoning","encrypted_content":"opaque","summary":[{"type":"summary_text","text":"thinking"}]},
				{"type":"function_call","call_id":"read","name":"read","arguments":"{}"}
			]`)
			source.Usage = modelenvelope.Usage{
				InputTokens: modelenvelope.Reported(60_000), OutputTokens: modelenvelope.Reported(20_010),
			}
			if !tc.missingSplit {
				source.Usage.ReasoningTokens = modelenvelope.Reported(20_000)
			}
			bundle.ToolResults = []modelcontext.ToolResultRef{{
				ToolCallID: "call", ProviderCallID: "read", ModelCallContextID: "ctx", Name: "read",
				Input: json.RawMessage(`{}`), SourceEventSequence: 3, ResultEventSequence: 4, Outcome: "succeeded",
				ContentParts: json.RawMessage(`[{"type":"text","text":"tool result"}]`),
			}}
			bundle.InputEventSequence = 4
			prepare := func() model.PreparedRequest {
				t.Helper()
				p, err := model.PrepareForSend(t.Context(), client, model.PrepareForSendInput{
					Context: bundle, Policy: model.RequestPolicyFromCapabilities(caps),
				})
				require.NoError(t, err)
				require.Contains(t, string(p.Body), "opaque")
				require.Contains(t, string(p.Body), "tool result")
				var payload struct {
					Reasoning json.RawMessage `json:"reasoning"`
				}
				require.NoError(t, json.Unmarshal(p.Body, &payload))
				require.JSONEq(t, `{"effort":"medium","context":"`+tc.mode+`","summary":"auto"}`, string(payload.Reasoning))
				return p
			}
			if tc.changeTools {
				// A prefix change can make the provider drop the replayed reasoning
				// even though the encrypted item is still in the request.
				bundle.ToolSpecs[0].Description = "Read a file by path."
			}
			continuation := prepare()
			require.Equal(t, !tc.changeTools, continuation.UsesProviderInputUsage)
			if !tc.changeTools {
				require.InDelta(t, 80_000, continuation.InputTokenEstimate, 100)
			}
			// The continuation's measurement is authoritative. The earlier output
			// split cannot tell us which reasoning the provider actually counted.
			bundle.Messages = append(bundle.Messages, modelcontext.Message{
				Role: modelprotocol.RoleAssistant, Sequence: 5, InputEventSequence: 4,
				AgentConfigID: bundle.AgentConfigID, ConfiguredModelRevisionID: bundle.ConfiguredModelRevisionID,
				ProviderReplaySource: model.ProviderReplayIdentityForClient(providerID, client),
				InputFingerprint:     continuation.InputFingerprint, StopReason: modelenvelope.StopReasonEndTurn,
				Usage:   modelenvelope.Usage{InputTokens: modelenvelope.Reported(60_000)},
				Content: json.RawMessage(`[{"type":"text","text":"done"}]`),
			}, modelcontext.Message{
				Role: modelprotocol.RoleUser, Sequence: 6,
				Content: json.RawMessage(`[{"type":"text","text":"` + strings.Repeat("abcd ", 24_000) + `"}]`),
			})
			bundle.InputEventSequence = 6
			next := prepare()
			require.True(t, next.UsesProviderInputUsage)
			require.InDelta(t, 90_000, next.InputTokenEstimate, 100)
			require.True(t, next.InputBudget.OverBudget(), "a second reasoning discount would admit this request")
		})
	}
}

func TestResponsesEstimatesIdenticalContinuationNoticesEqually(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 128_000, DefaultMaxOutputTokens: 32_000, SupportsReasoning: true}
	client := openairesponses.Client{
		ModelProviderConfigID: uuid.NewString(), ProviderModelSlug: "test-model", EndpointPath: "/responses",
		ModelCapabilities: caps, APIVariantOptions: json.RawMessage(`{"reasoning":{"context":"current_turn"}}`),
	}
	bundle := measuredInputBundle(t, client)
	bundle.AgentConfigID = uuid.Nil // Exercise the local estimate without a measurement.
	setReasoningReplay(&bundle.Messages[1], client, client.ModelProviderConfigID, "opaque")
	bundle.Messages[1].Usage.OutputTokens = modelenvelope.Reported(20_010)
	bundle.Messages[1].Usage.ReasoningTokens = modelenvelope.Reported(20_000)
	bundle.Messages[1].StopReason = modelenvelope.StopReasonMaxTokens
	bundle.InputEventSequence = 3
	prepare := func() model.PreparedRequest {
		t.Helper()
		p, err := model.PrepareForSend(t.Context(), client, model.PrepareForSendInput{
			Context: bundle, Policy: model.RequestPolicyFromCapabilities(caps),
		})
		require.NoError(t, err)
		require.False(t, p.UsesProviderInputUsage)
		require.Contains(t, string(p.Body), "opaque")
		return p
	}
	synthetic := prepare()
	history, err := modelcontext.CanonicalHistory(bundle)
	require.NoError(t, err)
	notice := history[len(history)-1].Message
	require.Equal(t, modelprotocol.RoleUser, notice.Role)
	notice.Sequence = 4
	bundle.Messages[1].StopReason = modelenvelope.StopReasonEndTurn
	bundle.Messages = append(bundle.Messages, notice)
	bundle.InputEventSequence = 4
	explicit := prepare()
	require.Equal(t, synthetic.Body, explicit.Body)
	require.Equal(t, synthetic.InputTokenEstimate, explicit.InputTokenEstimate)
	require.GreaterOrEqual(t, explicit.InputTokenEstimate, 20_010)
}
