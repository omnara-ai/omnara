package model_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color/palette"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/anthropicmessages"
	"github.com/omnara-ai/omnara/internal/model/openaichatcompletions"
	"github.com/omnara-ai/omnara/internal/model/openairesponses"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/stretchr/testify/require"
)

func testPNG(t *testing.T, width, height int) modelcontext.ResolvedMedia {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewGray(image.Rect(0, 0, width, height))))
	return modelcontext.ResolvedMedia{
		ArtifactID: uuid.NewString(), Kind: modelcontext.AttachmentKindImage, MediaType: "image/png",
		SizeBytes: int64(buf.Len()), Data: buf.Bytes(),
	}
}

func mediaRefs(media modelcontext.ResolvedMedia, count int) json.RawMessage {
	ref := `{"type":"media_ref","artifact_id":"` + media.ArtifactID + `"}`
	return json.RawMessage("[" + strings.Repeat(ref+",", count-1) + ref + "]")
}

func uploadedImageBundle(media modelcontext.ResolvedMedia) modelcontext.Bundle {
	return modelcontext.Bundle{
		ImagePreviews: modelcontext.NewImagePreviews(),
		Messages: []modelcontext.Message{{
			Role: modelprotocol.RoleUser, Sequence: 1, Content: json.RawMessage(`[{"type":"text","text":"Show the image."}]`),
		}, {
			Role: modelprotocol.RoleAssistant, Sequence: 2, ModelCallContextID: "context",
			Content:    json.RawMessage(`[{"type":"tool_call","tool_call_id":"upload"}]`),
			StopReason: modelenvelope.StopReasonToolUse,
		}},
		ToolResults: []modelcontext.ToolResultRef{{
			Name: "storage_upload", ToolCallID: "upload", ProviderCallID: "upload", ModelCallContextID: "context",
			SourceEventSequence: 2, ResultEventSequence: 3, Outcome: "succeeded",
			Input: json.RawMessage(`{"view":true}`), ContentParts: mediaRefs(media, 1),
		}},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{media.ArtifactID: media},
	}
}

func projectImages(t *testing.T, client model.Client, bundle modelcontext.Bundle) model.PreparedRequest {
	t.Helper()
	request, err := client.Project(t.Context(), model.PrepareInput{
		Context: bundle, Policy: model.RequestPolicy{MaxOutputTokens: 1024},
	})
	require.NoError(t, err)
	return request
}

func TestClaudeToolImageAcrossTurns(t *testing.T) {
	client := openaichatcompletions.Client{
		BaseURL: "https://openrouter.ai/api/v1", EndpointPath: "/chat/completions",
		ProviderModelSlug: "anthropic/claude-sonnet-5",
	}
	large, small := testPNG(t, 4000, 400), testPNG(t, 32, 32)
	original := bytes.Clone(large.Data)
	bundle := uploadedImageBundle(large)
	bundle.ResolvedMedia[small.ArtifactID] = small
	bundle.Messages[0].Content = mediaRefs(small, 19)
	atLimit := projectImages(t, client, bundle)
	require.Contains(t, string(atLimit.Body), base64.StdEncoding.EncodeToString(original))

	bundle.Messages = append(bundle.Messages, modelcontext.Message{
		Role: modelprotocol.RoleUser, Sequence: 4, Content: mediaRefs(small, 1),
	})
	atThreshold := projectImages(t, client, bundle)
	bundle.Messages = append(bundle.Messages, modelcontext.Message{
		Role: modelprotocol.RoleUser, Sequence: 5, Content: json.RawMessage(`[{"type":"text","text":"Continue."}]`),
	})
	retained := projectImages(t, client, bundle)
	require.Equal(t, retained.InputFingerprint, projectImages(t, client, bundle).InputFingerprint)
	for _, request := range []model.PreparedRequest{atThreshold, retained} {
		_, url, ok := strings.Cut(string(request.Body), "data:image/jpeg;base64,")
		require.True(t, ok)
		encoded, _, _ := strings.Cut(url, `"`)
		preview, err := base64.StdEncoding.DecodeString(encoded)
		require.NoError(t, err)
		img, err := jpeg.Decode(bytes.NewReader(preview))
		require.NoError(t, err)
		require.LessOrEqual(t, img.Bounds().Dx(), 3000)
		require.InDelta(t, img.Bounds().Dx(), img.Bounds().Dy()*10, 5)
		require.Len(t, request.RenderedMedia, 21)
		rendered := request.RenderedMedia[19]
		require.Equal(t, preview, rendered.Media.Data)
		require.Equal(t, model.AnthropicImageTokenEstimate(client.ProviderModelSlug, rendered.Media), rendered.TokenEstimate)
		require.NotContains(t, string(request.Body), base64.StdEncoding.EncodeToString(original))
	}
	require.Equal(t, original, bundle.ResolvedMedia[large.ArtifactID].Data)
	bundle.Messages = bundle.Messages[:2]
	require.Equal(t, atLimit.InputFingerprint, projectImages(t, client, bundle).InputFingerprint)
}

