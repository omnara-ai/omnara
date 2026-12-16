package geminigeneratecontent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestMediaEncodingImagesDocumentsAudioAndToolResults(t *testing.T) {
	t.Parallel()
	var imgBuf bytes.Buffer
	require.NoError(t, png.Encode(&imgBuf, image.NewRGBA(image.Rect(0, 0, 16, 16))))
	imgB64 := base64.StdEncoding.EncodeToString(imgBuf.Bytes())
	audioBytes := []byte("RIFFfakewav")
	audioB64 := base64.StdEncoding.EncodeToString(audioBytes)
	pdfBytes := []byte("%PDF-1.4\n")
	pdfB64 := base64.StdEncoding.EncodeToString(pdfBytes)

	const (
		imgID   = "019b18be-0000-7000-8000-00000000f001"
		pdfID   = "019b18be-0000-7000-8000-00000000f002"
		audioID = "019b18be-0000-7000-8000-00000000f003"
		txtID   = "019b18be-0000-7000-8000-00000000f004"
	)
	client := Client{
		EndpointPath:      "/models",
		ProviderModelSlug: "gemini-3.5-flash",
		ModelCapabilities: model.Capabilities{
			InputModalities: []string{
				modelcontext.InputModalityText,
				modelcontext.InputModalityImage,
				modelcontext.InputModalityFile,
				modelcontext.InputModalityAudio,
			},
		},
	}
	bundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{
			{
				Role:     modelprotocol.RoleUser,
				Sequence: 1,
				Content: json.RawMessage(`[
					{"type":"media_ref","artifact_id":"` + pdfID + `"},
					{"type":"media_ref","artifact_id":"` + audioID + `"},
					{"type":"media_ref","artifact_id":"` + txtID + `"}
				]`),
			},
			{
				Role: modelprotocol.RoleAssistant, Sequence: 2, ModelCallContextID: "ctx_1",
				Content: json.RawMessage(`[{"type":"tool_call","tool_call_id":"tc_1"}]`),
			},
		},
		ToolResults: []modelcontext.ToolResultRef{{
			ToolCallID: "tc_1", ModelCallContextID: "ctx_1", ProviderCallID: "call_1",
			Name: "storage_read", Input: json.RawMessage(`{}`),
			Outcome: executionstore.ToolResultOutcomeSucceeded, SourceEventSequence: 2, ResultEventSequence: 3,
			ContentParts: json.RawMessage(`[{"type":"media_ref","artifact_id":"` + imgID + `"}]`),
		}},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{
			imgID: {
				ArtifactID: imgID, Kind: modelcontext.AttachmentKindImage, MediaType: "image/png",
				Filename: "pic.png", SizeBytes: int64(imgBuf.Len()), Data: imgBuf.Bytes(),
			},
			pdfID: {
				ArtifactID: pdfID, Kind: modelcontext.AttachmentKindDocument, MediaType: "application/pdf",
				Filename: "doc.pdf", SizeBytes: int64(len(pdfBytes)), Data: pdfBytes,
			},
			audioID: {
				ArtifactID: audioID, Kind: modelcontext.AttachmentKindAudio, MediaType: "audio/wav",
				Filename: "clip.wav", SizeBytes: int64(len(audioBytes)), Data: audioBytes,
			},
			txtID: {
				ArtifactID: txtID, Kind: modelcontext.AttachmentKindDocument, MediaType: "text/plain",
				Filename: "notes.txt", SizeBytes: 11, Data: []byte("hello notes"),
			},
		},
	}

	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: bundle})
	require.NoError(t, err)
	body := string(prepared.Body)
	require.Contains(t, body, pdfB64)
	require.Contains(t, body, audioB64)
	require.Contains(t, body, imgB64)
	require.Contains(t, body, "hello notes")
	require.Len(t, prepared.RenderedMedia, 4)

	// Without audio input modality declared, audio falls back to text ref rather than inlineData.
	noAudioClient := client
	noAudioClient.ModelCapabilities.InputModalities = []string{
		modelcontext.InputModalityText,
		modelcontext.InputModalityImage,
	}
	preparedNoAudio, err := noAudioClient.Prepare(context.Background(), model.PrepareInput{Context: bundle})
	require.NoError(t, err)
	require.NotContains(t, string(preparedNoAudio.Body), audioB64)

	// Gemini 2.5 does not support multimodal functionResponse.parts, so tool-result images
	// are emitted as sibling inlineData parts in the user turn after functionResponse.
	gemini25Client := client
	gemini25Client.ProviderModelSlug = "gemini-2.5-flash"
	prepared25, err := gemini25Client.Prepare(context.Background(), model.PrepareInput{Context: bundle})
	require.NoError(t, err)
	require.Contains(t, string(prepared25.Body), imgB64)
	require.Contains(t, string(prepared25.Body), pdfB64)
	require.Contains(t, string(prepared25.Body), audioB64)
	require.Len(t, prepared25.RenderedMedia, 4)
	var body25 struct {
		Contents []struct {
			Role  string `json:"role"`
			Parts []struct {
				FunctionResponse *struct {
					Parts []json.RawMessage `json:"parts"`
				} `json:"functionResponse"`
				InlineData *inlineBlob `json:"inlineData"`
			} `json:"parts"`
		} `json:"contents"`
	}
	require.NoError(t, json.Unmarshal(prepared25.Body, &body25))
	require.Len(t, body25.Contents, 3)
	require.NotNil(t, body25.Contents[2].Parts[0].FunctionResponse)
	require.Empty(t, body25.Contents[2].Parts[0].FunctionResponse.Parts)
	require.NotNil(t, body25.Contents[2].Parts[2].InlineData)
	require.Equal(t, imgB64, body25.Contents[2].Parts[2].InlineData.Data)

	// Unsupported image MIME types (image/gif) are not inlined, while audio/mp4 (.m4a) is mapped to audio/m4a.
	const (
		gifID = "019b18be-0000-7000-8000-00000000f005"
		m4aID = "019b18be-0000-7000-8000-00000000f006"
		oggID = "019b18be-0000-7000-8000-00000000f007"
	)
	mimeBundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{{
			Role:     modelprotocol.RoleUser,
			Sequence: 1,
			Content: json.RawMessage(`[
				{"type":"media_ref","artifact_id":"` + gifID + `"},
				{"type":"media_ref","artifact_id":"` + m4aID + `"},
				{"type":"media_ref","artifact_id":"` + oggID + `"}
			]`),
		}},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{
			gifID: {
				ArtifactID: gifID, Kind: modelcontext.AttachmentKindImage, MediaType: "image/gif",
				Filename: "anim.gif", SizeBytes: 6, Data: []byte("GIF89a"),
			},
			m4aID: {
				ArtifactID: m4aID, Kind: modelcontext.AttachmentKindAudio, MediaType: "audio/mp4",
				Filename: "clip.m4a", SizeBytes: 8, Data: []byte("ftypM4A "),
			},
			oggID: {
				ArtifactID: oggID, Kind: modelcontext.AttachmentKindAudio, MediaType: "audio/ogg",
				Filename: "clip.ogg", SizeBytes: 8, Data: []byte("OggSdata"),
			},
		},
	}
	preparedMime, err := client.Prepare(context.Background(), model.PrepareInput{Context: mimeBundle})
	require.NoError(t, err)
	require.NotContains(t, string(preparedMime.Body), base64.StdEncoding.EncodeToString([]byte("GIF89a")))
	require.Contains(t, string(preparedMime.Body), `"mimeType":"audio/m4a"`)
	require.Contains(t, string(preparedMime.Body), base64.StdEncoding.EncodeToString([]byte("ftypM4A ")))
	require.Contains(t, string(preparedMime.Body), base64.StdEncoding.EncodeToString([]byte("OggSdata")))
	require.Len(t, preparedMime.RenderedMedia, 2)
}

