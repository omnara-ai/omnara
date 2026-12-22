package openaichatcompletions

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/stretchr/testify/require"
)

func mediaTestPublicID(id string) string {
	return modelcontext.ArtifactPublicID(id)
}

func TestPrepareBuildsImageAndFileParts(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[
				{"type":"text","text":"what is in this file?"},
				{"type":"media_ref","artifact_id":"` + mediaTestImageID + `"},
				{"type":"media_ref","artifact_id":"` + mediaTestDocumentID + `"}
			]`)}},
			ResolvedMedia: mediaTestResolved(),
		},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				ImageURL struct {
					URL string `json:"url"`
				} `json:"image_url"`
				File struct {
					Filename string `json:"filename"`
					FileData string `json:"file_data"`
				} `json:"file"`
			} `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	require.Len(t, payload.Messages, 1, "unexpected messages: %s", prepared.Body)
	require.Equal(t, string(chatRoleUser), payload.Messages[0].Role, "unexpected messages: %s", prepared.Body)
	content := payload.Messages[0].Content
	if len(content) != 5 || content[0].Type != "text" ||
		content[1].Type != "text" ||
		content[1].Text != "artifact_id: "+mediaTestPublicID(mediaTestImageID) ||
		content[2].Type != "image_url" ||
		content[3].Type != "text" ||
		content[3].Text != "artifact_id: "+mediaTestPublicID(mediaTestDocumentID) ||
		content[4].Type != "file" {
		t.Fatalf("unexpected content layout: %s", prepared.Body)
	}
	if content[2].ImageURL.URL != "data:image/png;base64,"+mediaTestImageData {
		t.Fatalf("unexpected image URL: %+v", content[2].ImageURL)
	}
	if content[4].File.Filename != "report.pdf" ||
		content[4].File.FileData != "data:application/pdf;base64,cGRmIGJ5dGVz" {
		t.Fatalf("unexpected file part: %+v", content[4].File)
	}
	require.NotContains(t, string(prepared.Body), `"media_ref"`,
		"resolved media must not keep the textual fallback: %s", prepared.Body)
}

func TestPrepareRendersUTF8DocumentsAsText(t *testing.T) {
	const textID = "019b18be-0000-7000-8000-00000000c003"
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[
			{"type":"media_ref","artifact_id":"` + textID + `"}
		]`)}},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{textID: {
			ArtifactID: textID,
			Kind:       modelcontext.AttachmentKindDocument,
			MediaType:  "text/markdown",
			Filename:   "notes.md",
			Data:       []byte("hello"),
		}},
	}})
	require.NoError(t, err, "prepare")
	if !strings.Contains(string(prepared.Body), `File: \"notes.md\"\n\nhello`) ||
		strings.Contains(string(prepared.Body), `"type":"file"`) {
		t.Fatalf("UTF-8 document was not rendered as text: %s", prepared.Body)
	}
}

func TestChatMediaPartRendersUTF8SpreadsheetsAsText(t *testing.T) {
	for _, test := range []struct {
		mediaType string
		filename  string
		data      string
	}{
		{mediaType: "text/csv", filename: "data.csv", data: "a,b"},
		{mediaType: "text/tab-separated-values", filename: "data.tsv", data: "a\tb"},
		{mediaType: "text/x-iif", filename: "data.iif", data: "!TRNS\tTRNSID"},
	} {
		part, ok := chatMediaPart(modelcontext.RenderedMedia{Media: modelcontext.ResolvedMedia{
			Kind:      modelcontext.AttachmentKindDocument,
			MediaType: test.mediaType,
			Filename:  test.filename,
			Data:      []byte(test.data),
		}})
		text, textOK := part["text"].(string)
		if !ok || part["type"] != "text" || !textOK || !strings.Contains(text, test.data) {
			t.Fatalf("spreadsheet part = %+v, ok = %t", part, ok)
		}
	}
}

