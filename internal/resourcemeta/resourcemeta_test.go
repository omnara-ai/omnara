package resourcemeta

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidate(t *testing.T) {
	tooManyEntries := Metadata{}
	for i := range MaxEntries + 1 {
		tooManyEntries[fmt.Sprintf("key-%d", i)] = "value"
	}

	valid := []struct {
		name     string
		metadata Metadata
	}{
		{name: "nil", metadata: nil},
		{name: "empty", metadata: Metadata{}},
		{name: "string values", metadata: Metadata{"team": "support", "region": "us-east-1"}},
		{
			name:     "boundary sizes",
			metadata: Metadata{strings.Repeat("k", MaxKeyLength): strings.Repeat("v", MaxValueLength)},
		},
	}
	for _, tt := range valid {
		t.Run("valid/"+tt.name, func(t *testing.T) {
			require.NoError(t, tt.metadata.Validate(), "validate %v", tt.metadata)
		})
	}

	invalid := []struct {
		name     string
		metadata Metadata
	}{
		{name: "empty key", metadata: Metadata{"": "value"}},
		{name: "oversized key", metadata: Metadata{strings.Repeat("k", MaxKeyLength+1): "v"}},
		{name: "oversized value", metadata: Metadata{"k": strings.Repeat("v", MaxValueLength+1)}},
		{name: "NUL key", metadata: Metadata{"before\x00after": "value"}},
		{name: "NUL value", metadata: Metadata{"key": "before\x00after"}},
		{name: "invalid UTF-8 key", metadata: Metadata{string([]byte{0xff}): "value"}},
		{name: "invalid UTF-8 value", metadata: Metadata{"key": string([]byte{0xff})}},
		{name: "too many entries", metadata: tooManyEntries},
	}
	for _, tt := range invalid {
		t.Run("invalid/"+tt.name, func(t *testing.T) {
			require.Error(t, tt.metadata.Validate(), "validate %v passed, want error", tt.metadata)
		})
	}
}

func TestJSONRoundTrip(t *testing.T) {
	raw, err := Metadata(nil).JSON()
	require.NoError(t, err, "encode nil metadata")
	require.Equal(t, "{}", string(raw), "nil metadata encoded as %s, want {}", raw)
	decoded, err := FromJSON(nil)
	require.NoError(t, err, "decode empty column")
	require.NotNil(t, decoded, "decode empty column")
	require.Len(t, decoded, 0, "decode empty column")
	_, err = FromJSON([]byte(`["a"]`))
	require.Error(t, err, "decoding a JSON array passed, want error")
	_, err = FromJSON([]byte(`{"count":3}`))
	require.Error(t, err, "decoding a non-string value passed, want error")
	decoded, err = FromJSON([]byte(`{"team":"support"}`))
	require.NoError(t, err, "decode metadata")
	require.Equal(t, "support", decoded["team"], "decode metadata = %v", decoded)
}
