package modelenvelope

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProviderMetadataSerializesWithoutUnsafeValues(t *testing.T) {
	got, err := json.Marshal(ProviderMetadata{OpenRouter: OpenRouterMetadata{Provider: "Moon\x00shot"}})
	require.NoError(t, err, "unsafe metadata serialized as %s", got)
	require.Equal(t, `{}`, string(got), "unsafe metadata serialized as %s", got)
	got, err = json.Marshal(ProviderMetadata{OpenRouter: OpenRouterMetadata{Provider: "Moonshot AI"}})
	require.NoError(t, err, "safe metadata serialized as %s", got)
	require.Equal(t, `{"openrouter":{"provider":"Moonshot AI"}}`, string(got), "safe metadata serialized as %s", got)
}

func TestProviderMetadataDecodesLeniently(t *testing.T) {
	for _, raw := range []string{`{"openrouter":"not an object"}`, `{"openrouter":{"provider":7}}`, `[]`} {
		var decoded ProviderMetadata
		if err := json.Unmarshal([]byte(raw), &decoded); err != nil || decoded != (ProviderMetadata{}) {
			t.Fatalf("%s decoded as %+v (%v), want empty and no error", raw, decoded, err)
		}
	}
	var decoded ProviderMetadata
	require.NoError(t, json.Unmarshal([]byte(`{"openrouter":{"provider":"Moonshot AI"},"future":{"x":1}}`), &decoded),
		"decoded = %+v", decoded)
	require.Equal(t, "Moonshot AI", decoded.OpenRouter.Provider, "decoded = %+v", decoded)
}

func TestCachedAudioTokensDistinguishesOmittedFromZero(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cached *int
		want   string
	}{
		{name: "omitted", cached: nil, want: `{"input_audio_tokens":5}`},
		{name: "explicit zero", cached: new(0), want: `{"input_audio_tokens":5,"cached_audio_tokens":0}`},
		{name: "negative dropped", cached: new(-1), want: `{"input_audio_tokens":5}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := json.Marshal(ProviderMetadata{InputAudioTokens: 5, CachedAudioTokens: tc.cached})
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(got))
			var decoded ProviderMetadata
			require.NoError(t, json.Unmarshal(got, &decoded))
			if tc.cached == nil || *tc.cached < 0 {
				require.Nil(t, decoded.CachedAudioTokens)
			} else {
				require.Equal(t, tc.cached, decoded.CachedAudioTokens)
			}
		})
	}
}

func TestProviderMetadataDropsUnsafeSharedFields(t *testing.T) {
	for _, tier := range []string{"fl\x00ex", strings.Repeat("x", maxRateClassBytes+1)} {
		got, err := json.Marshal(ProviderMetadata{ServiceTier: tier, InputAudioTokens: -1})
		require.NoError(t, err)
		require.JSONEq(t, `{}`, string(got))
	}
}

func TestProviderMetadataReadsLegacyPerProviderFields(t *testing.T) {
	for _, tc := range []struct {
		name, raw, rewritten string
		want                 ProviderMetadata
	}{
		{
			name:      "openai",
			raw:       `{"openai":{"service_tier":"flex","input_audio_tokens":5}}`,
			want:      ProviderMetadata{ServiceTier: "flex", InputAudioTokens: 5},
			rewritten: `{"service_tier":"flex","input_audio_tokens":5}`,
		},
		{
			name:      "anthropic keeps its own fields",
			raw:       `{"anthropic":{"service_tier":"priority","speed":"fast"}}`,
			want:      ProviderMetadata{ServiceTier: "priority", Anthropic: AnthropicMetadata{Speed: "fast"}},
			rewritten: `{"service_tier":"priority","anthropic":{"speed":"fast"}}`,
		},
		{
			name: "shared fields win",
			raw: `{"service_tier":"default","input_audio_tokens":7,` +
				`"openai":{"service_tier":"flex","input_audio_tokens":5}}`,
			want:      ProviderMetadata{ServiceTier: "default", InputAudioTokens: 7},
			rewritten: `{"service_tier":"default","input_audio_tokens":7}`,
		},
		{
			name:      "malformed legacy fields are ignored",
			raw:       `{"openrouter":{"provider":"Moonshot AI"},"openai":{"service_tier":7}}`,
			want:      ProviderMetadata{OpenRouter: OpenRouterMetadata{Provider: "Moonshot AI"}},
			rewritten: `{"openrouter":{"provider":"Moonshot AI"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var decoded ProviderMetadata
			require.NoError(t, json.Unmarshal([]byte(tc.raw), &decoded))
			require.Equal(t, tc.want, decoded)
			got, err := json.Marshal(decoded)
			require.NoError(t, err)
			require.JSONEq(t, tc.rewritten, string(got))
		})
	}
}
