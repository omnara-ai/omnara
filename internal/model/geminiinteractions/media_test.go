package geminiinteractions

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

func TestMediaEncoding(t *testing.T) {
	client := Client{
		EndpointPath:      "/interactions",
		ProviderModelSlug: "gemini-4-hydrogen",
		ModelCapabilities: model.Capabilities{
			InputModalities: []string{
				modelcontext.InputModalityText,
				modelcontext.InputModalityImage,
				modelcontext.InputModalityAudio,
			},
		},
	}

	imageBytes := bytes.Repeat([]byte("p"), 2048)
	audioBytes := []byte("m4a-bytes")
	pdfBytes := []byte("%PDF-1.7")
	textBytes := []byte("hello from file")

	bundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{
			{
				Role:     modelprotocol.RoleUser,
				Sequence: 10,
				Content: json.RawMessage(`[
					{"type":"media_ref","artifact_id":"art_img"},
					{"type":"media_ref","artifact_id":"art_aud"},
					{"type":"media_ref","artifact_id":"art_pdf"},
					{"type":"media_ref","artifact_id":"art_txt"}
				]`),
			},
			{
				Role:               modelprotocol.RoleAssistant,
				Sequence:           20,
				ModelCallContextID: "mcc_1",
				Content:            json.RawMessage(`[{"type":"tool_call","tool_call_id":"tc_1"}]`),
			},
		},
		ToolResults: []modelcontext.ToolResultRef{
			{
				ToolCallID:          "tc_1",
				ModelCallContextID:  "mcc_1",
				ProviderCallID:      "call_1",
				Name:                "screenshot",
				Input:               json.RawMessage(`{}`),
				ContentParts:        json.RawMessage(`[{"type":"media_ref","artifact_id":"art_img"}]`),
				Outcome:             executionstore.ToolResultOutcomeSucceeded,
				SourceEventSequence: 20,
				ResultEventSequence: 30,
			},
		},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{
			"art_img": {
				ArtifactID: "art_img",
				Kind:       modelcontext.AttachmentKindImage,
				MediaType:  "image/png",
				Data:       imageBytes,
				SizeBytes:  int64(len(imageBytes)),
			},
			"art_aud": {
				ArtifactID: "art_aud",
				Kind:       modelcontext.AttachmentKindAudio,
				MediaType:  "audio/mp4",
				Data:       audioBytes,
				SizeBytes:  int64(len(audioBytes)),
			},
			"art_pdf": {
				ArtifactID: "art_pdf",
				Kind:       modelcontext.AttachmentKindDocument,
				MediaType:  "application/pdf",
				Data:       pdfBytes,
				SizeBytes:  int64(len(pdfBytes)),
			},
			"art_txt": {
				ArtifactID: "art_txt",
				Kind:       modelcontext.AttachmentKindDocument,
				MediaType:  "text/plain",
				Filename:   "note.txt",
				Data:       textBytes,
				SizeBytes:  int64(len(textBytes)),
			},
		},
	}

	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: bundle})
	require.NoError(t, err)
	body := string(prepared.Body)
	require.Contains(
		t,
		body,
		`"type":"image","mime_type":"image/png","data":"`+base64.StdEncoding.EncodeToString(imageBytes)+`"`,
	)
	require.Contains(
		t,
		body,
		`"type":"audio","mime_type":"audio/m4a","data":"`+base64.StdEncoding.EncodeToString(audioBytes)+`"`,
	)
	require.Contains(
		t,
		body,
		`"type":"document","mime_type":"application/pdf","data":"`+base64.StdEncoding.EncodeToString(pdfBytes)+`"`,
	)
	require.Contains(t, body, "hello from file")

	rendered := client.ProjectRenderedMedia(bundle)
	require.Len(t, rendered, 5)
}

func TestPrepareKeepsLargeMedia(t *testing.T) {
	const imageBytes = 8 * 1024 * 1024
	client := Client{
		EndpointPath:      "/interactions",
		ProviderModelSlug: "gemini-4-hydrogen",
	}
	resolved := map[string]modelcontext.ResolvedMedia{}
	for id, fill := range map[string]byte{"art_1": 'a', "art_2": 'b'} {
		resolved[id] = modelcontext.ResolvedMedia{
			ArtifactID: id,
			Kind:       modelcontext.AttachmentKindImage,
			MediaType:  "image/png",
			Data:       bytes.Repeat([]byte{fill}, imageBytes),
			SizeBytes:  imageBytes,
		}
	}
	// The first image is in an older message, which the former limit replaced with text.
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		Messages: []modelcontext.Message{
			{
				Role:     modelprotocol.RoleUser,
				Sequence: 10,
				Content:  json.RawMessage(`[{"type":"media_ref","artifact_id":"art_1"}]`),
			},
			{
				Role:     modelprotocol.RoleUser,
				Sequence: 20,
				Content:  json.RawMessage(`[{"type":"media_ref","artifact_id":"art_2"}]`),
			},
		},
		ResolvedMedia: resolved,
	}})
	require.NoError(t, err)
	require.Greater(t, len(prepared.Body), 20_000_000)
	require.Equal(t, 2, bytes.Count(prepared.Body, []byte(`"type":"image"`)))
}
