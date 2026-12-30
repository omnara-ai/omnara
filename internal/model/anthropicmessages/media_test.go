package anthropicmessages

import (
	"bytes"
	"context"
	"encoding/base64"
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
	minimumEstimate := model.AnthropicImageTokenEstimate("claude-test", mediaTestResolved()[mediaTestImageID]) + 2048/4
	require.GreaterOrEqual(t, prepared.InputTokenEstimate, minimumEstimate, "binary media estimate")
}

func TestPrepareDropsOldestMediaToFitProviderBodyLimit(t *testing.T) {
	const (
		oldID = "019b18be-0000-7000-8000-00000000a011"
		newID = "019b18be-0000-7000-8000-00000000a012"
	)
	oldData := modeltest.PNG(0)
	newData := modeltest.PNG(255)
	bundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{
			{
				Role:     "user",
				Sequence: 1,
				Content:  json.RawMessage(`[{"type":"media_ref","artifact_id":"` + oldID + `"}]`),
			},
			{
				Role:     "user",
				Sequence: 2,
				Content:  json.RawMessage(`[{"type":"media_ref","artifact_id":"` + newID + `"}]`),
			},
		},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{
			oldID: {
				ArtifactID: oldID,
				Kind:       modelcontext.AttachmentKindImage,
				MediaType:  "image/png",
				Data:       oldData,
			},
			newID: {
				ArtifactID: newID,
				Kind:       modelcontext.AttachmentKindImage,
				MediaType:  "image/png",
				Data:       newData,
			},
		},
	}
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "claude-test"}
	policy := model.RequestPolicy{MaxOutputTokens: 64}

	oneMedia := bundle
	oneMedia.ResolvedMedia = map[string]modelcontext.ResolvedMedia{newID: bundle.ResolvedMedia[newID]}
	oneMediaPrepared, err := client.prepareWithinRequestBodyLimit(context.Background(),
		model.PrepareInput{Context: oneMedia, Policy: policy}, 1_000_000)
	require.NoError(t, err, "prepare one-media boundary")
	prepared, err := client.prepareWithinRequestBodyLimit(context.Background(),
		model.PrepareInput{Context: bundle, Policy: policy}, len(oneMediaPrepared.Body))
	require.NoError(t, err, "prepare bounded media")
	require.True(t, prepared.MediaPrunedForBodyLimit)
	body := string(prepared.Body)
	require.NotContains(t, body, base64.StdEncoding.EncodeToString(oldData),
		"oldest media should be removed from bounded request: %s", body)
	require.Contains(t, body, base64.StdEncoding.EncodeToString(newData),
		"newest media should remain in bounded request: %s", body)
	require.Contains(t, body, mediaTestPublicID(oldID),
		"removed media must remain as a textual reference: %s", body)
	require.LessOrEqual(t, len(prepared.Body), len(oneMediaPrepared.Body), "bounded body bytes")
	projected, err := client.buildWithinRequestBodyLimit(
		context.Background(),
		model.PrepareInput{Context: bundle, Policy: policy},
		len(oneMediaPrepared.Body),
		client.routeClient().Project,
	)
	require.NoError(t, err)
	require.Equal(t, prepared, projected, "projection must preserve the prepared request after media pruning")
}

