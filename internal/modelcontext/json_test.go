package modelcontext

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStructuredDataTextUndoesHTMLEscapes(t *testing.T) {
	literalEscape := "literal \\" + "u003c stays"
	lineSeparators := string([]rune{0x2028, 0x2029})
	raw, err := json.Marshal(map[string]string{
		"html":      "<b>a & b</b>" + lineSeparators,
		"backslash": literalEscape,
	})
	require.NoError(t, err)
	got := StructuredDataText(raw)
	want := `{"backslash":"literal \\` + "u003c" + ` stays","html":"<b>a & b</b>` + lineSeparators + `"}`
	require.Equal(t, want, got, "StructuredDataText")
	var decoded map[string]string
	require.NoError(t, json.Unmarshal([]byte(got), &decoded), "rendered text is no longer valid JSON")
	require.Equal(t, literalEscape, decoded["backslash"], "escaped backslash was rewritten")
}

func TestStructuredDataTextLiftsMultilineFieldsVerbatim(t *testing.T) {
	output := "line \"one\"\n\tpath\\to <x> & y\n"
	raw, err := json.Marshal(struct {
		ProcessID string `json:"process_id"`
		Output    string `json:"output"`
		Done      bool   `json:"done"`
	}{ProcessID: "prc_1", Output: output, Done: true})
	require.NoError(t, err)
	want := `{"process_id":"prc_1","done":true}` + "\n\n<output>\n" + output + "</output>"
	require.Equal(t, want, StructuredDataText(raw), "StructuredDataText")
}

func TestStructuredDataTextOmitsEmptyMetadata(t *testing.T) {
	raw := json.RawMessage(`{"content":"a\nb"}`)
	if got, want := StructuredDataText(raw), "<content>\na\nb</content>"; got != want {
		t.Fatalf("StructuredDataText = %q, want %q", got, want)
	}
}

func TestStructuredDataTextKeepsSingleLineJSON(t *testing.T) {
	raw := json.RawMessage(`{"nested":{"text":"a\nb"},"list":["x"],"s":"one line"}`)
	require.Equal(t, string(raw), StructuredDataText(raw), "StructuredDataText %s", raw)
}
