package executionstore

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestToolResultOverflowPreservesContentAndAttachments(t *testing.T) {
	artifactID, imageID := uuid.New(), uuid.New()
	manyParts := make([]map[string]any, 0, 2000)
	for range 2000 {
		manyParts = append(manyParts, map[string]any{"type": "text", "text": "small block with some content"})
	}
	for _, test := range []struct {
		name        string
		parts       json.RawMessage
		contentType string
		hidden      bool
	}{
		{
			name:        "text",
			contentType: "text/plain",
			parts:       mustTestRawJSON(t, []map[string]any{{"type": "text", "text": strings.Repeat("é\t", 30000)}}),
		},
		{
			name: "structured data with media",
			parts: mustTestRawJSON(t, []map[string]any{
				{"type": "structured_data", "value": map[string]any{"large": strings.Repeat("x", 60000)}},
				{"type": "media_ref", "artifact_id": imageID.String()},
			}),
		},
		{name: "many text blocks", parts: mustTestRawJSON(t, manyParts)},
		{name: "text with block metadata", parts: mustTestRawJSON(t, []map[string]any{
			{"type": "text", "text": strings.Repeat("x", 60000),
				"metadata": map[string]string{"source": "crm", "omnara_hidden": "false"}},
		})},
		{name: "hidden text", hidden: true, parts: mustTestRawJSON(t, []map[string]any{
			{"type": "text", "text": strings.Repeat("x", 60000),
				"metadata": map[string]string{"omnara_hidden": "true"}},
		})},
		{name: "hidden structured data", hidden: true, parts: mustTestRawJSON(t, []map[string]any{
			{"type": "structured_data", "value": strings.Repeat("x", 60000),
				"metadata": map[string]string{"omnara_hidden": "true"}},
		})},
		{name: "mixed visible and hidden bundle", hidden: true, parts: mustTestRawJSON(t, []map[string]any{
			{"type": "text", "text": strings.Repeat("visible", 10000)},
			{"type": "text", "text": strings.Repeat("hidden", 10000), "metadata": map[string]string{"omnara_hidden": "true"}},
			{"type": "media_ref", "artifact_id": imageID.String()},
		})},
		{name: "bundle with hidden media", hidden: true, parts: mustTestRawJSON(t, []map[string]any{
			{"type": "structured_data", "value": strings.Repeat("x", 60000)},
			{"type": "media_ref",
				"artifact_id": imageID.String(),
				"metadata":    map[string]string{"omnara_hidden": "true"}},
		})},
		{name: "plaintext with retained hidden blocks",
			contentType: "text/plain",
			parts: mustTestRawJSON(t, []map[string]any{
				{"type": "text", "text": strings.Repeat("visible", 10000)},
				{"type": "structured_data", "value": "hidden", "metadata": map[string]string{"omnara_hidden": "true"}},
				{"type": "media_ref",
					"artifact_id": imageID.String(),
					"metadata":    map[string]string{"omnara_hidden": "true"}},
			})},
		{name: "text with metadata", contentType: "text/plain", parts: mustTestRawJSON(t, []map[string]any{
			{"type": "text", "text": strings.Repeat("TARGET é\n", 8000)},
			{"type": "structured_data", "value": map[string]any{"status_code": 200}},
		})},
		{name: "metadata before text", parts: mustTestRawJSON(t, []map[string]any{
			{"type": "structured_data", "value": map[string]any{"status_code": 200}},
			{"type": "text", "text": strings.Repeat("TARGET é\n", 8000)},
		})},
		{name: "escaped metadata fits inline", contentType: "text/plain", parts: mustTestRawJSON(t, []map[string]any{
			{"type": "text", "text": strings.Repeat("TARGET é\n", 8000)},
			{"type": "structured_data", "value": strings.Repeat("\t", 20900)},
			{"type": "media_ref", "artifact_id": imageID.String()},
		})},
		{name: "escaped metadata exceeds inline budget", parts: mustTestRawJSON(t, []map[string]any{
			{"type": "text", "text": strings.Repeat("TARGET é\n", 8000)},
			{"type": "structured_data", "value": strings.Repeat("\t", 21000)},
		})},
		{name: "multiple large blocks", parts: mustTestRawJSON(t, []map[string]any{
			{"type": "text", "text": strings.Repeat("TARGET é\n", 8000)},
			{"type": "structured_data", "value": map[string]any{"number": 1, "large": strings.Repeat("x", 60000)}},
			{"type": "media_ref", "artifact_id": imageID.String()},
			{"type": "text", "text": "last block"},
		})},
	} {
		t.Run(test.name, func(t *testing.T) {
			parts := test.parts
			inputBlocks, err := parseToolResultContentBlocks(parts)
			require.NoError(t, err)
			overflow, err := prepareToolResultOverflow(inputBlocks, parts)
			require.NoError(t, err, "prepare overflow")
			require.NotNil(t, overflow.content, "prepare overflow")
			wantType := test.contentType
			if wantType == "" {
				wantType = "application/json"
			}
			require.Equal(t, wantType, overflow.contentType, "content type")
			saved := overflow.content
			result, err := overflow.contentParts(artifactID)
			require.NoError(t, err)
			require.GreaterOrEqual(t, len(saved), ToolResultInlineBudgetBytes, "saved")
			require.LessOrEqual(t, len(result), ToolResultInlineBudgetBytes, "inline result")
			blocks, err := parseToolResultContentBlocks(result)
			require.NoError(t, err)
			if len(blocks) < 2 || blocks[1].ArtifactID != artifactID || !blocks[1].ExcludeFromModelContext {
				t.Fatal("missing downloadable attachment")
			}
			for _, block := range blocks[:2] {
				require.Equal(t, test.hidden, block.Metadata["omnara_hidden"] == "true", "generated %s", block.BlockKind)
			}
			if bytes.Contains(parts, []byte(imageID.String())) && !bytes.Contains(result, []byte(imageID.String())) {
				t.Fatal("lost existing media")
			}
			repeated, err := prepareToolResultOverflow(inputBlocks, parts)
			if err != nil || repeated.content == nil || !bytes.Equal(repeated.content, saved) {
				t.Fatalf("changed retained content: %v", err)
			}
			replay, err := repeated.contentParts(artifactID)
			require.NoError(t, err, "rewrite is not deterministic")
			require.True(t, bytes.Equal(result, replay), "rewrite is not deterministic")
			if test.name == "text with metadata" &&
				len(regexp.MustCompile(`(?m)^TARGET`).FindAll(saved, -1)) != 8000 {
				t.Fatal("artifact lost original text lines")
			}
			require.True(t, bytes.Contains(result, []byte("/artifacts/")), "missing retrieval path")
		})
	}
}