func TestPrepareDropsOneHistoricalOccurrenceWhenOpeningReusesArtifact(t *testing.T) {
	const artifactID = "019b18be-0000-7000-8000-00000000a013"
	openingInputID, err := uuid.Parse("019b18be-0000-7000-8000-00000000b013")
	require.NoError(t, err, "parse opening input id")
	data := modeltest.PNG(0)
	bundle := modelcontext.Bundle{
		OpeningInputIDs: []uuid.UUID{openingInputID},
		Messages: []modelcontext.Message{
			{Role: modelprotocol.RoleUser, Sequence: 1, Content: json.RawMessage(`[{"type":"media_ref","artifact_id":"` + artifactID + `"}]`)},
			{Role: modelprotocol.RoleUser, Sequence: 2, Content: json.RawMessage(`[{"type":"media_ref","artifact_id":"` + artifactID + `"}]`)},
			{Role: modelprotocol.RoleUser, Sequence: 3, Content: json.RawMessage(`[{"type":"media_ref","artifact_id":"` + artifactID + `"}]`)},
			{
				AgentInputID: openingInputID.String(),
				Role:         modelprotocol.RoleUser,
				Sequence:     4,
				Content:      json.RawMessage(`[{"type":"media_ref","artifact_id":"` + artifactID + `"}]`),
			},
		},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{
			artifactID: {
				ArtifactID: artifactID,
				Kind:       modelcontext.AttachmentKindImage,
				MediaType:  "image/png",
				Data:       data,
			},
		},
	}
	policy := model.RequestPolicy{MaxOutputTokens: 64}
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "claude-test"}
	target := bundle
	target.Messages = append([]modelcontext.Message(nil), bundle.Messages...)
	occurrences := modelcontext.ResolvedMediaOccurrences(target)
	require.Len(t, occurrences, 4, "resolved occurrences")
	require.NoError(t, modelcontext.ReplaceMediaOccurrenceWithText(&target, occurrences[0].Ref),
		"prepare target projection")
	targetPrepared, err := client.prepareWithinRequestBodyLimit(context.Background(),
		model.PrepareInput{Context: target, Policy: policy}, 1_000_000)
	require.NoError(t, err, "prepare target body")

	prepared, err := client.prepareWithinRequestBodyLimit(context.Background(),
		model.PrepareInput{Context: bundle, Policy: policy}, len(targetPrepared.Body))
	require.NoError(t, err, "prepare repeated artifact body")
	encoded := base64.StdEncoding.EncodeToString(data)
	require.Equal(t, 3, strings.Count(string(prepared.Body), encoded), "rendered repeated-artifact occurrences %s",
		prepared.Body)
	require.Contains(t, string(prepared.Body), mediaTestPublicID(artifactID),
		"dropped historical occurrence must remain textual: %s", prepared.Body)
	require.LessOrEqual(t, len(prepared.Body), len(targetPrepared.Body), "bounded body bytes")
}

func TestPrepareNeverDropsOpeningMediaToFitProviderBodyLimit(t *testing.T) {
	const (
		currentID    = "019b18be-0000-7000-8000-00000000a021"
		historicalID = "019b18be-0000-7000-8000-00000000a022"
	)
	openingInputID, err := uuid.Parse("019b18be-0000-7000-8000-00000000b021")
	require.NoError(t, err, "parse opening input id")
	currentData := modeltest.PNG(255)
	historicalData := modeltest.PNG(0)
	bundle := modelcontext.Bundle{
		OpeningInputIDs: []uuid.UUID{openingInputID},
		Messages: []modelcontext.Message{
			{
				Role:         "user",
				Sequence:     1,
				AgentInputID: openingInputID.String(),
				Content:      json.RawMessage(`[{"type":"media_ref","artifact_id":"` + currentID + `"}]`),
			},
			{
				Role:     "user",
				Sequence: 2,
				Content:  json.RawMessage(`[{"type":"media_ref","artifact_id":"` + historicalID + `"}]`),
			},
		},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{
			currentID: {
				ArtifactID: currentID,
				Kind:       modelcontext.AttachmentKindImage,
				MediaType:  "image/png",
				Data:       currentData,
			},
			historicalID: {
				ArtifactID: historicalID,
				Kind:       modelcontext.AttachmentKindImage,
				MediaType:  "image/png",
				Data:       historicalData,
			},
		},
	}
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "claude-test"}
	policy := model.RequestPolicy{MaxOutputTokens: 64}
	currentOnly := bundle
	currentOnly.ResolvedMedia = map[string]modelcontext.ResolvedMedia{currentID: bundle.ResolvedMedia[currentID]}
	currentPrepared, err := client.prepareWithinRequestBodyLimit(context.Background(),
		model.PrepareInput{Context: currentOnly, Policy: policy}, 1_000_000)
	require.NoError(t, err, "prepare opening media boundary")

	prepared, err := client.prepareWithinRequestBodyLimit(context.Background(),
		model.PrepareInput{Context: bundle, Policy: policy}, len(currentPrepared.Body))
	require.NoError(t, err, "prepare protected opening media")
	body := string(prepared.Body)
	require.Contains(t, body, base64.StdEncoding.EncodeToString(currentData),
		"opening media was removed from bounded request: %s", body)
	require.NotContains(t, body, base64.StdEncoding.EncodeToString(historicalData),
		"historical media should be removed before opening media: %s", body)
}

