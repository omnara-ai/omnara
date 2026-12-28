package model_test

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/openaichatcompletions"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestProviderBaselineCountsInputArrivingDuringGeneration(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 100000, DefaultMaxOutputTokens: 1000}
	for _, tc := range adapterWireClients(wireClientConfig{capabilities: caps}) {
		t.Run(tc.name, func(t *testing.T) {
			bundle := measuredInputBundle(t, tc.client)
			concurrent := modelcontext.Message{
				Role: modelprotocol.RoleUser, Sequence: 2,
				Content: json.RawMessage(`[{"type":"text","text":"` + strings.Repeat("new detail ", 1000) + `"}]`),
			}
			bundle.Messages = append(bundle.Messages[:1], append([]modelcontext.Message{concurrent}, bundle.Messages[1:]...)...)
			input := model.PrepareForSendInput{Context: bundle, Policy: model.RequestPolicyFromCapabilities(caps)}
			prepared, err := model.PrepareForSend(context.Background(), tc.client, input)
			require.NoError(t, err)
			require.True(t, prepared.UsesProviderInputUsage)
			require.InDelta(t, 3750, prepared.InputTokenEstimate, 150,
				"the 1000-token input baseline must include the later input, even though it precedes the assistant event")
			require.Contains(t, string(prepared.Body), "new detail")

			for _, changed := range []struct {
				name string
				edit func(*modelcontext.Bundle)
			}{
				{"prior input projection", func(b *modelcontext.Bundle) {
					b.Messages = append([]modelcontext.Message(nil), b.Messages...)
					b.Messages[0].Content = json.RawMessage(`[{"type":"text","text":"file is now a reference"}]`)
				}},
				{"system prompt", func(b *modelcontext.Bundle) { b.SystemPrompt = "updated live skills" }},
				{"tool catalog", func(b *modelcontext.Bundle) {
					b.ToolSpecs = []modelcontext.ToolSpec{{Name: "new_tool", InputSchema: json.RawMessage(`{"type":"object"}`)}}
				}},
				{"agent config", func(b *modelcontext.Bundle) { b.AgentConfigID = uuid.New() }},
				{"model revision", func(b *modelcontext.Bundle) { b.ConfiguredModelRevisionID = uuid.New() }},
				{"new checkpoint", func(b *modelcontext.Bundle) {
					b.ContextCheckpoint = &modelcontext.CheckpointRef{Sequence: 4, Summary: "compacted"}
				}},
			} {
				t.Run(changed.name, func(t *testing.T) {
					input.Context = bundle
					changed.edit(&input.Context)
					prepared, err := model.PrepareForSend(context.Background(), tc.client, input)
					require.NoError(t, err)
					require.False(t, prepared.UsesProviderInputUsage)
				})
			}
		})
	}
}

func TestProviderBaselineCountsReplayedReasoningWithoutCountingCiphertext(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 100000, DefaultMaxOutputTokens: 1000, SupportsReasoning: true}
	providerID := uuid.New().String()
	for _, tc := range budgetWireClients(wireClientConfig{capabilities: caps, modelProviderConfigID: providerID}) {
		t.Run(tc.name, func(t *testing.T) {
			bundle := measuredInputBundle(t, tc.client)
			message := &bundle.Messages[1]
			message.Usage.OutputTokens = modelenvelope.Reported(5000)
			message.Usage.ReasoningTokens = modelenvelope.Reported(4990)
			opaque := strings.Repeat("opaque", 10000)
			setReasoningReplay(message, tc.client, providerID, opaque)
			bundle.Messages = append(bundle.Messages, modelcontext.Message{
				Role: modelprotocol.RoleUser, Sequence: 4, Content: json.RawMessage(`[{"type":"text","text":"next"}]`),
			})
			input := model.PrepareForSendInput{Context: bundle, Policy: model.RequestPolicyFromCapabilities(caps)}
			prepared, err := model.PrepareForSend(context.Background(), tc.client, input)
			require.NoError(t, err)
			require.Contains(t, string(prepared.Body), opaque, "fixture must retain reasoning replay")
			require.True(t, prepared.UsesProviderInputUsage)
			require.InDelta(t, 6000, prepared.InputTokenEstimate, 100)

			input.Policy.ProviderReplayCutoffEventSequence = 3
			prepared, err = model.PrepareForSend(context.Background(), tc.client, input)
			require.NoError(t, err)
			require.NotContains(t, string(prepared.Body), opaque)
			require.True(t, prepared.UsesProviderInputUsage)
			require.InDelta(t, 1000, prepared.InputTokenEstimate, 200,
				"hidden output is not charged to input when replay is removed")
		})
	}
}