func TestImageLimitsByRoute(t *testing.T) {
	native := anthropicmessages.Client{EndpointPath: "/messages", ProviderModelSlug: "claude-sonnet-5"}
	bedrock := native
	bedrock.APIVariant = modelprotocol.APIVariantBedrock
	bedrock.ProviderModelSlug = "anthropic.claude-haiku-4-5"
	gpt := openairesponses.Client{
		BaseURL: "https://openrouter.ai/api/v1", EndpointPath: "/responses", ProviderModelSlug: "openai/gpt-5.6",
	}
	fallback := gpt
	fallback.APIVariantOptions = json.RawMessage(`{"models":["anthropic/claude-opus-4.7"]}`)

	var buf bytes.Buffer
	photo := image.NewGray(image.Rect(0, 0, 8001, 80))
	draw.Draw(photo, image.Rect(0, 0, 4000, 40), image.White, image.Point{}, draw.Src)
	require.NoError(t, jpeg.Encode(&buf, photo, nil))
	// EXIF orientation 6 rotates the white upper-left quadrant to the upper right.
	const exif = "\xff\xe1\x00\x22Exif\x00\x00MM\x00\x2a\x00\x00\x00\x08\x00\x01" +
		"\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00\x00\x00\x00\x00"
	tagged := append([]byte("\xff\xd8"+exif), buf.Bytes()[2:]...)
	large := modelcontext.ResolvedMedia{
		ArtifactID: uuid.NewString(), Kind: modelcontext.AttachmentKindImage, MediaType: "image/jpeg",
		SizeBytes: int64(len(tagged)), Data: tagged,
	}
	opening := uuid.New()
	single := modelcontext.Bundle{
		OpeningInputIDs: []uuid.UUID{opening},
		Messages: []modelcontext.Message{{
			Role: modelprotocol.RoleUser, Sequence: 1, AgentInputID: opening.String(), Content: mediaRefs(large, 1),
		}},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{large.ArtifactID: large},
	}
	for _, client := range []model.Client{native, fallback} {
		request := projectImages(t, client, single)
		require.Len(t, request.RenderedMedia, 1)
		sent := request.RenderedMedia[0].Media.Data
		require.Contains(t, string(request.Body), base64.StdEncoding.EncodeToString(sent))
		preview, err := jpeg.Decode(bytes.NewReader(sent))
		require.NoError(t, err)
		size := preview.Bounds().Size()
		require.LessOrEqual(t, size.Y, 8000)
		require.Greater(t, size.Y, size.X)
		topRight, _, _, _ := preview.At(3*size.X/4, size.Y/4).RGBA()
		topLeft, _, _, _ := preview.At(size.X/4, size.Y/4).RGBA()
		bottomRight, _, _, _ := preview.At(3*size.X/4, 3*size.Y/4).RGBA()
		require.Greater(t, topRight, max(topLeft, bottomRight))
	}
	require.Contains(t, string(projectImages(t, gpt, single).Body), base64.StdEncoding.EncodeToString(large.Data))

	medium := testPNG(t, 4000, 400)
	doc := modelcontext.ResolvedMedia{
		ArtifactID: uuid.NewString(), Kind: modelcontext.AttachmentKindDocument,
		MediaType: "application/pdf", Data: []byte("%PDF-1.7"),
	}
	mixed := uploadedImageBundle(medium)
	mixed.ToolResults[0].ContentParts = mediaRefs(medium, 20)
	mixed.ResolvedMedia[doc.ArtifactID] = doc
	mixed.Messages[0].Content = mediaRefs(doc, 1)
	original := base64.StdEncoding.EncodeToString(medium.Data)
	require.Equal(t, 20, strings.Count(string(projectImages(t, native, mixed).Body), original))
	chat := openaichatcompletions.Client{
		BaseURL: "https://gateway.example", EndpointPath: "/chat/completions", ProviderModelSlug: "anthropic/claude-sonnet-5",
	}
	responses := openairesponses.Client{
		BaseURL: chat.BaseURL, EndpointPath: "/responses", ProviderModelSlug: chat.ProviderModelSlug,
	}
	for _, client := range []model.Client{bedrock, fallback, chat, responses} {
		require.Equal(t, 20, strings.Count(string(projectImages(t, client, mixed).Body), "image/jpeg"))
	}
}

