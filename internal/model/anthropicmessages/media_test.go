package anthropicmessages

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/stretchr/testify/require"
)

const (
	mediaTestImageID      = "019b18be-0000-7000-8000-00000000a001"
	mediaTestDocumentID   = "019b18be-0000-7000-8000-00000000a002"
	mediaTestDocumentData = "cGRmIGJ5dGVz"
)

func mediaTestResolved() map[string]modelcontext.ResolvedMedia {
	return modeltest.ResolvedMedia(mediaTestImageID, mediaTestDocumentID)
}

func mediaTestPublicID(id string) string {
	return modelcontext.ArtifactPublicID(id)
}

func TestPrepareBuildsImageAndDocumentBlocks(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "claude-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt: "sys",
			Messages: []modelcontext.Message{{Sequence: 1, Role: "user", Content: json.RawMessage(`[
				{"type":"text","text":"what is in this file?"},
				{"type":"media_ref","artifact_id":"` + mediaTestImageID + `"},
				{"type":"media_ref","artifact_id":"` + mediaTestDocumentID + `"}
			]`)}},
			ResolvedMedia: mediaTestResolved(),
		},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type   string `json:"type"`
				Text   string `json:"text"`
				Source struct {
					Type      string `json:"type"`
					MediaType string `json:"media_type"`
					Data      string `json:"data"`
				} `json:"source"`
			} `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	require.Len(t, payload.Messages, 1, "expected one message")
	content := payload.Messages[0].Content
	if len(content) != 5 || content[0].Type != "text" || content[1].Type != "text" ||
		content[1].Text != "artifact_id: "+mediaTestPublicID(mediaTestImageID) ||
		content[2].Type != "image" || content[3].Type != "text" ||
		content[3].Text != "artifact_id: "+mediaTestPublicID(mediaTestDocumentID) || content[4].Type != "document" {
		t.Fatalf("unexpected block layout: %s", prepared.Body)
	}
	if content[2].Source.Type != "base64" ||
		content[2].Source.MediaType != "image/png" ||
		content[2].Source.Data != modeltest.ImageBase64 {
		t.Fatalf("unexpected image source: %+v", content[2].Source)
	}
	if content[4].Source.MediaType != "application/pdf" || content[4].Source.Data != mediaTestDocumentData {
		t.Fatalf("unexpected document source: %+v", content[4].Source)
	}
	minimumEstimate := 1 + 2048/4
	require.GreaterOrEqual(t, prepared.InputTokenEstimate, minimumEstimate, "binary media estimate")
}

func TestPreparePrunesMediaToFitProviderBodyLimit(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "claude-sonnet-5"}
	first, second := uuid.New(), uuid.New()
	for _, tc := range []struct {
		name          string
		opening       []uuid.UUID
		reuse, expand bool
		keep          int
	}{
		{name: "drop oldest history", keep: 1},
		{name: "keep current before newer history", opening: []uuid.UUID{first}, keep: 0},
		{name: "keep current occurrence of repeated artifact", opening: []uuid.UUID{second}, reuse: true, keep: 1},
		{name: "drop only the expanded preview", opening: []uuid.UUID{first, second}, expand: true, keep: 0},
		{name: "never drop unchanged current files", opening: []uuid.UUID{first, second}, keep: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundle := modelcontext.Bundle{
				OpeningInputIDs: tc.opening, ResolvedMedia: make(map[string]modelcontext.ResolvedMedia),
			}
			ids := []string{uuid.NewString(), uuid.NewString()}
			if tc.reuse {
				ids[1] = ids[0]
			}
			for i, inputID := range []uuid.UUID{first, second} {
				data := modeltest.PNG(byte(i * 255))
				bundle.ResolvedMedia[ids[i]] = modelcontext.ResolvedMedia{
					ArtifactID: ids[i], Kind: modelcontext.AttachmentKindImage, MediaType: "image/png", Data: data,
					ExpandedPreview: tc.expand && i == 1,
				}
				bundle.Messages = append(bundle.Messages, modelcontext.Message{
					Role: modelprotocol.RoleUser, Sequence: int64(i + 1), AgentInputID: inputID.String(),
					Content: json.RawMessage(`[{"type":"media_ref","artifact_id":"` + ids[i] + `"}]`),
				})
			}
			input := model.PrepareInput{Context: bundle, Policy: model.RequestPolicy{MaxOutputTokens: 64}}
			full, err := client.Prepare(t.Context(), input)
			require.NoError(t, err)
			require.Len(t, full.RenderedMedia, 2)
			limit := len(full.Body) - 1
			prepared, err := buildWithinRequestBodyLimit(t.Context(), input, limit, client.routeClient().Prepare)
			if tc.keep < 0 {
				require.ErrorContains(t, err, "request body exceeds")
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, prepared.MediaOmissions.BodyLimitArtifacts)
			require.LessOrEqual(t, len(prepared.Body), limit)
			require.Equal(t, []modelcontext.RenderedMedia{full.RenderedMedia[tc.keep]}, prepared.RenderedMedia)
			require.Equal(t, 1, strings.Count(string(prepared.Body), `"type":"image"`))
			require.Contains(t, string(prepared.Body), mediaTestPublicID(ids[1-tc.keep]))
			require.Contains(t, string(prepared.Body), "provider request size limit")
			projected, err := buildWithinRequestBodyLimit(t.Context(), input, limit, client.routeClient().Project)
			require.NoError(t, err)
			require.Equal(t, prepared, projected)
		})
	}
}

func TestPrepareRendersNonResolvedMediaPartsAsText(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "claude-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt: "sys",
			Messages: []modelcontext.Message{{Sequence: 1, Role: "user", Content: json.RawMessage(`[
				{"type":"text","text":"hello"},
				{"type":"media_ref","artifact_id":"` + mediaTestImageID + `"}
			]`)}},
		},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	})
	require.NoError(t, err, "prepare")
	require.NotContains(t, string(prepared.Body), `"type":"image"`,
		"non-resolved media must not produce image blocks: %s", prepared.Body)
	require.Contains(t, string(prepared.Body), "hello", "text content lost: %s", prepared.Body)
	require.Contains(t, string(prepared.Body), mediaTestPublicID(mediaTestImageID),
		"non-resolved media_ref must keep its textual form: %s", prepared.Body)
}

func TestPrepareToolResultWithImageUsesContentBlocks(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "claude-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt: "sys",
			Messages: []modelcontext.Message{
				{Sequence: 1, Role: "user", Content: json.RawMessage(`[{"type":"text","text":"take a screenshot"}]`)},
				messageAtSequence(modeltest.AssistantToolCallMessage("mcc_1", "tcl_1"), 2),
			},
			ToolResults: []modelcontext.ToolResultRef{{SourceEventSequence: 2, ToolCallID: "tcl_1",
				ModelCallContextID: "mcc_1",
				ProviderCallID:     "call_1",
				Name:               "screenshot",
				Input:              json.RawMessage(`{}`),
				ContentParts: json.RawMessage(`[
					{"type":"text","text":"captured"},
					{"type":"media_ref","artifact_id":"` + mediaTestImageID + `"},
					{"type":"media_ref","artifact_id":"` + mediaTestDocumentID + `"}
				]`),
			}},
			ResolvedMedia: mediaTestResolved(),
		},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Messages []struct {
			Role    string            `json:"role"`
			Content []json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	require.Len(t, payload.Messages, 3, "expected 3 messages %s", prepared.Body)
	toolResult := string(payload.Messages[2].Content[0])
	require.Contains(t, toolResult, `"type":"image"`, "tool result missing image block")
	require.Contains(t, toolResult, modeltest.ImageBase64, "tool result missing image block")
	require.Contains(t, toolResult, `"type":"document"`, "tool result missing document block")
	require.Contains(t, toolResult, mediaTestDocumentData, "tool result missing document block")
	require.Len(t, payload.Messages[2].Content, 1, "tool result media should stay inside the tool_result block: %s",
		prepared.Body)
}

func TestPrepareAssistantMediaStaysTextual(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "claude-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt: "sys",
			Messages: []modelcontext.Message{
				{Sequence: 1, Role: "user", Content: json.RawMessage(`[{"type":"text","text":"draw a cat"}]`)},
				{Sequence: 2, Role: "assistant", Content: json.RawMessage(`[
					{"type":"text","text":"here is your cat"},
					{"type":"media_ref","artifact_id":"` + mediaTestImageID + `"}
				]`)},
			},
			ResolvedMedia: mediaTestResolved(),
		},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Messages []struct {
			Role    string            `json:"role"`
			Content []json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	require.Len(t, payload.Messages, 2, "unexpected messages: %s", prepared.Body)
	require.Equal(t, "assistant", payload.Messages[1].Role, "unexpected messages: %s", prepared.Body)
	assistant := ""
	for _, block := range payload.Messages[1].Content {
		assistant += string(block)
	}
	require.NotContains(t, assistant, `"type":"image"`, "assistant turns must not carry image blocks: %s",
		assistant)
	require.Contains(t, assistant, mediaTestPublicID(mediaTestImageID),
		"assistant media_ref must keep its textual form: %s", assistant)
}

func TestPrepareRendersTextDocumentsAsPlainTextSource(t *testing.T) {
	const markdownID = "019b18be-0000-7000-8000-00000000a003"
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "claude-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt: "sys",
			Messages: []modelcontext.Message{{Sequence: 1, Role: "user", Content: json.RawMessage(`[
				{"type":"text","text":"summarize"},
				{"type":"media_ref","artifact_id":"` + markdownID + `"}
				]`)}},
			ResolvedMedia: map[string]modelcontext.ResolvedMedia{
				markdownID: {
					ArtifactID: markdownID,
					Kind:       modelcontext.AttachmentKindDocument,
					MediaType:  "text/markdown",
					Filename:   "notes.md",
					SizeBytes:  4 * 1024 * 1024,
					Data:       []byte("# notes"),
				},
			},
		},
		Policy: model.RequestPolicy{MaxOutputTokens: 64, CacheRetention: model.CacheRetentionNone},
	})
	require.NoError(t, err, "prepare")
	body := string(prepared.Body)
	require.Contains(t, body, `"type":"text","media_type":"text/plain","data":"# notes"`,
		"text document must render as a plain-text source: %s", body)
	require.NotContains(t, body, `"type":"base64","media_type":"text/markdown"`,
		"text documents must not render as base64 sources: %s", body)
	require.Less(t, prepared.InputTokenEstimate, 10_000, "text document was charged again outside serialized text")
}

func TestPrepareDegradesUnsupportedDocumentTypesToText(t *testing.T) {
	const docxID = "019b18be-0000-7000-8000-00000000a004"
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "claude-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt: "sys",
			Messages: []modelcontext.Message{{Sequence: 1, Role: "user", Content: json.RawMessage(`[
				{"type":"text","text":"review the doc"},
				{"type":"media_ref","artifact_id":"` + docxID + `"}
				]`)}},
			ResolvedMedia: map[string]modelcontext.ResolvedMedia{
				docxID: {
					ArtifactID: docxID,
					Kind:       modelcontext.AttachmentKindDocument,
					MediaType:  "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
					Filename:   "spec.docx",
					SizeBytes:  4 * 1024 * 1024,
					Data:       []byte("docx"),
				},
			},
		},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	})
	require.NoError(t, err, "prepare")
	body := string(prepared.Body)
	require.NotContains(t, body, `"type":"document"`,
		"unsupported document types must not render as document blocks: %s", body)
	require.Contains(t, body, mediaTestPublicID(docxID),
		"unsupported document types must keep the textual ref: %s", body)
	require.Less(t, prepared.InputTokenEstimate, 10_000, "unsupported document fallback was charged as binary media")
}

func TestPrepareInterleavesTextAndMediaInOriginalOrder(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "claude-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt: "sys",
			Messages: []modelcontext.Message{{Sequence: 1, Role: "user", Content: json.RawMessage(`[
				{"type":"text","text":"before"},
				{"type":"media_ref","artifact_id":"` + mediaTestImageID + `"},
				{"type":"text","text":"middle"},
				{"type":"media_ref","artifact_id":"` + mediaTestDocumentID + `"},
				{"type":"text","text":"after"}
			]`)}},
			ResolvedMedia: mediaTestResolved(),
		},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	require.Len(t, payload.Messages, 1, "expected one message %s", prepared.Body)
	content := payload.Messages[0].Content
	wantTypes := []string{"text", "text", "image", "text", "text", "document", "text"}
	require.Len(t, content, len(wantTypes), "want %s", prepared.Body)
	for i, want := range wantTypes {
		require.Equal(t, want, content[i].Type, "block[%d] %s", i, prepared.Body)
	}
	if content[0].Text != "before" || content[3].Text != "middle" || content[6].Text != "after" {
		t.Fatalf("text blocks lost identity in interleaved order: %s", prepared.Body)
	}
}

func TestBedrockPrunesHistoryInBatches(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "claude-sonnet-5",
		BaseURL: "https://bedrock-mantle.us-west-2.api.aws/anthropic/v1"}
	require.Equal(t, 20_000_000-1024, client.requestBodyLimit())
	current := uuid.New()
	bundle := modelcontext.Bundle{
		OpeningInputIDs: []uuid.UUID{current}, ResolvedMedia: map[string]modelcontext.ResolvedMedia{},
	}
	for i := range 4 {
		id := uuid.NewString()
		bundle.ResolvedMedia[id] = modelcontext.ResolvedMedia{
			ArtifactID: id, Kind: modelcontext.AttachmentKindImage, MediaType: "image/png",
			Data: append(modeltest.PNG(byte(i)), make([]byte, 5000)...),
		}
		msg := modelcontext.Message{Role: modelprotocol.RoleUser, Sequence: int64(i + 1),
			Content: json.RawMessage(`[{"type":"media_ref","artifact_id":"` + id + `"}]`)}
		if i == 0 {
			msg.AgentInputID = current.String()
		}
		bundle.Messages = append(bundle.Messages, msg)
	}
	input := model.PrepareInput{Context: bundle, Policy: model.RequestPolicy{MaxOutputTokens: 64}}
	build := client.routeClient().Project
	full, err := build(t.Context(), input)
	require.NoError(t, err)
	builds := 0
	pruned, err := buildWithinRequestBodyLimit(t.Context(), input, len(full.Body)-10_000,
		func(ctx context.Context, in model.PrepareInput) (model.PreparedRequest, error) {
			builds++
			return build(ctx, in)
		})
	require.NoError(t, err)
	require.Equal(t, 2, builds)
	require.Equal(t, []modelcontext.RenderedMedia{full.RenderedMedia[0], full.RenderedMedia[3]}, pruned.RenderedMedia)
}
