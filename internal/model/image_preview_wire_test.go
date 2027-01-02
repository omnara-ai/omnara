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
	return encodeTestPNG(t, image.NewGray(image.Rect(0, 0, width, height)), png.DefaultCompression)
}

func encodeTestPNG(t testing.TB, img image.Image, compression png.CompressionLevel) modelcontext.ResolvedMedia {
	t.Helper()
	var buf bytes.Buffer
	encoder := png.Encoder{CompressionLevel: compression}
	require.NoError(t, encoder.Encode(&buf, img))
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
	screenshot := image.NewGray(image.Rect(0, 0, 8000, 500))
	draw.Draw(screenshot, image.Rect(4000, 0, 4001, 500), image.White, image.Point{}, draw.Src)
	large := encodeTestPNG(t, screenshot, png.NoCompression)
	small := testPNG(t, 32, 32)
	original := bytes.Clone(large.Data)
	bundle := uploadedImageBundle(large)
	bundle.ResolvedMedia[small.ArtifactID] = small
	bundle.Messages[0].Content = mediaRefs(small, 19)
	atLimit := projectImages(t, client, bundle)
	require.Len(t, atLimit.RenderedMedia, 20)
	rendered := atLimit.RenderedMedia[19]
	preview := rendered.Media.Data
	img, err := jpeg.Decode(bytes.NewReader(preview))
	require.NoError(t, err)
	require.Equal(t, image.Pt(2_000, 125), img.Bounds().Size())
	line, _, _, _ := img.At(1000, 60).RGBA()
	require.Greater(t, line, uint32(0x1000), "the one-pixel line should survive downsampling")
	require.Equal(t, 72*5, rendered.TokenEstimate, "28-pixel patches in the 2000×125 preview")

	bundle.Messages = append(bundle.Messages, modelcontext.Message{
		Role: modelprotocol.RoleUser, Sequence: 4, Content: mediaRefs(small, 1),
	})
	atThreshold := projectImages(t, client, bundle)
	bundle.Messages = append(bundle.Messages, modelcontext.Message{
		Role: modelprotocol.RoleUser, Sequence: 5, Content: json.RawMessage(`[{"type":"text","text":"Continue."}]`),
	})
	bundle.ImagePreviews = modelcontext.NewImagePreviews()
	retained := projectImages(t, client, bundle)
	require.Equal(t, retained.InputFingerprint, projectImages(t, client, bundle).InputFingerprint)
	require.Len(t, retained.RenderedMedia, 21)
	for _, request := range []model.PreparedRequest{atLimit, atThreshold, retained} {
		body := string(request.Body)
		require.Contains(t, body, "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(preview))
		require.NotContains(t, body, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(original[:96]))
		require.Contains(t, body, base64.StdEncoding.EncodeToString(small.Data))
	}
	require.Equal(t, original, bundle.ResolvedMedia[large.ArtifactID].Data)
	bundle.Messages = bundle.Messages[:2]
	require.Equal(t, atLimit.InputFingerprint, projectImages(t, client, bundle).InputFingerprint)
}

func TestImageLimitsByRoute(t *testing.T) {
	native := anthropicmessages.Client{EndpointPath: "/messages", ProviderModelSlug: "private-deployment"}
	bedrock := anthropicmessages.Client{
		BaseURL: "https://bedrock-runtime.us-west-2.amazonaws.com", EndpointPath: "/gateway/test/anthropic/v1/messages",
		ProviderModelSlug: "claude-eng-default",
	}
	gpt := openairesponses.Client{
		BaseURL: "https://openrouter.ai/api/v1", EndpointPath: "/responses", ProviderModelSlug: "openai/gpt-5.6",
	}
	compatible := native
	compatible.BaseURL = "https://gateway.example"

	var buf bytes.Buffer
	photo := image.NewGray(image.Rect(0, 0, 8001, 80))
	draw.Draw(photo, image.Rect(0, 0, 4000, 40), image.White, image.Point{}, draw.Src)
	require.NoError(t, jpeg.Encode(&buf, photo, nil))
	const exifRotate90CW = "\xff\xe1\x00\x22Exif\x00\x00MM\x00\x2a\x00\x00\x00\x08\x00\x01" +
		"\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00\x00\x00\x00\x00"
	tagged := append([]byte("\xff\xd8"+exifRotate90CW), buf.Bytes()[2:]...)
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
	for _, client := range []anthropicmessages.Client{native, bedrock, compatible} {
		request := projectImages(t, client, single)
		require.Len(t, request.RenderedMedia, 1)
		part := request.RenderedMedia[0]
		require.Contains(t, string(request.Body), base64.StdEncoding.EncodeToString(part.Media.Data))
		require.Equal(t, 72, part.TokenEstimate, "28-pixel patches in the rotated 20×2000 preview")
		preview, err := jpeg.Decode(bytes.NewReader(part.Media.Data))
		require.NoError(t, err)
		size := preview.Bounds().Size()
		require.Equal(t, image.Pt(20, 2000), size)
		topRight, _, _, _ := preview.At(3*size.X/4, size.Y/4).RGBA()
		topLeft, _, _, _ := preview.At(size.X/4, size.Y/4).RGBA()
		bottomRight, _, _, _ := preview.At(3*size.X/4, 3*size.Y/4).RGBA()
		require.Greater(t, topRight, max(topLeft, bottomRight))
	}
	request := projectImages(t, gpt, single)
	require.Contains(t, string(request.Body), base64.StdEncoding.EncodeToString(large.Data))
}

func TestImageByteLimitAppliesToPreviewAcrossTurns(t *testing.T) {
	photo := testPNG(t, 100, 50)
	data := make([]byte, 7_500_001)
	copy(data, photo.Data)
	opening := uuid.New()
	bundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{{
			Role: modelprotocol.RoleUser, Sequence: 1, AgentInputID: opening.String(), Content: mediaRefs(photo, 1),
		}},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{photo.ArtifactID: photo},
	}
	const router = "https://openrouter.ai/api/v1"
	for _, tc := range []struct {
		limit  int
		client model.Client
	}{
		{7_500_000, anthropicmessages.Client{BaseURL: "https://gateway.example",
			EndpointPath: "/messages", ProviderModelSlug: "private-deployment"}},
		{3_750_000, anthropicmessages.Client{BaseURL: "https://bedrock-mantle.us-west-2.api.aws/anthropic/v1",
			EndpointPath: "/messages", ProviderModelSlug: "private-deployment"}},
		{3_750_000, anthropicmessages.Client{APIVariant: modelprotocol.APIVariantBedrock,
			EndpointPath: "/messages", BaseURL: "https://proxy.example", ProviderModelSlug: "private-deployment"}},
		{3_750_000, openaichatcompletions.Client{BaseURL: router, EndpointPath: "/chat/completions",
			ProviderModelSlug: "openrouter/auto@preset/support"}},
		{3_750_000, openaichatcompletions.Client{BaseURL: router, EndpointPath: "/chat/completions",
			ProviderModelSlug: "@preset/support"}},
		{3_750_000, openairesponses.Client{BaseURL: router, EndpointPath: "/responses",
			ProviderModelSlug: "anthropic/claude-sonnet-5"}},
	} {
		client := tc.client
		photo.Data = data[:tc.limit+1]
		photo.SizeBytes = int64(len(photo.Data))
		bundle.ResolvedMedia[photo.ArtifactID] = photo
		bundle.OpeningInputIDs = []uuid.UUID{opening}
		current := projectImages(t, client, bundle)
		require.Len(t, current.RenderedMedia, 1)
		sent := current.RenderedMedia[0]
		require.Contains(t, string(current.Body), client.RequestedProviderModelSlug())
		preview, err := jpeg.Decode(bytes.NewReader(sent.Media.Data))
		require.NoError(t, err)
		require.Equal(t, image.Pt(100, 50), preview.Bounds().Size())
		require.Contains(t, string(current.Body), base64.StdEncoding.EncodeToString(sent.Media.Data))
		bundle.OpeningInputIDs = nil
		require.Equal(t, current.Body, projectImages(t, client, bundle).Body)
	}
}