func TestToolResultOverflowPreservesMediaAboveInlineLimit(t *testing.T) {
	blocks := []CreateContentBlockInput{{
		BlockKind: ContentBlockKindText, TextContent: strings.Repeat("x", ToolResultInlineBudgetBytes+1),
	}}
	for range 1000 {
		blocks = append(blocks, CreateContentBlockInput{
			BlockKind: ContentBlockKindArtifact, ArtifactID: uuid.New(),
		})
	}
	parts, err := marshalToolResultContentBlocks(blocks)
	require.NoError(t, err)
	overflow, err := prepareToolResultOverflow(blocks, parts)
	if err != nil || overflow.content == nil || overflow.contentType != "application/json" {
		t.Fatalf("prepare mixed-media overflow: %v", err)
	}
	artifactID := uuid.New()
	result, err := overflow.contentParts(artifactID)
	require.NoError(t, err)
	require.Greater(t, len(result), ToolResultInlineBudgetBytes, "expected retained media to exceed inline limit")
	retained, err := parseToolResultContentBlocks(result)
	require.NoError(t, err)
	require.Equal(t, len(blocks)+1, len(retained), "got")
	for index, block := range blocks[1:] {
		require.Equal(t, block.ArtifactID, retained[index+2].ArtifactID, "media reference %d was changed or lost", index)
	}
}

func TestSmallAndMediaOnlyResultsStayUnchanged(t *testing.T) {
	mediaParts := make([]map[string]any, 0, 1000)
	for range 1000 {
		mediaParts = append(mediaParts, map[string]any{"type": "media_ref", "artifact_id": uuid.NewString()})
	}
	for _, test := range []struct {
		name  string
		parts json.RawMessage
	}{
		{name: "small text", parts: json.RawMessage(`[{"type":"text","text":"small"}]`)},
		{name: "media only", parts: mustTestRawJSON(t, mediaParts)},
	} {
		t.Run(test.name, func(t *testing.T) {
			blocks, err := parseToolResultContentBlocks(test.parts)
			require.NoError(t, err)
			overflow, err := prepareToolResultOverflow(blocks, test.parts)
			require.NoError(t, err, "unexpected overflow")
			require.Nil(t, overflow.content, "unexpected overflow")
		})
	}
}

func TestToolResultOverflowRejectsUnreadableSize(t *testing.T) {
	parts := mustTestRawJSON(t, []map[string]any{{
		"type": "text", "text": strings.Repeat("x", toolcatalog.MaxReadableArtifactBytes+1),
	}})
	blocks, err := parseToolResultContentBlocks(parts)
	require.NoError(t, err)
	_, err = prepareToolResultOverflow(blocks, parts)
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "size error must be non-retryable: %v", err)
}