func TestUnusableToolImageKeepsArtifactReference(t *testing.T) {
	client := openaichatcompletions.Client{
		EndpointPath: "/chat/completions", ProviderModelSlug: "anthropic/claude-sonnet-5",
	}
	broken := testPNG(t, 8001, 80)
	broken.Data = broken.Data[:len(broken.Data)/2]
	var buf bytes.Buffer
	require.NoError(t, gif.EncodeAll(&buf, &gif.GIF{
		Config: image.Config{Width: 10000, Height: 4001},
		Image:  []*image.Paletted{image.NewPaletted(image.Rect(0, 0, 1, 1), palette.Plan9)},
		Delay:  []int{0},
	}))
	huge := modelcontext.ResolvedMedia{
		ArtifactID: uuid.NewString(), Kind: modelcontext.AttachmentKindImage, MediaType: "image/gif", Data: buf.Bytes(),
	}
	for _, media := range []modelcontext.ResolvedMedia{broken, huge} {
		request := projectImages(t, client, uploadedImageBundle(media))
		require.Empty(t, request.RenderedMedia)
		require.NotContains(t, string(request.Body), "image_url")
		require.Contains(t, string(request.Body), modelcontext.ArtifactPublicID(media.ArtifactID))
		require.Contains(t, string(request.Body), "not included in the current model context")
	}
}

func TestOpeningPreviewTakesPriorityOverHistoricalPDF(t *testing.T) {
	opening := uuid.New()
	img := testPNG(t, 9000, 8)
	doc := modelcontext.ResolvedMedia{
		ArtifactID: uuid.NewString(), Kind: modelcontext.AttachmentKindDocument, MediaType: "application/pdf",
		Data: make([]byte, modelcontext.MaxResolvedMediaBytes-img.SizeBytes),
	}
	bundle := modelcontext.Bundle{
		OpeningInputIDs: []uuid.UUID{opening},
		Messages: []modelcontext.Message{
			{Role: modelprotocol.RoleUser, Sequence: 1, Content: mediaRefs(doc, 1)},
			{Role: modelprotocol.RoleUser, Sequence: 2, AgentInputID: opening.String(), Content: mediaRefs(img, 1)},
		},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{doc.ArtifactID: doc, img.ArtifactID: img},
	}
	client := anthropicmessages.Client{
		EndpointPath: "/messages", ProviderModelSlug: "claude-sonnet-5",
		ModelCapabilities: model.Capabilities{ContextWindowTokens: 100_000, InputModalities: []string{"text", "file"}},
	}
	bundle.RenderedMedia = model.MediaProjectorForClient(client).ProjectRenderedMedia(bundle)
	input := model.PrepareForSendInput{Context: bundle, Policy: model.RequestPolicy{MaxOutputTokens: 1024}}
	_, err := model.PrepareForSend(t.Context(), client, input)
	var providerErr model.ProviderError
	require.ErrorAs(t, err, &providerErr)
	require.Equal(t, "unsupported_input_modality", providerErr.Code)

	client.ModelCapabilities.InputModalities = []string{"text", "file", "image"}
	prepared, err := model.PrepareForSend(t.Context(), client, input)
	require.NoError(t, err)
	require.False(t, prepared.MediaPrunedForBodyLimit)
	require.Len(t, prepared.RenderedMedia, 1)
	require.Equal(t, img.ArtifactID, prepared.RenderedMedia[0].Media.ArtifactID)
	require.Greater(t, prepared.RenderedMedia[0].Media.SizeBytes, img.SizeBytes)
	require.Contains(t, string(prepared.Body), modelcontext.ArtifactPublicID(doc.ArtifactID))
}
