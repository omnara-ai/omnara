package tools

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEditFileTextMissingExecutable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := editFileText(t.Context(), nil, "")
	require.ErrorIs(t, err, errFileToolUnavailable, "missing executable")
	require.Contains(t, err.Error(), "use storage_write with content", "missing executable")
}

func TestStorageWriteInput(t *testing.T) {
	tool, ok, err := toolImplementationFor(toolcatalog.ToolTypeBuiltIn, toolcatalog.ToolNameStorageWrite)
	require.NoError(t, err, "storage_write registration")
	require.True(t, ok, "storage_write registration")
	for _, test := range []struct {
		input string
		valid bool
	}{
		{`{"path":"/memory/notes/a.txt","content":""}`, true},
		{`{"path":"/memory/notes/a.txt","content":"é😀","append":true}`, true},
		{`{"path":"/memory/notes/a.txt","script":""}`, true},
		{`{"path":"/memory/notes/a.txt","content":"x","force":true}`, true},
		{`{"path":"/memory/notes/a.txt"}`, false},
		{`{"path":"/memory/notes/a.txt","content":null}`, false},
		{`{"path":"/memory/notes/a.txt","content":"","script":""}`, false},
		{`{"path":"/memory/notes/a.txt","script":"d","append":true}`, false},
		{`{"path":"/memory/notes/a.txt","content":"x","force":"yes"}`, false},
		{`{"path":"/memory/notes/a.txt","content":"x","expected_digest":"sha256:` + strings.Repeat("a", 64) + `"}`, false},
		{`{"path":"/memory/notes/a.txt","content":"\u0000"}`, false},
		{`{"path":"/memory/notes/a.txt","script":"\u0000"}`, false},
		{`{"path":"/artifacts","content":"x"}`, false},
		{`{"path":"/memory/notes/../a.txt","content":"x"}`, false},
		{`{"path":"/memory/notes/*.txt","content":"x"}`, false},
		{`{"path":"/memory/notes/a.txt","content":"x","extra":true}`, false},
	} {
		err := tool.validateInput(json.RawMessage(test.input))
		assert.Equal(t, test.valid, err == nil, "input %s: %v", test.input, err)
	}
	for field, limit := range map[string]int{"content": daemonprotocol.MaxFileTransferBytes, "script": 64 * 1024} {
		raw, err := json.Marshal(map[string]any{"path": "/memory/notes/a.txt", field: strings.Repeat("x", limit+1)})
		require.NoError(t, err)
		assert.Error(t, tool.validateInput(raw), "oversized %s accepted", field)
	}
}