func TestPrepareWithinRequestBodyLimitEvictsHistoricalMedia(t *testing.T) {
	t.Parallel()
	const oldID = "019b18be-0000-7000-8000-00000000f010"
	const newID = "019b18be-0000-7000-8000-00000000f011"
	openingID := uuid.New()
	client := Client{
		EndpointPath:      "/models",
		ProviderModelSlug: "gemini-2.5-flash",
	}
	bundle := modelcontext.Bundle{
		OpeningInputIDs: []uuid.UUID{openingID},
		Messages: []modelcontext.Message{
			{
				Role: modelprotocol.RoleUser, Sequence: 1,
				Content: json.RawMessage(`[{"type":"media_ref","artifact_id":"` + oldID + `"}]`),
			},
			{
				Role: modelprotocol.RoleUser, Sequence: 2, AgentInputID: openingID.String(),
				Content: json.RawMessage(`[{"type":"media_ref","artifact_id":"` + newID + `"}]`),
			},
		},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{
			oldID: {
				ArtifactID: oldID, Kind: modelcontext.AttachmentKindImage, MediaType: "image/png",
				Filename: "old.png", SizeBytes: 4096, Data: bytes.Repeat([]byte("a"), 4096),
			},
			newID: {
				ArtifactID: newID, Kind: modelcontext.AttachmentKindImage, MediaType: "image/png",
				Filename: "new.png", SizeBytes: 64, Data: bytes.Repeat([]byte("b"), 64),
			},
		},
	}
	prepared, err := client.prepareWithinRequestBodyLimit(context.Background(), model.PrepareInput{Context: bundle}, 1024)
	require.NoError(t, err)
	require.LessOrEqual(t, len(prepared.Body), 1024)
	require.NotContains(t, string(prepared.Body), base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("a"), 4096)))
	require.Contains(t, string(prepared.Body), base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("b"), 64)))
}
