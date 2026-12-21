package executionstore

import (
	"encoding/json"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestToolResultContentBlocksCanonicalizeToPersistedShape(t *testing.T) {
	artifactID := "018ffc6b-7f1a-7828-8687-93aa210f5f4a"
	input := json.RawMessage(`[
		{"type":"text","text":"before"},
		{"type":"structured_data","value":{"runtime_lock_id":"domain value","items":[1,true,null]}},
		{"type":"media_ref","artifact_id":"` + artifactID + `","exclude_from_model_context":true},
		{"type":"text","text":"after"}
	]`)
	blocks, err := parseToolResultContentBlocks(input)
	require.NoError(t, err, "parse tool result content blocks")
	require.Equal(t, 4, len(blocks), "content blocks")
	canonical, err := marshalToolResultContentBlocks(blocks)
	require.NoError(t, err, "marshal tool result content blocks")
	require.True(t, sameJSON(canonical, input), "canonical content blocks = %s, want %s", canonical, input)
}

func TestContentBlockMetadataCanonicalizesToPersistedShape(t *testing.T) {
	artifactID := "018ffc6b-7f1a-7828-8687-93aa210f5f4a"
	tests := []struct {
		name    string
		input   json.RawMessage
		parse   func(json.RawMessage) ([]CreateContentBlockInput, error)
		marshal func([]CreateContentBlockInput) (json.RawMessage, error)
	}{
		{
			name:    "agent input",
			input:   json.RawMessage(`[{"type":"text","text":"hello","metadata":{"omnara_hidden":"true"}}]`),
			parse:   parseAgentInputContentBlocks,
			marshal: marshalAgentInputContentBlocks,
		},
		{
			name: "tool result",
			input: json.RawMessage(`[` +
				`{"type":"structured_data","value":{"ok":true},"metadata":{"source":"test"}},` +
				`{"type":"media_ref","artifact_id":"` + artifactID + `","metadata":{"position":"2"}}` +
				`]`),
			parse:   parseToolResultContentBlocks,
			marshal: marshalToolResultContentBlocks,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			blocks, err := test.parse(test.input)
			require.NoError(t, err, "parse content blocks")
			canonical, err := test.marshal(blocks)
			require.NoError(t, err, "marshal content blocks")
			require.True(t, sameJSON(canonical, test.input), "canonical content blocks = %s, want %s", canonical, test.input)
		})
	}
}

func TestContentBlockMetadataRequiresObject(t *testing.T) {
	_, err := parseAgentInputContentBlocks(json.RawMessage(`[{"type":"text","text":"hello","metadata":true}]`))
	require.Error(t, err, "invalid metadata error")
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "invalid metadata error")
}

func TestToolResultContentBlocksRejectUnpersistedEnvelopeFields(t *testing.T) {
	tests := []struct {
		name  string
		input json.RawMessage
	}{
		{
			name:  "unknown field",
			input: json.RawMessage(`[{"type":"structured_data","value":{"ok":true},"transport_metadata":"discarded"}]`),
		},
		{
			name: "provider replay metadata",
			input: json.RawMessage(
				`[{"type":"media_ref","artifact_id":"018ffc6b-7f1a-7828-8687-93aa210f5f4a","provider_replay":{"item":{"id":"ig_1"}}}]`,
			),
		},
		{
			name: "invalid model context exclusion",
			input: json.RawMessage(
				`[{"type":"media_ref","artifact_id":"018ffc6b-7f1a-7828-8687-93aa210f5f4a","exclude_from_model_context":"yes"}]`,
			),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseToolResultContentBlocks(test.input)
			require.Error(t, err, "invalid tool result field error")
			require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "invalid tool result field error")
		})
	}
}

func TestToolResultContentBlocksAllowEmptyText(t *testing.T) {
	input := json.RawMessage(`[{"type":"text","text":""}]`)
	blocks, err := parseToolResultContentBlocks(input)
	require.NoError(t, err, "parse empty text block")
	require.Len(t, blocks, 1, "empty text blocks")
	require.Equal(t, ContentBlockKindText, blocks[0].BlockKind, "empty text blocks")
	require.Empty(t, blocks[0].TextContent, "empty text blocks")
}