func TestPrepareKeepsInvalidUTF8TextDocumentAsReference(t *testing.T) {
	const artifactID = "019b18be-0000-7000-8000-00000000c004"
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[
			{"type":"media_ref","artifact_id":"` + artifactID + `"}
		]`)}},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{artifactID: {
			ArtifactID: artifactID,
			Kind:       modelcontext.AttachmentKindDocument,
			MediaType:  "text/tab-separated-values",
			Filename:   "data.tsv",
			Data:       []byte{0xff},
		}},
	}})
	require.NoError(t, err, "prepare")
	body := string(prepared.Body)
	if strings.Contains(body, `"type":"file"`) || !strings.Contains(body, mediaTestPublicID(artifactID)) {
		t.Fatalf("invalid UTF-8 document was not preserved as a reference: %s", prepared.Body)
	}
}

func TestPrepareKeepsUnresolvedMediaAsText(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[
			{"type":"text","text":"look"},
			{"type":"media_ref","artifact_id":"` + mediaTestImageID + `"}
		]`)}},
	}})
	require.NoError(t, err, "prepare")
	body := string(prepared.Body)
	require.NotContains(t, body, "image_url", "unresolved media must not render as image_url: %s",
		prepared.Body)
	require.Contains(t, body, mediaTestPublicID(mediaTestImageID),
		"unresolved media ref missing textual fallback: %s", prepared.Body)
}

func TestPrepareKeepsAssistantMediaReferenceWhenSwitchingFormats(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleAssistant, Content: json.RawMessage(`[
			{"type":"media_ref","artifact_id":"` + mediaTestImageID + `"}
		]`)}},
		ResolvedMedia: mediaTestResolved(),
	}})
	require.NoError(t, err, "prepare")
	body := string(prepared.Body)
	require.Contains(t, body, mediaTestPublicID(mediaTestImageID),
		"assistant media reference was lost during canonical format conversion: %s", prepared.Body)
	require.NotContains(t, body, "provider_item_id",
		"provider-specific media metadata leaked into Chat Completions: %s", prepared.Body)
}

func TestProjectRenderedMediaOmitsHistoricalImagesAboveClaudeLimit(t *testing.T) {
	const maxClaudeImageBytes = claudeImageBase64Limit * 3 / 4
	openRouterGPTWithClaudeFallback := Client{
		ProviderModelSlug: "openai/gpt-6-sol",
		APIVariant:        modelprotocol.APIVariantOpenRouter,
		APIVariantOptions: json.RawMessage(`{"models":["anthropic/claude-fable-5.1"]}`),
	}
	for _, test := range []struct {
		client    Client
		sizeBytes int64
		want      int
	}{
		{client: Client{ProviderModelSlug: "anthropic/claude-fable-5.1"}, sizeBytes: maxClaudeImageBytes, want: 1},
		{client: Client{ProviderModelSlug: "anthropic/claude-fable-5.1"}, sizeBytes: maxClaudeImageBytes + 1},
		{client: Client{ProviderModelSlug: "us.anthropic.claude-opus-5-5"}, sizeBytes: maxClaudeImageBytes + 1},
		{client: openRouterGPTWithClaudeFallback, sizeBytes: maxClaudeImageBytes + 1},
		{client: Client{ProviderModelSlug: "openai/gpt-6-sol"}, sizeBytes: maxClaudeImageBytes + 1, want: 1},
	} {
		resolved := mediaTestResolved()
		image := resolved[mediaTestImageID]
		image.SizeBytes = test.sizeBytes
		resolved[mediaTestImageID] = image
		rendered := test.client.ProjectRenderedMedia(modelcontext.Bundle{
			ToolResults: []modelcontext.ToolResultRef{{
				Name:                "storage_read",
				SourceEventSequence: 1,
				ContentParts:        json.RawMessage(`[{"type":"media_ref","artifact_id":"` + mediaTestImageID + `"}]`),
			}},
			ResolvedMedia: resolved,
		})
		require.Len(t, rendered, test.want, "%s with a %d", test.client.ProviderModelSlug, test.sizeBytes)
	}
}

func TestToolResultOutputOmitsResolvedImageFromText(t *testing.T) {
	got := toolResultOutput([]modelcontext.ContentBlock{
		{Type: modelcontext.BlockText, Text: "before image"},
		{Type: modelcontext.BlockMediaRef, ArtifactID: mediaTestImageID,
			Media: &modelcontext.RenderedMedia{Media: mediaTestResolved()[mediaTestImageID]}},
		{Type: modelcontext.BlockText, Text: "after image"},
	})
	require.Contains(t, got, "before image", "resolved image tool result lost content")
	require.Contains(t, got, "after image", "resolved image tool result lost content")
	require.NotContains(t, got, mediaTestPublicID(mediaTestImageID), "resolved image leaked into text-only tool result")
	require.NotContains(t, got, mediaTestImageData, "resolved image leaked into text-only tool result")
}

