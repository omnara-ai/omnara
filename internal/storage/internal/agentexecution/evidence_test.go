package agentexecution

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprice"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestBindToolCallsUsesProviderEnvelopeAsCanonicalSource(t *testing.T) {
	id := uuid.New()
	envelope := modelenvelope.ResponseEnvelope{
		Normalized: modelenvelope.ResponseNormalized{
			Content: []modelenvelope.ResponsePart{
				{Type: modelenvelope.ResponsePartTypeText, Text: "before"},
				{
					Type:           modelenvelope.ResponsePartTypeToolCall,
					ProviderCallID: "call_1",
					ToolName:       "lookup_customer",
					ToolInput:      json.RawMessage(`{"email":"ada@example.com"}`),
				},
			},
		},
	}
	_, calls, err := outputParts(envelope, []ToolProposal{{
		ID:             id,
		ProviderCallID: "call_1",
		Type:           toolcatalog.ToolTypeCustom,
	}})
	require.NoError(t, err, "bind tool calls")
	require.Len(t, calls, 1, "bound tool call")
	require.Equal(t, id, calls[0].ID, "bound tool call")
	require.Equal(t, "call_1", calls[0].ProviderCallID, "bound tool call")
	require.Equal(t, "lookup_customer", calls[0].Name, "bound tool call")
	require.Equal(t, `{"email":"ada@example.com"}`, string(calls[0].Input), "bound tool call")
	require.Equal(t, toolcatalog.ToolTypeCustom, calls[0].Type, "bound tool call")
}

func TestBindToolCallsRequiresExactProviderCallCoverage(t *testing.T) {
	envelope := modelenvelope.ResponseEnvelope{
		Normalized: modelenvelope.ResponseNormalized{
			Content: []modelenvelope.ResponsePart{{
				Type:           modelenvelope.ResponsePartTypeToolCall,
				ProviderCallID: "call_1",
				ToolName:       "run_command",
				ToolInput:      json.RawMessage(`{"command":"true"}`),
			}},
		},
	}
	for _, bindings := range [][]ToolProposal{
		{{ProviderCallID: "call_other", Type: toolcatalog.ToolTypeBuiltIn}},
		{
			{ProviderCallID: "call_1", Type: toolcatalog.ToolTypeBuiltIn},
			{ProviderCallID: "call_extra", Type: toolcatalog.ToolTypeBuiltIn},
		},
	} {
		_, _, err := outputParts(envelope, bindings)
		require.Error(t, err, "bindings %+v did not fail", bindings)
	}
}

func TestBindToolCallsRejectsInvalidToolInput(t *testing.T) {
	for _, input := range []json.RawMessage{
		json.RawMessage(`{"command":`),
		json.RawMessage(`null`),
		json.RawMessage(`[]`),
		json.RawMessage(`"command"`),
	} {
		envelope := modelenvelope.ResponseEnvelope{
			Normalized: modelenvelope.ResponseNormalized{
				Content: []modelenvelope.ResponsePart{{
					Type:           modelenvelope.ResponsePartTypeToolCall,
					ProviderCallID: "call_1",
					ToolName:       "run_command",
					ToolInput:      input,
				}},
			},
		}
		_, _, err := outputParts(envelope, []ToolProposal{{
			ID:             uuid.New(),
			ProviderCallID: "call_1",
			Type:           toolcatalog.ToolTypeBuiltIn,
		}})
		require.Error(t, err, "outputParts accepted input %s", input)
	}
}

func TestModelUsageForStorageNormalizesProviderUsage(t *testing.T) {
	usage := normalizedUsage(modelenvelope.Usage{
		InputTokens:      modelenvelope.Reported(20),
		OutputTokens:     modelenvelope.Reported(7),
		ReasoningTokens:  modelenvelope.Reported(3),
		CacheReadTokens:  modelenvelope.Reported(8),
		CacheWriteTokens: modelenvelope.Reported(2),
	})
	if usage != (modelenvelope.Usage{
		InputTokens:         modelenvelope.Reported(20),
		UncachedInputTokens: modelenvelope.Reported(10),
		OutputTokens:        modelenvelope.Reported(7),
		ReasoningTokens:     modelenvelope.Reported(3),
		CacheReadTokens:     modelenvelope.Reported(8),
		CacheWriteTokens:    modelenvelope.Reported(2),
	}) {
		t.Fatalf("normalized usage = %+v", usage)
	}
}