func measuredInputBundle(t *testing.T, client model.Client, tools ...modelcontext.ToolSpec) modelcontext.Bundle {
	t.Helper()
	configID, revisionID := uuid.New(), uuid.New()
	bundle := modelcontext.Bundle{
		AgentConfigID: configID, ConfiguredModelRevisionID: revisionID, ToolSpecs: tools,
		Messages: []modelcontext.Message{
			{Role: modelprotocol.RoleUser, Sequence: 1, Content: json.RawMessage(`[{"type":"text","text":"question"}]`)},
			{
				Role: modelprotocol.RoleAssistant, Sequence: 3, InputEventSequence: 1,
				AgentConfigID: configID, ConfiguredModelRevisionID: revisionID,
				Content: json.RawMessage(`[{"type":"text","text":"answer"}]`),
				Usage: modelenvelope.Usage{
					InputTokens:  modelenvelope.Reported(1000),
					OutputTokens: modelenvelope.Reported(10),
				},
				ProviderReplaySource: model.ProviderReplayIdentityForClient("", client),
			},
		},
	}
	setMeasuredInputFingerprint(t, client, &bundle)
	return bundle
}

func setMeasuredInputFingerprint(t *testing.T, client model.Client, bundle *modelcontext.Bundle) {
	t.Helper()
	prior := *bundle
	prior.Messages = prior.Messages[:1]
	prior.ToolResults = nil
	prepared, err := model.PrepareForSend(t.Context(), client, model.PrepareForSendInput{
		Context: prior, Policy: model.RequestPolicyFromCapabilities(client.Capabilities()),
	})
	require.NoError(t, err)
	bundle.Messages[1].InputFingerprint = prepared.InputFingerprint
}

func measuredSearchBundle(
	t *testing.T, client model.Client, pattern string, tools ...modelcontext.ToolSpec,
) modelcontext.Bundle {
	t.Helper()
	specs := []modelcontext.ToolSpec{
		{Name: "tool_search", InputSchema: json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string"}}}`)},
	}
	bundle := measuredInputBundle(t, client, append(specs, tools...)...)
	search, err := modelcontext.SearchDeferredTools(bundle.ToolSpecs, pattern, 1)
	require.NoError(t, err)
	require.Equal(t, []string{"get_weather"}, search.ToolNames)
	parts, err := json.Marshal([]any{map[string]any{"type": "structured_data", "value": search}})
	require.NoError(t, err)
	arguments, err := json.Marshal(map[string]string{"pattern": pattern})
	require.NoError(t, err)
	bundle.Messages[1].ModelCallContextID = "search-context"
	bundle.Messages[1].StopReason = modelenvelope.StopReasonToolUse
	bundle.Messages[1].Content = json.RawMessage(`[{"type":"tool_call","tool_call_id":"search-call"}]`)
	bundle.ToolResults = []modelcontext.ToolResultRef{{
		ToolCallID: "search-call", ModelCallContextID: "search-context", ProviderCallID: "search",
		SourceEventSequence: 3, ResultEventSequence: 4, Name: "tool_search", Outcome: "succeeded",
		Type: toolcatalog.ToolTypeBuiltIn, Input: arguments, ContentParts: parts,
	}}
	bundle.InputEventSequence = 4
	return bundle
}

func TestProviderBaselineCountsNewlyLoadedDeferredSchema(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 100000, DefaultMaxOutputTokens: 1000}
	for _, tc := range budgetWireClients(wireClientConfig{capabilities: caps}) {
		t.Run(tc.name, func(t *testing.T) {
			prepare := func(details string) model.PreparedRequest {
				t.Helper()
				bundle := measuredSearchBundle(t, tc.client, "weather",
					modelcontext.ToolSpec{Name: "get_weather", Deferred: true, Description: "Get weather.",
						InputSchema: json.RawMessage(`{"type":"object","description":"` + details + `"}`)},
					modelcontext.ToolSpec{Name: "unloaded", Deferred: true, Description: strings.Repeat("unused ", 10000),
						InputSchema: json.RawMessage(`{"type":"object"}`)},
				)
				prepared, err := model.PrepareForSend(t.Context(), tc.client, model.PrepareForSendInput{
					Context: bundle, Policy: model.RequestPolicyFromCapabilities(caps),
				})
				require.NoError(t, err)
				require.True(t, prepared.UsesProviderInputUsage)
				return prepared
			}
			small := prepare("City.")
			large := prepare(strings.Repeat("schema detail ", 2000))
			require.Less(t, small.InputTokenEstimate, 1500, "unused deferred schemas stay out of the estimate")
			require.InDelta(t, 7000, large.InputTokenEstimate-small.InputTokenEstimate, 100)
		})
	}
}

