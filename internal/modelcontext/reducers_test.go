package modelcontext

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestToolOutputReducerCreatesPreviewWithoutMutatingOriginal(t *testing.T) {
	original := json.RawMessage(`[{"type":"structured_data","value":{"stdout":"abcdefghijklmnopqrstuvwxyz"}}]`)
	reduced, err := (ToolOutputReducer{PreviewBytes: 20}).Reduce(original)
	require.NoError(t, err, "reduce tool output")
	require.Equal(t, `[{"type":"structured_data","value":{"stdout":"abcdefghijklmnopqrstuvwxyz"}}]`, string(original),
		"original was mutated")
	var parts []map[string]any
	require.NoError(t, json.Unmarshal(reduced, &parts), "reduced output is not content parts")
	require.Len(t, parts, 1, "reduced parts %s", string(reduced))
	omittedBytes, omittedBytesOK := parts[0]["omitted_bytes"].(float64)
	text, textOK := parts[0]["text"].(string)
	if parts[0]["type"] != "text" ||
		parts[0]["reduced"] != true ||
		parts[0]["reducer_version"] != toolOutputReducerVersion ||
		!omittedBytesOK || omittedBytes <= 0 ||
		!textOK ||
		!strings.Contains(text, "omitted") ||
		!strings.HasPrefix(text, `[{"type":"struc`) ||
		!strings.HasSuffix(text, `z"}}]`) {
		t.Fatalf("unexpected reduced parts: %s", string(reduced))
	}
}