func TestPrepareAddsToolResultImageAfterAllToolMessages(t *testing.T) {
	client := Client{
		EndpointPath:      testEndpointPath,
		ProviderModelSlug: "gpt-test",
		APIVariant:        modelprotocol.APIVariantOpenRouter,
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{
				{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[{"type":"text","text":"capture"}]`)},
				messageAtSequence(modeltest.AssistantToolCallMessage("mcc_1", "tcl_text", "tcl_image"), 2),
			},
			ToolResults: []modelcontext.ToolResultRef{
				{
					ToolCallID:         "tcl_text",
					ModelCallContextID: "mcc_1",
					ProviderCallID:     "call_text",
					Name:               "read_status",
					Input:              json.RawMessage(`{}`),
					ContentParts:       json.RawMessage(`[{"type":"text","text":"ready"}]`),
				},
				{
					ToolCallID:         "tcl_image",
					ModelCallContextID: "mcc_1",
					ProviderCallID:     "call_image",
					Name:               "screenshot",
					Input:              json.RawMessage(`{}`),
					ContentParts: json.RawMessage(`[
						{"type":"structured_data","value":{"outcome":"succeeded"}},
						{"type":"media_ref","artifact_id":"` + mediaTestImageID + `"}
					]`),
				},
			},
			ResolvedMedia: mediaTestResolved(),
		},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	if len(payload.Messages) != 5 ||
		payload.Messages[2].Role != string(chatRoleTool) ||
		payload.Messages[2].ToolCallID != "call_text" ||
		payload.Messages[3].Role != string(chatRoleTool) ||
		payload.Messages[3].ToolCallID != "call_image" ||
		payload.Messages[4].Role != string(chatRoleUser) {
		t.Fatalf("tool-result image message ordering is wrong: %s", prepared.Body)
	}
	if string(payload.Messages[3].Content) != `"{\"outcome\":\"succeeded\"}"` {
		t.Fatalf("image tool result text = %s, want succeeded outcome", payload.Messages[3].Content)
	}
	var content []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	require.NoError(t, json.Unmarshal(payload.Messages[4].Content, &content), "decode image message")
	if len(content) != 2 || content[0].Type != "text" || content[1].Type != "image_url" ||
		!strings.Contains(content[0].Text, "screenshot") ||
		!strings.Contains(content[0].Text, "tool_call_id: call_image") ||
		!strings.Contains(content[0].Text, mediaTestPublicID(mediaTestImageID)) ||
		content[1].ImageURL.URL != "data:image/png;base64,"+mediaTestImageData {
		t.Fatalf("unexpected tool-result image content: %s", payload.Messages[4].Content)
	}
}

func TestOpenRouterFallbackModelsBudgetLargestImageCandidate(t *testing.T) {
	media := resolvedPNGMedia(t, mediaTestImageID, 3840, 2160)
	bundle := modelcontext.Bundle{
		AgentConfigID: uuid.New(), ConfiguredModelRevisionID: uuid.New(), InputEventSequence: 1,
		Messages: []modelcontext.Message{{
			Sequence: 1,
			Role:     modelprotocol.RoleUser,
			Content:  json.RawMessage(`[{"type":"media_ref","artifact_id":"` + mediaTestImageID + `"}]`),
		}},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{mediaTestImageID: media},
	}
	caps := model.Capabilities{ContextWindowTokens: 20_000, DefaultMaxOutputTokens: 1_000}
	client := Client{
		BaseURL: "https://openrouter.ai/api/v1", EndpointPath: testEndpointPath, ModelCapabilities: caps,
		ProviderModelSlug: "anthropic/claude-sonnet-4.6",
		APIVariant:        modelprotocol.APIVariantOpenRouter,
		APIVariantOptions: json.RawMessage(`{"models":["openai/gpt-5.6"]}`),
	}
	prepare := func() model.PreparedRequest {
		t.Helper()
		p, err := model.PrepareForSend(t.Context(), client, model.PrepareForSendInput{
			Context: bundle, Policy: model.RequestPolicyFromCapabilities(caps),
		})
		require.NoError(t, err)
		return p
	}
	first := prepare()
	fallback := model.OpenAIImageTokenEstimate("openai/gpt-5.6", media)
	require.Greater(t, fallback, model.OpenAIImageTokenEstimate(client.ProviderModelSlug, media))
	require.Len(t, first.RenderedMedia, 1)
	require.Equal(t, fallback, first.RenderedMedia[0].TokenEstimate)

	bundle.Messages = append(bundle.Messages, modelcontext.Message{
		Role: modelprotocol.RoleAssistant, Sequence: 2, InputEventSequence: 1,
		AgentConfigID: bundle.AgentConfigID, ConfiguredModelRevisionID: bundle.ConfiguredModelRevisionID,
		ProviderReplaySource: model.ProviderReplayIdentityForClient("", client), InputFingerprint: first.InputFingerprint,
		Usage:   modelenvelope.Usage{InputTokens: modelenvelope.Reported(2_000)},
		Content: json.RawMessage(`[{"type":"text","text":"ok"}]`),
	}, modelcontext.Message{
		Role: modelprotocol.RoleAssistant, Sequence: 3, StopReason: modelenvelope.StopReasonError,
		Content: json.RawMessage(`[{"type":"error","text":"failed attempt"}]`),
	}, modelcontext.Message{
		Role: modelprotocol.RoleUser, Sequence: 4,
		Content: json.RawMessage(`[{"type":"text","text":"` + strings.Repeat("abc ", 10_000) + `"}]`),
	})
	bundle.InputEventSequence = 4
	next := prepare()
	require.True(t, next.InputBudget.OverBudget(), "the retry can still route to the expensive fallback")
	require.False(t, next.UsesProviderInputUsage)

	bundle.Messages[1].Usage.InputTokens = modelenvelope.Reported(12_000)
	expensive := prepare()
	require.True(t, expensive.UsesProviderInputUsage)
	require.Greater(t, expensive.InputTokenEstimate, next.InputTokenEstimate)
}

func resolvedPNGMedia(t *testing.T, artifactID string, width, height int) modelcontext.ResolvedMedia {
	t.Helper()
	var body bytes.Buffer
	require.NoError(t, png.Encode(&body, image.NewGray(image.Rect(0, 0, width, height))), "encode PNG")
	return modelcontext.ResolvedMedia{
		ArtifactID: artifactID,
		Kind:       modelcontext.AttachmentKindImage,
		MediaType:  "image/png",
		SizeBytes:  int64(body.Len()),
		Data:       body.Bytes(),
	}
}

func TestPrepareSelectsEachOccurrenceOfRepeatedMedia(t *testing.T) {
	client := Client{
		EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test",
		ModelCapabilities: model.Capabilities{InputModalities: []string{modelcontext.InputModalityText}},
	}
	// For this route a historical PDF is only a reference. An opening
	// PDF still has to be projected so modality validation can reject it.
	id := uuid.New()
	ref := json.RawMessage(`[{"type":"media_ref","artifact_id":"` + mediaTestDocumentID + `"}]`)
	bundle := modelcontext.Bundle{
		OpeningInputIDs: []uuid.UUID{id},
		Messages: []modelcontext.Message{
			{Sequence: 1, Role: modelprotocol.RoleUser, Content: ref},
			{Sequence: 2, Role: modelprotocol.RoleUser, Content: ref, AgentInputID: id.String()},
		},
		ResolvedMedia: mediaTestResolved(),
	}
	projected, err := client.Project(t.Context(), model.PrepareInput{Context: bundle})
	require.NoError(t, err)
	require.Len(t, projected.RenderedMedia, 1)
	require.Equal(t, 1, strings.Count(string(projected.Body), "data:application/pdf;base64,"))
	require.Equal(t, 2, strings.Count(string(projected.Body), mediaTestPublicID(mediaTestDocumentID)))
	require.InDelta(t, modelcontext.DefaultBinaryDocumentTokenEstimate, projected.InputTokenEstimate, 200)
}