func TestContentBlocksRejectDatabaseUnsafeStrings(t *testing.T) {
	for _, test := range []struct {
		name  string
		parse func(json.RawMessage) ([]CreateContentBlockInput, error)
		input json.RawMessage
	}{
		{
			name:  "agent input text",
			parse: parseAgentInputContentBlocks,
			input: json.RawMessage(`[{"type":"text","text":"before\u0000after"}]`),
		},
		{
			name:  "tool result text",
			parse: parseToolResultContentBlocks,
			input: json.RawMessage(`[{"type":"text","text":"before\u0000after"}]`),
		},
		{
			name:  "structured data value",
			parse: parseToolResultContentBlocks,
			input: json.RawMessage(`[{"type":"structured_data","value":{"nested":["before\u0000after"]}}]`),
		},
		{
			name:  "structured data key",
			parse: parseToolResultContentBlocks,
			input: json.RawMessage(`[{"type":"structured_data","value":{"before\u0000after":true}}]`),
		},
		{
			name:  "metadata key",
			parse: parseAgentInputContentBlocks,
			input: json.RawMessage(`[{"type":"text","text":"safe","metadata":{"before\u0000after":"value"}}]`),
		},
		{
			name:  "metadata value",
			parse: parseToolResultContentBlocks,
			input: json.RawMessage(`[{"type":"text","text":"safe","metadata":{"key":"before\u0000after"}}]`),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := test.parse(test.input)
			require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "database-unsafe content error")
			require.Contains(t, err.Error(), "U+0000", "database-unsafe content error")
		})
	}
}

func TestStructuredDataNormalizesUnpairedSurrogates(t *testing.T) {
	blocks, err := parseToolResultContentBlocks(json.RawMessage(
		`[{"type":"structured_data","value":{"\ud800":"before\ud800after"}}]`,
	))
	require.NoError(t, err, "parse structured data")
	var decoded map[string]string
	if err := json.Unmarshal(blocks[0].StructuredData, &decoded); err != nil {
		t.Fatalf("decode normalized structured data %s: %v", blocks[0].StructuredData, err)
	}
	if decoded["\uFFFD"] != "before\uFFFDafter" {
		t.Fatalf("normalized structured data = %s, want replacement characters", blocks[0].StructuredData)
	}
}

func TestStructuredDataNormalizesInvalidUTF8(t *testing.T) {
	input := append([]byte(`[{"type":"structured_data","value":{"message":"before`), 0xff)
	input = append(input, []byte(`after"}}]`)...)
	blocks, err := parseToolResultContentBlocks(input)
	require.NoError(t, err, "parse structured data")
	var decoded map[string]string
	if err := json.Unmarshal(blocks[0].StructuredData, &decoded); err != nil {
		t.Fatalf("decode normalized structured data %s: %v", blocks[0].StructuredData, err)
	}
	if decoded["message"] != "before\uFFFDafter" {
		t.Fatalf("normalized structured data = %s, want replacement character", blocks[0].StructuredData)
	}
}

func TestToolResultContentBlocksRequireTextString(t *testing.T) {
	for _, input := range []json.RawMessage{
		json.RawMessage(`[{"type":"text"}]`),
		json.RawMessage(`[{"type":"text","text":null}]`),
		json.RawMessage(`[{"type":"text","text":7}]`),
	} {
		_, err := parseToolResultContentBlocks(input)
		require.Error(t, err, "invalid text block %s", input)
		require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "invalid text block %s", input)
	}
}

func TestContentBlockInputsUseExactOwnerContracts(t *testing.T) {
	tests := []struct {
		name  string
		parse func(json.RawMessage) ([]CreateContentBlockInput, error)
		input json.RawMessage
	}{
		{
			name:  "agent input rejects legacy discriminator",
			parse: parseAgentInputContentBlocks,
			input: json.RawMessage(`[{"part_kind":"text","text":"hello"}]`),
		},
		{
			name:  "agent input rejects inline media after ingestion",
			parse: parseAgentInputContentBlocks,
			input: json.RawMessage(`[{"type":"media","media_type":"image/png","data":"aGVsbG8="}]`),
		},
		{
			name:  "agent input rejects tool result data",
			parse: parseAgentInputContentBlocks,
			input: json.RawMessage(`[{"type":"structured_data","value":{"ok":true}}]`),
		},
		{
			name:  "agent input rejects model provider replay",
			parse: parseAgentInputContentBlocks,
			input: json.RawMessage(
				`[{"type":"text","text":"hello","provider_replay":{"item":{"signature":"opaque"}}}]`,
			),
		},
		{
			name:  "tool result rejects legacy media alias",
			parse: parseToolResultContentBlocks,
			input: json.RawMessage(`[{"type":"media","artifact_id":"018ffc6b-7f1a-7828-8687-93aa210f5f4a"}]`),
		},
		{
			name:  "tool result rejects model reasoning",
			parse: parseToolResultContentBlocks,
			input: json.RawMessage(`[{"type":"reasoning","text":"private"}]`),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := test.parse(test.input)
			require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "parse content blocks error = %v, want invalid request", err)
		})
	}
}

func TestAgentInputContentBlocksRejectUnknownFields(t *testing.T) {
	_, err := parseAgentInputContentBlocks(json.RawMessage(
		`[{"type":"text","text":"hello","transport_metadata":"discarded"}]`,
	))
	require.Error(t, err, "unknown agent input field error")
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "unknown agent input field error")
}
