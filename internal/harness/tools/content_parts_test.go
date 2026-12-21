package tools

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStructuredToolResultContentDoesNotInferContentBlocks(t *testing.T) {
	tests := []struct {
		name  string
		value json.RawMessage
		want  string
	}{
		{name: "null", value: json.RawMessage(`null`), want: `[{"type":"structured_data","value":null}]`},
		{name: "empty object", value: json.RawMessage(`{}`), want: `[{"type":"structured_data","value":{}}]`},
		{
			name:  "array resembling content blocks",
			value: json.RawMessage(`[{"type":"text","text":"domain data"}]`),
			want: `[{"type":"structured_data","value":` +
				`[{"type":"text","text":"domain data"}]}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content, err := structuredToolResultContent(tt.value)
			require.NoError(t, err, "build structured tool result")
			got, err := content.contentParts()
			require.NoError(t, err, "marshal structured tool result")
			require.Equal(t, tt.want, string(got), "content parts = %s", got)
		})
	}
}

func TestToolResultContentPreservesExplicitPartOrder(t *testing.T) {
	structured, err := structuredToolResultPart(map[string]any{"count": 2})
	require.NoError(t, err, "build structured part")
	content := newToolResultContent(textToolResultPart("first"), structured, textToolResultPart("last"))
	got, err := content.contentParts()
	require.NoError(t, err, "marshal tool result content")
	want := `[{"type":"text","text":"first"},` +
		`{"type":"structured_data","value":{"count":2}},` +
		`{"type":"text","text":"last"}]`
	require.Equal(t, want, string(got), "content parts = %s", got)
}

func TestEmptyToolResultContentHasNoBlocks(t *testing.T) {
	got, err := newToolResultContent().contentParts()
	require.NoError(t, err, "marshal empty tool result content")
	require.Equal(t, `[]`, string(got), "content parts = %s, want []", got)
	_, err = (toolResultContent{}).contentParts()
	require.Error(t, err, "unset tool result content should be rejected")
}