func TestChatReusesMeasuredSearchAfterUnrelatedDeferredToolAddition(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 20_000, DefaultMaxOutputTokens: 1_000}
	client := openaichatcompletions.Client{
		ProviderModelSlug: "test-model", EndpointPath: "/chat/completions", ModelCapabilities: caps,
	}
	bundle := measuredSearchBundle(t, client, "weather", modelcontext.ToolSpec{Name: "get_weather", Deferred: true})
	prepare := func() model.PreparedRequest {
		t.Helper()
		p, err := model.PrepareForSend(t.Context(), client, model.PrepareForSendInput{
			Context: bundle, Policy: model.RequestPolicyFromCapabilities(caps),
		})
		require.NoError(t, err)
		return p
	}
	measured := prepare()
	bundle.Messages = append(bundle.Messages, modelcontext.Message{
		Role: modelprotocol.RoleAssistant, Sequence: 5, InputEventSequence: 4,
		AgentConfigID: bundle.AgentConfigID, ConfiguredModelRevisionID: bundle.ConfiguredModelRevisionID,
		InputFingerprint: measured.InputFingerprint, ProviderReplaySource: model.ProviderReplayIdentityForClient("", client),
		Usage: modelenvelope.Usage{InputTokens: modelenvelope.Reported(2_000)}, StopReason: modelenvelope.StopReasonEndTurn,
		Content: json.RawMessage(`[{"type":"text","text":"done"}]`),
	})
	bundle.InputEventSequence = 5
	before := prepare()
	require.True(t, before.UsesProviderInputUsage)
	bundle.ToolSpecs = append(bundle.ToolSpecs, modelcontext.ToolSpec{Name: "unrelated", Deferred: true})
	after := prepare()
	require.True(t, after.UsesProviderInputUsage)
	require.Equal(t, before.Body, after.Body)
	require.Equal(t, before.InputTokenEstimate, after.InputTokenEstimate)
}

func TestToolSearchReplayDoesNotResurrectRemovedDefinitions(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 20_000, DefaultMaxOutputTokens: 1_000}
	for _, tc := range budgetWireClients(wireClientConfig{capabilities: caps}) {
		t.Run(tc.name, func(t *testing.T) {
			b := measuredInputBundle(t, tc.client)
			b.Messages[1].ModelCallContextID = "search"
			b.Messages[1].Content = json.RawMessage(`[{"type":"tool_call","tool_call_id":"call"}]`)
			b.ToolSpecs = []modelcontext.ToolSpec{
				{Name: "tool_search"}, {Name: "unrelated", Deferred: true},
				{Name: "get_forecast", Description: "Current forecast schema", Deferred: true},
			}
			b.ToolResults = []modelcontext.ToolResultRef{{
				ToolCallID: "call", ModelCallContextID: "search", ProviderCallID: "search",
				SourceEventSequence: 3, ResultEventSequence: 4, Name: "tool_search", Outcome: "succeeded",
				Type: toolcatalog.ToolTypeBuiltIn, Input: json.RawMessage(`{"pattern":"weather"}`),
				ContentParts: json.RawMessage(`[{"type":"text","text":"Loaded get_weather"},` +
					`{"type":"structured_data","value":{"pattern":"weather","tool_names":["get_weather","get_forecast"],` +
					`"tools":[{"name":"get_weather","description":"old schema","input_schema":{"type":"object"}},` +
					`{"name":"get_forecast","description":"old schema","input_schema":{"type":"object"}}]}}]`),
			}}
			b.InputEventSequence = 4
			for _, count := range []int{3, 2, 1} {
				b.ToolSpecs = b.ToolSpecs[:count]
				p, err := tc.client.Project(t.Context(), model.PrepareInput{
					Context: b, Policy: model.RequestPolicyFromCapabilities(caps),
				})
				require.NoError(t, err)
				require.Contains(t, string(p.Body), "weather")
				require.NotContains(t, string(p.Body), "get_weather")
				require.NotContains(t, string(p.Body), "old schema")
				if count == 3 {
					require.Contains(t, string(p.Body), "Current forecast schema")
				} else {
					require.NotContains(t, string(p.Body), "get_forecast")
				}
			}
		})
	}
}

