package executionstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/blobstore"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/textutil"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

const (
	ToolResultInlineBudgetBytes = 50 * 1024
	toolResultPreviewBytes      = 8 * 1024
)

func overflowArtifactKey(callID uuid.UUID, canonical json.RawMessage) string {
	return "tool-overflow:" + callID.String() + ":" + blobstore.ContentDigest(canonical)
}

type toolResultOverflow struct {
	content        []byte
	contentType    string
	hidden         bool
	retainedBlocks []CreateContentBlockInput
	previewStart   int
}

func prepareToolResultOverflow(
	blocks []CreateContentBlockInput,
	canonical json.RawMessage,
) (toolResultOverflow, error) {
	if len(canonical) <= ToolResultInlineBudgetBytes {
		return toolResultOverflow{}, nil
	}
	hasText := false
	for _, block := range blocks {
		if block.BlockKind == ContentBlockKindText || block.BlockKind == ContentBlockKindStructuredData {
			hasText = true
		}
	}
	if !hasText {
		return toolResultOverflow{}, nil
	}
	remaining, err := marshalToolResultContentBlocks(blocks[1:])
	if err != nil {
		return toolResultOverflow{}, err
	}
	overflow := toolResultOverflow{}
	if blocks[0].BlockKind == ContentBlockKindText && len(blocks[0].Metadata) == 0 &&
		len(remaining)+toolResultPreviewBytes+1024 <= ToolResultInlineBudgetBytes {
		overflow.content = []byte(blocks[0].TextContent)
		overflow.contentType = "text/plain"
		overflow.retainedBlocks = blocks[1:]
	} else {
		var formatted bytes.Buffer
		if err := json.Indent(&formatted, canonical, "", "  "); err != nil {
			return toolResultOverflow{}, err
		}
		overflow.content = formatted.Bytes()
		overflow.contentType = "application/json"
		for _, block := range blocks {
			if block.Metadata["omnara_hidden"] == "true" {
				overflow.hidden = true
			}
			if block.BlockKind == ContentBlockKindArtifact {
				overflow.retainedBlocks = append(overflow.retainedBlocks, block)
			}
		}
	}
	if len(overflow.content) > toolcatalog.MaxReadableArtifactBytes {
		return toolResultOverflow{}, storeerr.InvalidRequest(
			errors.New("tool output exceeds the readable artifact size limit"),
		)
	}
	return overflow, nil
}

func (overflow *toolResultOverflow) contentParts(id uuid.UUID) (json.RawMessage, error) {
	publicID, err := publicid.Encode(publicid.KindArtifact, id)
	if err != nil {
		return nil, err
	}
	chunk := overflow.content[overflow.previewStart:]
	chunk = chunk[:min(len(chunk), toolResultPreviewBytes+utf8.UTFMax)]
	preview, err := InlineToolResultPreview(string(chunk))
	if err != nil {
		return nil, err
	}
	value, err := json.Marshal(map[string]any{
		"path":         toolcatalog.ArtifactVFSRoot + "/" + publicID,
		"preview":      preview,
		"size_bytes":   len(overflow.content),
		"content_type": overflow.contentType,
		"truncated":    true,
	})
	if err != nil {
		return nil, err
	}
	result := []CreateContentBlockInput{
		{BlockKind: ContentBlockKindStructuredData, StructuredData: value},
		{BlockKind: ContentBlockKindArtifact, ArtifactID: id, ExcludeFromModelContext: true},
	}
	if overflow.hidden {
		for index := range result {
			result[index].Metadata = map[string]string{"omnara_hidden": "true"}
		}
	}
	result = append(result, overflow.retainedBlocks...)
	return marshalToolResultContentBlocks(result)
}

func InlineToolResultPreview(value string) (string, error) {
	preview := textutil.TruncateBytes(value, toolResultPreviewBytes)
	for {
		encoded, err := json.Marshal(preview)
		if err != nil {
			return "", err
		}
		if len(encoded) <= toolResultPreviewBytes {
			return preview, nil
		}
		preview = textutil.TruncateBytes(preview, len(preview)*3/4)
	}
}

func shouldOffloadToolResult(toolType, name string) bool {
	switch toolType {
	case toolcatalog.ToolTypeMCP, toolcatalog.ToolTypeCustom:
		return true
	case toolcatalog.ToolTypeBuiltIn:
		if toolcatalog.UsesIntegrationToolNamespace(name) {
			return true
		}
		switch name {
		case toolcatalog.ToolNameWebFetch, toolcatalog.ToolNameWebSearch, toolcatalog.ToolNameSkill:
			return true
		}
	}
	return false
}

func (s *Store) prepareToolResult(
	ctx context.Context,
	projectID, agentID, callID uuid.UUID,
	parts json.RawMessage,
	previewStart int,
) (json.RawMessage, error) {
	blocks, err := parseToolResultContentBlocks(parts)
	if err != nil {
		return nil, err
	}
	canonical, err := marshalToolResultContentBlocks(blocks)
	if err != nil {
		return nil, err
	}
	if len(canonical) <= ToolResultInlineBudgetBytes {
		return canonical, nil
	}
	call, err := s.GetToolCall(ctx, projectID, agentID, callID)
	if err != nil {
		return nil, err
	}
	if call.State == ToolCallStateCompleted ||
		(call.Caller != "program" && !shouldOffloadToolResult(call.Type, call.Name)) {
		return canonical, nil
	}
	overflow, err := prepareToolResultOverflow(blocks, canonical)
	if err != nil {
		return nil, err
	}
	if overflow.content == nil {
		return canonical, nil
	}
	if overflow.contentType == "text/plain" && previewStart > 0 && previewStart < len(overflow.content) &&
		utf8.RuneStart(overflow.content[previewStart]) {
		overflow.previewStart = previewStart
	}
	key := overflowArtifactKey(callID, canonical)
	artifact, err := s.q.GetArtifactByIdempotencyKey(ctx, dbsqlc.GetArtifactByIdempotencyKeyParams{
		ProjectID:      projectID,
		AgentID:        agentID,
		IdempotencyKey: key,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		if s.artifacts == nil {
			return nil, errors.New("artifact storage is required for oversized tool results")
		}
		created, err := s.artifacts.CreateArtifact(ctx, artifactstore.CreateArtifactInput{
			ProjectID: projectID, AgentID: agentID, ContentType: overflow.contentType,
			Filename: "tool-result", Content: overflow.content, MaxBytes: toolcatalog.MaxReadableArtifactBytes,
			IdempotencyKey: key,
		})
		if err != nil {
			return nil, fmt.Errorf("persist tool overflow: %w", err)
		}
		return overflow.contentParts(created.ID)
	}
	if err != nil {
		return nil, err
	}
	if artifact.Digest != blobstore.ContentDigest(overflow.content) || artifact.ContentType != overflow.contentType ||
		artifact.Filename != "tool-result" || artifact.SizeBytes == nil ||
		*artifact.SizeBytes != int64(len(overflow.content)) {
		return nil, storeerr.ErrIdempotencyConflict
	}
	return overflow.contentParts(artifact.ID)
}