func TestModelUsageForStorageDropsInvalidOrUnrepresentableUsage(t *testing.T) {
	tests := []modelenvelope.Usage{
		{InputTokens: modelenvelope.Reported(-1)},
		{InputTokens: modelenvelope.Reported(math.MaxInt32 + 1)},
		{InputTokens: modelenvelope.Reported(10), OutputTokens: modelenvelope.Reported(2),
			ReasoningTokens: modelenvelope.Reported(3)},
		{InputTokens: modelenvelope.Reported(10), CacheReadTokens: modelenvelope.Reported(11)},
	}
	for _, usage := range tests {
		if got := normalizedUsage(usage); got != (modelenvelope.Usage{}) {
			t.Fatalf("invalid usage %+v normalized to %+v", usage, got)
		}
	}
}
func TestEvidenceIdentityAndCost(t *testing.T) {
	for _, e := range []ModelEvidence{{RequestID: "req"},
		{ResponseID: "response"},
		{Cost: "0.01"},
		{Usage: modelenvelope.Usage{InputTokens: modelenvelope.Reported(1)}},
		{APIFormat: "openai-responses"},
		{APIFormat: "openai-responses",
			APIVariant: "default",
			Cost:       "invalid"}} {
		_, err := evidenceParams(e)
		require.Error(t, err)
	}
	for _, cost := range []modelenvelope.ProviderReportedCostUSD{"", "0", "0.0000125", "100"} {
		columns, err := evidenceParams(ModelEvidence{
			APIFormat:  "openai-responses",
			APIVariant: "default",
			Cost:       cost,
			Usage: modelenvelope.Usage{
				InputTokens:         modelenvelope.Reported(10),
				UncachedInputTokens: modelenvelope.Reported(10),
				OutputTokens:        modelenvelope.Reported(4),
			},
		})
		require.NoError(t, err)
		require.EqualValues(t, cost, storeutil.ValueOrZero(columns.Cost))
		require.EqualValues(t, 10, *columns.InputTokens)
		require.EqualValues(t, 10, *columns.UncachedTokens)
		require.EqualValues(t, 4, *columns.OutputTokens)
		require.Nil(t, columns.CacheReadTokens)
		require.Nil(t, columns.CacheWriteTokens)
		require.Nil(t, columns.ReasoningTokens)
	}
}

func TestEvidenceKeepsReportedZerosApartFromUnreportedCounts(t *testing.T) {
	columns, err := evidenceParams(ModelEvidence{
		APIFormat:  "openai-responses",
		APIVariant: "default",
		Usage: modelenvelope.Usage{InputTokens: modelenvelope.Reported(5000), OutputTokens: modelenvelope.Reported(0),
			CacheReadTokens: modelenvelope.Reported(0), CacheWriteTokens: modelenvelope.Reported(0)},
	})
	require.NoError(t, err)
	require.EqualValues(t, 5000, *columns.InputTokens)
	require.EqualValues(t, 5000, *columns.UncachedTokens)
	require.EqualValues(t, 0, *columns.OutputTokens, "a reported zero is stored as 0")
	require.EqualValues(t, 0, *columns.CacheReadTokens)
	require.Nil(t, columns.ReasoningTokens, "an unreported count is stored as NULL")
}

func TestEffectiveCostWithPartialCacheUsage(t *testing.T) {
	pricer, err := modelprice.New()
	require.NoError(t, err)
	h := Handle{unit: &Unit{cell: &AgentCell{costEstimator: pricer}}}
	row := executiondb.ReadExecutionAttemptRow{
		ProviderModelSlug: "claude-sonnet-4-5-20250929",
		Pricing:           &modelprice.Pricing{Input: "2", CacheRead: "0.5", Output: "5"},
	}
	evidence := ModelEvidence{
		APIFormat: modelprotocol.APIFormatAnthropicMessages, APIVariant: modelprotocol.APIVariantDefault,
		BaseURL: "https://api.anthropic.com/v1",
		Usage: modelenvelope.Usage{
			UncachedInputTokens: modelenvelope.Reported(200), CacheReadTokens: modelenvelope.Reported(800),
			OutputTokens: modelenvelope.Reported(100),
		},
	}
	cost, kind := h.effectiveCost(t.Context(), row, evidence)
	require.Equal(t, "custom", storeutil.ValueOrZero(kind))
	require.Equal(t, "0.0013", storeutil.ValueOrZero(cost))
	columns, err := evidenceParams(evidence)
	require.NoError(t, err)
	require.Nil(t, columns.InputTokens)
	require.Nil(t, columns.CacheWriteTokens)

	evidence.Usage.CacheReadTokens = modelenvelope.Reported(math.MaxInt32)
	cost, _ = h.effectiveCost(t.Context(), row, evidence)
	require.Nil(t, cost, "the combined input exceeds the token limit")

	evidence.Usage.CacheReadTokens = modelenvelope.ReportedCount{}
	chat := ModelEvidence{
		APIFormat: modelprotocol.APIFormatOpenAIChatCompletions, APIVariant: modelprotocol.APIVariantOpenRouter,
		Usage: evidence.Usage, Cost: "0.05",
	}
	cost, kind = h.effectiveCost(t.Context(), row, chat)
	require.Equal(t, "provider_reported", storeutil.ValueOrZero(kind))
	require.EqualValues(t, chat.Cost, storeutil.ValueOrZero(cost))

	row.Pricing = nil
	cost, kind = h.effectiveCost(t.Context(), row, evidence)
	require.Equal(t, "estimated", storeutil.ValueOrZero(kind))
	require.Equal(t, "0.0021", storeutil.ValueOrZero(cost))
}