func TestProviderBaselineTracksWireIdentity(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 100_000, DefaultMaxOutputTokens: 1_000}
	for _, tc := range budgetWireClients(wireClientConfig{capabilities: caps}) {
		t.Run(tc.name, func(t *testing.T) {
			bundle := measuredInputBundle(t, tc.client)
			bundle.SafetyIdentifier = "original-identifier"
			setMeasuredInputFingerprint(t, tc.client, &bundle)
			prepare := func(id string) model.PreparedRequest {
				t.Helper()
				bundle.SafetyIdentifier = id
				p, err := model.PrepareForSend(t.Context(), tc.client, model.PrepareForSendInput{
					Context: bundle, Policy: model.RequestPolicyFromCapabilities(caps),
				})
				require.NoError(t, err)
				return p
			}
			original := prepare(bundle.SafetyIdentifier)
			require.True(t, original.UsesProviderInputUsage)
			sent := strings.Contains(string(original.Body), bundle.SafetyIdentifier)
			for _, id := range []string{"changed-identifier", ""} {
				next := prepare(id)
				require.Equal(t, !sent, next.UsesProviderInputUsage, "identifier %q", id)
				require.Equal(t, !sent, original.InputFingerprint == next.InputFingerprint)
			}
		})
	}
}

func TestProviderBaselineReanchorsAfterModelChange(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 100000, DefaultMaxOutputTokens: 1000}
	clients := adapterWireClients(wireClientConfig{capabilities: caps})
	for i, previous := range clients {
		current := clients[(i+1)%len(clients)]
		t.Run(previous.name+" to "+current.name, func(t *testing.T) {
			bundle := measuredInputBundle(t, previous.client)
			bundle.AgentConfigID, bundle.ConfiguredModelRevisionID = uuid.New(), uuid.New()
			bundle.InputEventSequence = 4
			bundle.Messages = append(bundle.Messages, modelcontext.Message{
				Role: modelprotocol.RoleUser, Sequence: 4, Content: json.RawMessage(`[{"type":"text","text":"switch models"}]`),
			})
			input := model.PrepareForSendInput{Context: bundle, Policy: model.RequestPolicyFromCapabilities(caps)}
			first, err := model.PrepareForSend(t.Context(), current.client, input)
			require.NoError(t, err)
			require.False(t, first.UsesProviderInputUsage)
			require.Contains(t, string(first.Body), "question")
			input.Context.InputEventSequence = 6
			input.Context.Messages = append(input.Context.Messages, modelcontext.Message{
				Role: modelprotocol.RoleAssistant, Sequence: 5, InputEventSequence: 4,
				AgentConfigID: bundle.AgentConfigID, ConfiguredModelRevisionID: bundle.ConfiguredModelRevisionID,
				InputFingerprint:     first.InputFingerprint,
				ProviderReplaySource: model.ProviderReplayIdentityForClient("", current.client),
				Content:              json.RawMessage(`[{"type":"text","text":"new model answer"}]`),
				Usage: modelenvelope.Usage{
					InputTokens:  modelenvelope.Reported(5000),
					OutputTokens: modelenvelope.Reported(10),
				},
			}, modelcontext.Message{
				Role: modelprotocol.RoleUser, Sequence: 6, Content: json.RawMessage(`[{"type":"text","text":"continue"}]`),
			})
			next, err := model.PrepareForSend(t.Context(), current.client, input)
			require.NoError(t, err)
			require.True(t, next.UsesProviderInputUsage)
			require.InDelta(t, 5000, next.InputTokenEstimate, 150)
		})
	}
}

