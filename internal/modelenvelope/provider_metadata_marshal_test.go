package modelenvelope

import (
	"encoding/json"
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

func TestGeminiCachedAudioTokensDistinguishesOmittedFromZero(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cached *int
		want   string
	}{
		{name: "omitted", cached: nil, want: `{"gemini":{"input_audio_tokens":5}}`},
		{name: "explicit zero", cached: new(0), want: `{"gemini":{"input_audio_tokens":5,"cached_audio_tokens":0}}`},
		{name: "negative dropped", cached: new(-1), want: `{"gemini":{"input_audio_tokens":5}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := json.Marshal(ProviderMetadata{Gemini: GeminiMetadata{InputAudioTokens: 5, CachedAudioTokens: tc.cached}})
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(got))
			var decoded ProviderMetadata
			require.NoError(t, json.Unmarshal(got, &decoded))
			if tc.cached == nil || *tc.cached < 0 {
				require.Nil(t, decoded.Gemini.CachedAudioTokens)
			} else {
				require.Equal(t, tc.cached, decoded.Gemini.CachedAudioTokens)
			}
		})
	}
}