func TestPrepareRejectsOpeningImageAboveAnthropicPerImageLimit(t *testing.T) {
	const currentID = "019b18be-0000-7000-8000-00000000a023"
	openingInputID, err := uuid.Parse("019b18be-0000-7000-8000-00000000b023")
	require.NoError(t, err, "parse opening input id")
	data := bytes.Repeat([]byte("x"), anthropicMessagesImageBase64Limit*3/4+1)
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "claude-test"}
	_, err = client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			OpeningInputIDs: []uuid.UUID{openingInputID},
			Messages: []modelcontext.Message{{Sequence: 1, Role: "user",
				AgentInputID: openingInputID.String(),
				Content:      json.RawMessage(`[{"type":"media_ref","artifact_id":"` + currentID + `"}]`),
			}},
			ResolvedMedia: map[string]modelcontext.ResolvedMedia{
				currentID: {
					ArtifactID: currentID,
					Kind:       modelcontext.AttachmentKindImage,
					MediaType:  "image/png",
					Data:       data,
				},
			},
		},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindInvalidRequest ||
		!strings.Contains(providerErr.Message, "base64 image limit") {
		t.Fatalf("oversized opening image = %+v ok=%v err=%v", providerErr, ok, err)
	}
}

func TestPrepareOmitsHistoricalImageAboveBedrockPerImageLimit(t *testing.T) {
	const historicalID = "019b18be-0000-7000-8000-00000000a024"
	data := make([]byte, anthropicBedrockImageBase64Limit*3/4+1)
	copy(data, modeltest.PNG(0))
	bundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{{Sequence: 1, Role: "user", Content: json.RawMessage(
			`[{"type":"media_ref","artifact_id":"` + historicalID + `"}]`,
		)}},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{
			historicalID: {
				ArtifactID: historicalID,
				Kind:       modelcontext.AttachmentKindImage,
				MediaType:  "image/png",
				Data:       data,
			},
		},
	}
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "claude-test"}
	input := model.PrepareInput{Context: bundle, Policy: model.RequestPolicy{MaxOutputTokens: 64}}
	direct, err := client.Prepare(t.Context(), input)
	require.NoError(t, err)
	require.Contains(t, string(direct.Body), `"type":"image"`)

	client.BaseURL = "https://bedrock-runtime.us-west-2.amazonaws.com/gateway/test/anthropic/v1"
	prepared, err := client.Prepare(t.Context(), input)
	require.NoError(t, err)
	require.NotContains(t, string(prepared.Body), `"type":"image"`)
	require.Contains(t, string(prepared.Body), modelcontext.ArtifactPublicID(historicalID))
	require.False(t, prepared.MediaPrunedForBodyLimit, "a fixed image limit leaves the historical prefix stable")

	client.BaseURL = "https://bedrock-mantle.us-west-2.api.aws/anthropic/v1"
	metadata := bundle.ResolvedMedia[historicalID]
	metadata.SizeBytes, metadata.Data = int64(len(data)), nil
	bundle.ResolvedMedia[historicalID] = metadata
	require.Empty(t, client.ProjectRenderedMedia(bundle), "skip the download using size alone")
	client.BaseURL = "https://proxy.example"
	client.APIVariant = modelprotocol.APIVariantBedrock
	require.Empty(t, client.ProjectRenderedMedia(bundle))
	metadata.SizeBytes--
	bundle.ResolvedMedia[historicalID] = metadata
	require.Len(t, client.ProjectRenderedMedia(bundle), 1, "the exact limit is allowed")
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
