package modelenvelope

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProviderMetadataJSONShape(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata ProviderMetadata
		want     string
	}{
		{name: "empty", want: `{}`},
		{
			name:     "openrouter",
			metadata: ProviderMetadata{OpenRouter: OpenRouterMetadata{Provider: "Moonshot AI"}},
			want:     `{"openrouter":{"provider":"Moonshot AI"}}`,
		},
		{
			name:     "provider with null character omitted",
			metadata: ProviderMetadata{OpenRouter: OpenRouterMetadata{Provider: "bad\x00provider"}},
			want:     `{}`,
		},
		{
			name: "oversized provider omitted",
			metadata: ProviderMetadata{OpenRouter: OpenRouterMetadata{
				Provider: strings.Repeat("x", maxProviderNameBytes+1),
			}},
			want: `{}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(tc.metadata)
			require.NoError(t, err, "marshal")
			require.Equal(t, tc.want, string(encoded), "encoded = %s", encoded)
			var decoded ProviderMetadata
			require.NoError(t, json.Unmarshal(encoded, &decoded), "unmarshal")
			reencoded, _ := json.Marshal(decoded)
			require.Equal(t, tc.want, string(reencoded), "round trip = %s", reencoded)
		})
	}
	encoded, err := json.Marshal(ResponseEnvelope{})
	require.NoError(t, err, "marshal envelope")
	require.False(t, bytes.Contains(encoded, []byte("provider_metadata")),
		"empty provider metadata must be omitted from the envelope: %s", encoded)
}
