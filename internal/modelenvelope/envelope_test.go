package modelenvelope

import (
	"encoding/json"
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

func TestNormalizeUsageKeepsAnUnknownInputSplit(t *testing.T) {
	for name, tt := range map[string]struct{ usage, want Usage }{
		"total beyond cache reads stays unsplit": {
			Usage{InputTokens: 5253, CacheReadTokens: 1000, OutputTokens: 257, InputSplitUnknown: true},
			Usage{InputTokens: 5253, CacheReadTokens: 1000, OutputTokens: 257, InputSplitUnknown: true, Incomplete: true},
		},
		"total equal to cache reads is fully known": {
			Usage{InputTokens: 1000, CacheReadTokens: 1000, InputSplitUnknown: true},
			Usage{InputTokens: 1000, CacheReadTokens: 1000},
		},
		"known uncached tokens contradict an unknown split": {
			Usage{InputTokens: 100, UncachedInputTokens: 60, InputSplitUnknown: true},
			Usage{},
		},
	} {
		require.Equal(t, tt.want, NormalizeUsage(tt.usage), name)
	}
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
