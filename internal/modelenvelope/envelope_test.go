package modelenvelope

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/stretchr/testify/require"
)

func TestNormalizeToolInput(t *testing.T) {
	tests := []struct {
		name    string
		input   json.RawMessage
		want    string
		wantErr bool
	}{
		{name: "missing", wantErr: true},
		{name: "whitespace", input: json.RawMessage(" \n\t"), wantErr: true},
		{name: "null", input: json.RawMessage(`null`), wantErr: true},
		{name: "object", input: json.RawMessage(` {"count":1} `), want: `{"count":1}`},
		{name: "array", input: json.RawMessage(`[]`), wantErr: true},
		{name: "string", input: json.RawMessage(`"value"`), wantErr: true},
		{name: "number", input: json.RawMessage(`1`), wantErr: true},
		{name: "boolean", input: json.RawMessage(`true`), wantErr: true},
		{name: "malformed", input: json.RawMessage(`{`), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeToolInput(tt.input)
			if tt.wantErr {
				require.Error(t, err, "NormalizeToolInput(%s) succeeded", tt.input)
				return
			}
			require.NoError(t, err, "NormalizeToolInput(%s)", tt.input)
			require.Equal(t, tt.want, string(got), "NormalizeToolInput(%s) = %s", tt.input, got)
			require.NoError(t, ValidateToolInput(got), "normalized tool input is not canonical")
		})
	}
}

func TestNormalizeUsageKeepsUnknownCountsUnknown(t *testing.T) {
	for name, tt := range map[string]struct{ usage, want Usage }{
		"an unknown split stays unsplit": {
			Usage{InputTokens: Reported(5253), CacheReadTokens: Reported(1000), OutputTokens: Reported(257)},
			Usage{InputTokens: Reported(5253), CacheReadTokens: Reported(1000), OutputTokens: Reported(257)},
		},
		"a known split derives the uncached input": {
			Usage{InputTokens: Reported(100), CacheReadTokens: Reported(30), CacheWriteTokens: Reported(10)},
			Usage{InputTokens: Reported(100), UncachedInputTokens: Reported(60), CacheReadTokens: Reported(30),
				CacheWriteTokens: Reported(10)},
		},
		"reported zeros stay reported": {
			Usage{InputTokens: Reported(5000), CacheReadTokens: Reported(0), CacheWriteTokens: Reported(0),
				OutputTokens: Reported(0)},
			Usage{InputTokens: Reported(5000), UncachedInputTokens: Reported(5000), CacheReadTokens: Reported(0),
				CacheWriteTokens: Reported(0), OutputTokens: Reported(0)},
		},
		"uncached input that contradicts the split is rejected": {
			Usage{InputTokens: Reported(100), UncachedInputTokens: Reported(60), CacheReadTokens: Reported(0),
				CacheWriteTokens: Reported(0)},
			Usage{},
		},
		"uncached input without a cache split leaves the rest unknown": {
			Usage{InputTokens: Reported(100), UncachedInputTokens: Reported(60), OutputTokens: Reported(5)},
			Usage{InputTokens: Reported(100), UncachedInputTokens: Reported(60), OutputTokens: Reported(5)},
		},
		"uncached input beyond what the known cache counts leave is rejected": {
			Usage{InputTokens: Reported(100), UncachedInputTokens: Reported(60), CacheReadTokens: Reported(50)},
			Usage{},
		},
		"cache reads beyond the input are rejected": {
			Usage{InputTokens: Reported(10), CacheReadTokens: Reported(11)},
			Usage{},
		},
		"cache counts too large to subtract are rejected": {
			Usage{InputTokens: Reported(1), CacheReadTokens: Reported(math.MaxInt), CacheWriteTokens: Reported(math.MaxInt)},
			Usage{},
		},
		"reasoning beyond the output is rejected": {
			Usage{OutputTokens: Reported(2), ReasoningTokens: Reported(3)},
			Usage{},
		},
	} {
		require.Equal(t, tt.want, NormalizeUsage(tt.usage), name)
	}
}

func TestReportedCountJSONKeepsZerosAndOmitsUnknowns(t *testing.T) {
	unknown, err := json.Marshal(ReportedCount{})
	require.NoError(t, err)
	require.Equal(t, "null", string(unknown))

	encoded, err := json.Marshal(Usage{InputTokens: Reported(5000), OutputTokens: Reported(0)})
	require.NoError(t, err)
	require.JSONEq(t, `{"input_tokens_total":5000,"output_tokens_total":0}`, string(encoded))
	var decoded Usage
	require.NoError(t, json.Unmarshal([]byte(`{"input_tokens_total":5000,"output_tokens_total":0,
		"cache_read_input_tokens":null}`), &decoded))
	require.Equal(t, Usage{InputTokens: Reported(5000), OutputTokens: Reported(0)}, decoded)
}

func TestResponseEnvelopeValidationRejectsInvalidReplayPayload(t *testing.T) {
	envelope := ResponseEnvelope{
		RequestedProviderModelSlug: "current-model",
		APIFormat:                  "openai-responses",
		APIVariant:                 "default",
		ProviderReplay:             json.RawMessage(`null`),
		Normalized: ResponseNormalized{
			StopReason: StopReasonEndTurn,
			Content:    []ResponsePart{{Type: ResponsePartTypeText, Text: "hello"}},
		},
	}
	require.Error(t, envelope.Validate(), "response envelope accepted a null replay payload")
}

func TestReplayCompatibilityRequiresExactOrigin(t *testing.T) {
	source := ProviderReplayIdentity{
		ModelProviderConfigID:      "00000000-0000-4000-8000-000000000001",
		RequestedProviderModelSlug: "model",
		APIFormat:                  "openai-responses",
		APIVariant:                 "default",
	}
	require.True(t, source.Matches(source), "replay source did not match itself")
	for _, mismatch := range []struct {
		providerConfigID string
		apiFormat        modelprotocol.APIFormat
		variant          modelprotocol.APIVariant
		model            string
	}{
		{"00000000-0000-4000-8000-000000000002", "openai-responses", "default", "model"},
		{"00000000-0000-4000-8000-000000000001", "anthropic-messages", "default", "model"},
		{"00000000-0000-4000-8000-000000000001", "openai-responses", "other", "model"},
		{"00000000-0000-4000-8000-000000000001", "openai-responses", "default", "other-model"},
	} {
		require.False(t, source.Matches(ProviderReplayIdentity{
			ModelProviderConfigID:      mismatch.providerConfigID,
			RequestedProviderModelSlug: mismatch.model,
			APIFormat:                  mismatch.apiFormat,
			APIVariant:                 mismatch.variant,
		}), "replay matched incompatible source: %+v", mismatch)
	}
}