func TestProviderBaselineRequiresSameProviderRoute(t *testing.T) {
	caps := model.Capabilities{ContextWindowTokens: 100000, DefaultMaxOutputTokens: 1000}
	previous := adapterWireClients(wireClientConfig{capabilities: caps})
	current := adapterWireClients(wireClientConfig{capabilities: caps, baseURL: "https://different-provider.test"})
	for i, target := range current {
		t.Run(target.name, func(t *testing.T) {
			bundle := measuredInputBundle(t, previous[i].client)
			prepared, err := model.PrepareForSend(t.Context(), target.client, model.PrepareForSendInput{
				Context: bundle, Policy: model.RequestPolicyFromCapabilities(caps),
			})
			require.NoError(t, err)
			require.False(t, prepared.UsesProviderInputUsage)
		})
	}
}

type projectionCounter struct {
	model.Client
	projections int
}

func (c *projectionCounter) Project(ctx context.Context, in model.PrepareInput) (model.PreparedRequest, error) {
	c.projections++
	return c.Client.Project(ctx, in)
}

func TestEstimatedFitPreservesRequestAndBudgetDecisions(t *testing.T) {
	// The normal admission reserve is smaller than the requested output. A
	// request may fit but still need a smaller wire allowance.
	caps := model.Capabilities{ContextWindowTokens: 10_000, DefaultMaxOutputTokens: 7_000}
	policy := model.RequestPolicyFromCapabilities(caps)
	full := caps.ContextWindowTokens -
		modelcontext.DefaultSafetyMarginTokens(caps.ContextWindowTokens) - policy.MaxOutputTokens
	for _, adapter := range adapterWireClients(wireClientConfig{capabilities: caps}) {
		t.Run(adapter.name, func(t *testing.T) {
			client := &projectionCounter{Client: adapter.client}
			bundle := measuredInputBundle(t, client)
			bundle.InputEventSequence = 4
			bundle.Messages = append(bundle.Messages, modelcontext.Message{
				Role: modelprotocol.RoleUser, Sequence: 4,
				Content: json.RawMessage(`[{"type":"text","text":"next"}]`),
			})
			local, err := client.Prepare(t.Context(), model.PrepareInput{Context: bundle, Policy: policy})
			require.NoError(t, err)
			boundary := full - local.InputTokenEstimate
			require.Positive(t, boundary)
			for _, tc := range []struct {
				name     string
				reported int
				stale    bool
			}{
				{"exact fit", boundary, false},
				{"stale within bound", 1, true},
				{"past bound", boundary + 1, false},
				{"clamp", 2_600, false},
				{"compact", 6_000, false},
				{"stale", 6_000, true},
				{"overflow", math.MaxInt, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					bundle.Messages[1].Usage.InputTokens = modelenvelope.Reported(tc.reported)
					input := model.PrepareForSendInput{Context: bundle, Policy: policy}
					if tc.stale {
						input.Context.SystemPrompt = "changed"
					}
					client.projections = 0
					want, err := model.PrepareForSend(t.Context(), client, input)
					require.NoError(t, err)
					require.Positive(t, client.projections)
					client.projections = 0
					input.AllowEstimatedFit = true
					got, err := model.PrepareForSend(t.Context(), client, input)
					require.NoError(t, err)
					if tc.reported <= boundary {
						require.Zero(t, client.projections)
						require.Equal(t, !tc.stale, want.UsesProviderInputUsage)
						require.False(t, got.UsesProviderInputUsage)
						require.Equal(t, want.InputBudget.UsableInputTokens, got.InputBudget.UsableInputTokens)
						require.Equal(t, want.InputBudget.Fits(), got.InputBudget.Fits())
						require.Equal(t, want.Body, got.Body)
						require.Equal(t, want.InputFingerprint, got.InputFingerprint)
						require.Equal(t, want.MaxOutputTokens, got.MaxOutputTokens)
					} else {
						require.Positive(t, client.projections)
						require.Equal(t, want, got)
					}
				})
			}
		})
	}
}
