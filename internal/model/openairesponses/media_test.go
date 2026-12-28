package openairesponses

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/stretchr/testify/require"
)

const (
	mediaTestImageID      = "019b18be-0000-7000-8000-00000000b001"
	mediaTestDocumentID   = "019b18be-0000-7000-8000-00000000b002"
	mediaTestImageData    = "cG5nIGJ5dGVz"
	mediaTestDocumentData = "cGRmIGJ5dGVz"
)

func mediaTestResolved() map[string]modelcontext.ResolvedMedia {
	return modeltest.ResolvedMedia(mediaTestImageID, mediaTestDocumentID)
}

func mediaTestPublicID(id string) string {
	return modelcontext.ArtifactPublicID(id)
}

func TestPrepareBuildsInputImageAndFileParts(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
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
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Input []struct {
			Role    string `json:"role"`
			Content []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				ImageURL string `json:"image_url"`
				Filename string `json:"filename"`
				FileData string `json:"file_data"`
			} `json:"content"`
		} `json:"input"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	require.Len(t, payload.Input, 1, "unexpected input items: %s", prepared.Body)
	require.Equal(t, "user", payload.Input[0].Role, "unexpected input items: %s", prepared.Body)
	content := payload.Input[0].Content
	if len(content) != 5 ||
		content[0].Type != "input_text" ||
		content[1].Type != "input_text" ||
		content[1].Text != "artifact_id: "+mediaTestPublicID(mediaTestImageID) ||
		content[2].Type != "input_image" ||
		content[3].Type != "input_text" ||
		content[3].Text != "artifact_id: "+mediaTestPublicID(mediaTestDocumentID) ||
		content[4].Type != "input_file" {
		t.Fatalf("unexpected content layout: %s", prepared.Body)
	}
	if content[2].ImageURL != "data:image/png;base64,"+mediaTestImageData {
		t.Fatalf("unexpected image url: %q", content[2].ImageURL)
	}
	if content[4].Filename != "report.pdf" || content[4].FileData != "data:application/pdf;base64,"+mediaTestDocumentData {
		t.Fatalf("unexpected file part: %+v", content[4])
	}
	require.NotContains(t, string(prepared.Body), `"media_ref"`,
		"resolved media must not keep the textual fallback: %s", prepared.Body)
}

func TestPrepareDerivesDocumentFilenameFromMediaType(t *testing.T) {
	const docxID = "019b18be-0000-7000-8000-00000000b003"
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt: "sys",
			Messages: []modelcontext.Message{{Sequence: 1, Role: "user", Content: json.RawMessage(`[
				{"type":"text","text":"review"},
				{"type":"media_ref","artifact_id":"` + docxID + `"}
				]`)}},
			ResolvedMedia: map[string]modelcontext.ResolvedMedia{
				docxID: {
					ArtifactID: docxID,
					Kind:       modelcontext.AttachmentKindDocument,
					MediaType:  "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
					SizeBytes:  10,
					Data:       []byte("docx"),
				},
			},
		},
	})
	require.NoError(t, err, "prepare")
	require.Contains(t, string(prepared.Body), `"filename":"attachment.docx"`,
		"filename must derive its extension from the media type: %s", prepared.Body)
	require.NotContains(t, string(prepared.Body), "document.pdf", "filename must not assume pdf: %s",
		prepared.Body)
}

func TestOpenAIMediaPartRendersTextDocuments(t *testing.T) {
	for _, test := range []struct {
		mediaType string
		filename  string
		data      string
	}{
		{mediaType: "text/plain", filename: "logo.svg", data: `<svg><circle /></svg>`},
		{mediaType: "text/markdown", filename: "notes.md", data: "# Notes"},
	} {
		part, ok := openaiMediaPart(modelcontext.RenderedMedia{Media: modelcontext.ResolvedMedia{
			Kind:      modelcontext.AttachmentKindDocument,
			MediaType: test.mediaType,
			Filename:  test.filename,
			Data:      []byte(test.data),
		}})
		if !ok || part["type"] != responsesContentTypeInputText ||
			part["text"] != "File: "+strconv.Quote(test.filename)+"\n\n"+test.data {
			t.Fatalf("text document part = %+v, ok = %t", part, ok)
		}
		_, ok = part["file_data"]
		require.False(t, ok, "text document included file data: %+v", part)
	}
}

func TestOpenAIMediaPartRendersUTF8SpreadsheetsAsText(t *testing.T) {
	for _, test := range []struct {
		mediaType string
		filename  string
		data      string
	}{
		{mediaType: "text/csv", filename: "data.csv", data: "a,b"},
		{mediaType: "text/tab-separated-values", filename: "data.tsv", data: "a\tb"},
		{mediaType: "text/x-iif", filename: "data.iif", data: "!TRNS\tTRNSID"},
	} {
		part, ok := openaiMediaPart(modelcontext.RenderedMedia{Media: modelcontext.ResolvedMedia{
			Kind:      modelcontext.AttachmentKindDocument,
			MediaType: test.mediaType,
			Filename:  test.filename,
			Data:      []byte(test.data),
		}})
		if !ok || part["type"] != responsesContentTypeInputText ||
			part["text"] != "File: "+strconv.Quote(test.filename)+"\n\n"+test.data {
			t.Fatalf("spreadsheet part = %+v, ok = %t", part, ok)
		}
	}
}

func TestOpenAIMediaPartKeepsBinarySpreadsheetAsFile(t *testing.T) {
	part, ok := openaiMediaPart(modelcontext.RenderedMedia{Media: modelcontext.ResolvedMedia{
		Kind:      modelcontext.AttachmentKindDocument,
		MediaType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		Filename:  "data.xlsx",
		Data:      []byte{0xff},
	}})
	if !ok || part["type"] != responsesContentTypeInputFile ||
		part["filename"] != "data.xlsx" {
		t.Fatalf("binary spreadsheet part = %+v, ok = %t", part, ok)
	}
}

func TestOpenAIMediaPartUsesOpenAITSVMediaTypeForInvalidUTF8(t *testing.T) {
	part, ok := openaiMediaPart(modelcontext.RenderedMedia{Media: modelcontext.ResolvedMedia{
		Kind:      modelcontext.AttachmentKindDocument,
		MediaType: "text/tab-separated-values",
		Filename:  "data.tsv",
		Data:      []byte{0xff},
	}})
	data, isInline := part["file_data"].(modelcontext.AccountedValue)
	if !ok || part["type"] != responsesContentTypeInputFile ||
		!isInline || data.Value != "data:text/tsv;base64,/w==" {
		t.Fatalf("TSV file part = %+v, ok = %t", part, ok)
	}
}

func TestOpenAIMediaPartKeepsInvalidUTF8AsFile(t *testing.T) {
	part, ok := openaiMediaPart(modelcontext.RenderedMedia{Media: modelcontext.ResolvedMedia{
		Kind:      modelcontext.AttachmentKindDocument,
		MediaType: "text/plain",
		Filename:  "notes.txt",
		Data:      []byte{0xff},
	}})
	data, isInline := part["file_data"].(modelcontext.AccountedValue)
	if !ok || part["type"] != responsesContentTypeInputFile ||
		part["filename"] != "notes.txt" || !isInline || data.Value != "data:text/plain;base64,/w==" {
		t.Fatalf("invalid UTF-8 document part = %+v, ok = %t", part, ok)
	}
	_, ok = part["text"]
	require.False(t, ok, "invalid UTF-8 document included text: %+v", part)
}

func TestPrepareRendersNonResolvedMediaPartsAsText(t *testing.T) {
	// Context building only resolves allowlisted media; everything else
	// reaches the adapter unresolved and keeps the textual ref.
	const svgID = "019b18be-0000-7000-8000-00000000b004"
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt: "sys",
			Messages: []modelcontext.Message{{Sequence: 1, Role: "user", Content: json.RawMessage(`[
				{"type":"text","text":"look"},
				{"type":"media_ref","artifact_id":"` + svgID + `"}
			]`)}},
		},
	})
	require.NoError(t, err, "prepare")
	require.NotContains(t, string(prepared.Body), "input_image",
		"non-resolved media must not render as image parts: %s", prepared.Body)
	require.Contains(t, string(prepared.Body), mediaTestPublicID(svgID),
		"non-resolved media must keep the textual ref: %s", prepared.Body)
}

func TestPrepareCanonicalAssistantMediaRefUsesOutputTextFallback(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{{
				Sequence: 1,
				Role:     modelprotocol.RoleAssistant,
				Content: json.RawMessage(
					`[{"type":"media_ref","artifact_id":"` + mediaTestImageID + `"},{"type":"text","text":"historical media"}]`,
				),
			}},
			ResolvedMedia: mediaTestResolved(),
		},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Input []struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	require.Len(t, payload.Input, 1, "canonical assistant media payload")
	require.Equal(t, string(responsesRoleAssistant), payload.Input[0].Role, "canonical assistant media payload")
	require.Len(t, payload.Input[0].Content, 2, "canonical assistant media payload")
	for _, part := range payload.Input[0].Content {
		if part.Type != string(responsesContentTypeOutputText) {
			t.Fatalf("canonical assistant media content = %+v, want only output_text", payload.Input[0].Content)
		}
	}
	if !strings.Contains(payload.Input[0].Content[0].Text, mediaTestPublicID(mediaTestImageID)) ||
		payload.Input[0].Content[1].Text != "historical media" {
		t.Fatalf("canonical assistant media fallback lost history: %+v", payload.Input[0].Content)
	}
}

func TestPrepareToolResultMediaRidesInFunctionCallOutput(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt: "sys",
			Messages: []modelcontext.Message{{
				Sequence: 1,
				Role:     "user",
				Content:  json.RawMessage(`[{"type":"text","text":"screenshot please"}]`),
			}, modeltest.AssistantToolCallMessage("mcc_1", "tcl_1")},
			ToolResults: []modelcontext.ToolResultRef{{
				ToolCallID:         "tcl_1",
				ModelCallContextID: "mcc_1",
				ProviderCallID:     "call_1",
				Name:               "screenshot",
				Input:              json.RawMessage(`{}`),
				ContentParts: json.RawMessage(`[
					{"type":"text","text":"captured"},
					{"type":"media_ref","artifact_id":"` + mediaTestImageID + `"}
				]`),
			}},
			ResolvedMedia: mediaTestResolved(),
		},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Input []json.RawMessage `json:"input"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	var output struct {
		Type   string `json:"type"`
		CallID string `json:"call_id"`
		Output []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			ImageURL string `json:"image_url"`
		} `json:"output"`
	}
	require.NoError(t, json.Unmarshal(payload.Input[len(payload.Input)-1], &output), "decode output item")
	require.Equal(t, "function_call_output", output.Type, "unexpected output item: %+v", output)
	require.Equal(t, "call_1", output.CallID, "unexpected output item: %+v", output)
	if len(output.Output) != 3 ||
		output.Output[0].Type != "input_text" ||
		output.Output[0].Text != "captured" ||
		output.Output[1].Type != "input_text" ||
		output.Output[1].Text != "artifact_id: "+mediaTestPublicID(mediaTestImageID) ||
		output.Output[2].Type != "input_image" {
		t.Fatalf("expected text and image inside function_call_output: %s", payload.Input[len(payload.Input)-1])
	}
	if output.Output[2].ImageURL != "data:image/png;base64,"+mediaTestImageData {
		t.Fatalf("unexpected image output: %+v", output.Output[2])
	}
	if strings.Contains(string(payload.Input[len(payload.Input)-1]), "media_ref") {
		t.Fatalf("function_call_output must not carry the media textual fallback: %s", payload.Input[len(payload.Input)-1])
	}
}

func TestPrepareInterleavesTextAndMediaInOriginalOrder(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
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
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Input []struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	require.Len(t, payload.Input, 1, "unexpected input items: %s", prepared.Body)
	require.Equal(t, "user", payload.Input[0].Role, "unexpected input items: %s", prepared.Body)
	content := payload.Input[0].Content
	wantTypes := []string{
		"input_text", "input_text", "input_image", "input_text", "input_text", "input_file", "input_text",
	}
	require.Len(t, content, len(wantTypes), "want %s", prepared.Body)
	for i, want := range wantTypes {
		require.Equal(t, want, content[i].Type, "content[%d] %s", i, prepared.Body)
	}
	if content[0].Text != "before" || content[3].Text != "middle" || content[6].Text != "after" {
		t.Fatalf("text content lost identity across interleaving: %s", prepared.Body)
	}
}