func TestUnusableToolImageKeepsArtifactReference(t *testing.T) {
	client := openaichatcompletions.Client{
		EndpointPath: "/chat/completions", ProviderModelSlug: "anthropic/claude-sonnet-5",
	}
	broken := testPNG(t, 8001, 80)
	broken.Filename = "chart.png"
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
		require.Equal(t, model.MediaOmissions{UnavailablePreviews: 1}, request.MediaOmissions)
		require.Empty(t, request.RenderedMedia)
		require.NotContains(t, string(request.Body), "image_url")
		require.Contains(t, string(request.Body), modelcontext.ArtifactPublicID(media.ArtifactID))
		require.Contains(t, string(request.Body), "a safe image preview could not be generated")
		if media.Filename != "" {
			require.Contains(t, string(request.Body), media.Filename)
		}
	}
}

func TestGrowingPreviewCanOnlyDisplaceHistory(t *testing.T) {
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
	require.Equal(t, model.MediaOmissions{OverBudget: 1}, prepared.MediaOmissions)
	require.Len(t, prepared.RenderedMedia, 1)
	require.Equal(t, img.ArtifactID, prepared.RenderedMedia[0].Media.ArtifactID)
	require.Greater(t, prepared.RenderedMedia[0].Media.SizeBytes, img.SizeBytes)
	require.Contains(t, string(prepared.Body), modelcontext.ArtifactPublicID(doc.ArtifactID))

	bundle.Messages[0].AgentInputID = opening.String()
	media := client.ProjectRenderedMedia(bundle)
	models := model.ProviderRouteForClient(client, "https://api.anthropic.com/v1").ImageModels(nil)
	omissions, err := models.RenderImages(t.Context(), media, bundle)
	require.NoError(t, err)
	require.Equal(t, 1, omissions.OverBudget)
	require.Empty(t, media[0].OmissionReason)
	require.Contains(t, media[1].OmissionReason, "another current attachment")
}
