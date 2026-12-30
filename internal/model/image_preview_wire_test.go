package model_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/openaichatcompletions"
	"github.com/omnara-ai/omnara/internal/model/openairesponses"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/stretchr/testify/require"
)

func testJPEG(t testing.TB, width, height int) modelcontext.ResolvedMedia {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, width, height)), nil))
	return modelcontext.ResolvedMedia{
		ArtifactID: uuid.NewString(), Kind: modelcontext.AttachmentKindImage, MediaType: "image/jpeg",
		SizeBytes: int64(buf.Len()), Data: buf.Bytes(),
	}
}

func imageRefs(media modelcontext.ResolvedMedia, count int) json.RawMessage {
	ref := `{"type":"media_ref","artifact_id":"` + media.ArtifactID + `"}`
	return json.RawMessage("[" + strings.Repeat(ref+",", count-1) + ref + "]")
}

func uploadedImageBundle(media modelcontext.ResolvedMedia) modelcontext.Bundle {
	return modelcontext.Bundle{
		ImagePreviews: &modelcontext.ImagePreviews{},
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
			Input: json.RawMessage(`{"view":true}`), ContentParts: imageRefs(media, 1),
		}},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{media.ArtifactID: media},
	}
}

func TestClaudeToolImageAcrossTurns(t *testing.T) {
	client := openaichatcompletions.Client{
		BaseURL: "https://openrouter.ai/api/v1", EndpointPath: "/chat/completions",
		ProviderModelSlug: "anthropic/claude-sonnet-5", APIVariant: modelprotocol.APIVariantOpenRouter,
	}
	large := testJPEG(t, 4000, 400)
	small := testJPEG(t, 32, 32)
	original := bytes.Clone(large.Data)
	bundle := uploadedImageBundle(large)
	bundle.ResolvedMedia[small.ArtifactID] = small
	bundle.Messages[0].Content = imageRefs(small, 19)
	prepare := func(count int) model.PreparedRequest {
		t.Helper()
		prepared, err := client.Prepare(t.Context(), model.PrepareInput{
			Context: bundle, Policy: model.RequestPolicy{MaxOutputTokens: 1024},
		})
		require.NoError(t, err)
		require.Len(t, prepared.RenderedMedia, count)
		return prepared
	}
	atLimit := prepare(20)
	require.True(t, bytes.Contains(atLimit.Body, []byte(base64.StdEncoding.EncodeToString(original))))
	bundle.Messages[0].Content = imageRefs(small, 20)
	fresh := prepare(21)
	bundle.Messages = append(bundle.Messages, modelcontext.Message{
		Role: modelprotocol.RoleUser, Sequence: 4, Content: json.RawMessage(`[{"type":"text","text":"Continue."}]`),
	})
	retained := prepare(21)
	require.Equal(t, retained.InputFingerprint, prepare(21).InputFingerprint)
	for _, request := range []model.PreparedRequest{fresh, retained} {
		var payload struct {
			Messages []struct{ Content json.RawMessage }
		}
		require.NoError(t, json.Unmarshal(request.Body, &payload))
		var blocks []struct {
			ImageURL struct{ URL string } `json:"image_url"`
		}
		require.GreaterOrEqual(t, len(payload.Messages), 4)
		require.NoError(t, json.Unmarshal(payload.Messages[3].Content, &blocks))
		require.Len(t, blocks, 2)
		data, ok := strings.CutPrefix(blocks[1].ImageURL.URL, "data:image/jpeg;base64,")
		require.True(t, ok)
		preview, err := base64.StdEncoding.DecodeString(data)
		require.NoError(t, err)
		img, err := jpeg.Decode(bytes.NewReader(preview))
		require.NoError(t, err)
		require.LessOrEqual(t, img.Bounds().Dx(), 3000)
		require.InDelta(t, img.Bounds().Dx(), img.Bounds().Dy()*10, 5)
		rendered := request.RenderedMedia[20]
		require.Equal(t, preview, rendered.Media.Data)
		require.Equal(t, int64(len(preview)), rendered.Media.SizeBytes)
		require.Equal(t, model.AnthropicImageTokenEstimate(client.ProviderModelSlug, rendered.Media), rendered.TokenEstimate)
		require.Equal(t, 20, bytes.Count(request.Body, []byte(base64.StdEncoding.EncodeToString(small.Data))))
		require.False(t, bytes.Contains(request.Body, []byte(base64.StdEncoding.EncodeToString(original))))
	}
	require.Equal(t, original, bundle.ResolvedMedia[large.ArtifactID].Data)
	bundle.Messages = bundle.Messages[:2]
	bundle.Messages[0].Content = imageRefs(small, 19)
	require.Equal(t, atLimit.InputFingerprint, prepare(20).InputFingerprint)
}

func TestSingleImageSizeByRoute(t *testing.T) {
	media := testJPEG(t, 80, 8001)
	opening := uuid.New()
	input := model.PrepareInput{
		Context: modelcontext.Bundle{
			OpeningInputIDs: []uuid.UUID{opening},
			Messages: []modelcontext.Message{{
				Role: modelprotocol.RoleUser, Sequence: 1, AgentInputID: opening.String(), Content: imageRefs(media, 1),
			}},
			ResolvedMedia: map[string]modelcontext.ResolvedMedia{media.ArtifactID: media},
		},
		Policy: model.RequestPolicy{MaxOutputTokens: 1024},
	}
	clients := append(budgetWireClients(wireClientConfig{}), wireClient{
		name: "fallback/responses",
		client: openairesponses.Client{
			BaseURL: "https://openrouter.ai/api/v1", EndpointPath: "/responses", ProviderModelSlug: "openai/gpt-5.6",
			APIVariantOptions: json.RawMessage(`{"models":["anthropic/claude-opus-4.7"]}`),
		},
	})
	for _, tc := range clients {
		t.Run(tc.name, func(t *testing.T) {
			request, err := tc.client.Project(t.Context(), input)
			require.NoError(t, err)
			require.Len(t, request.RenderedMedia, 1)
			sent := request.RenderedMedia[0].Media
			require.True(t, bytes.Contains(request.Body, []byte(base64.StdEncoding.EncodeToString(sent.Data))))
			switch tc.name {
			case "native/anthropic", "bedrock/anthropic", "openrouter/chat", "fallback/responses":
			default:
				require.Equal(t, media.Data, sent.Data)
				return
			}
			img, _, err := image.Decode(bytes.NewReader(sent.Data))
			require.NoError(t, err)
			require.LessOrEqual(t, img.Bounds().Dy(), 8000)
			require.InDelta(t, float64(img.Bounds().Dy())/100, img.Bounds().Dx(), 1)
		})
	}
}

func TestClaudeOmittedToolImageKeepsArtifactReference(t *testing.T) {
	truncated := testJPEG(t, 8001, 80)
	truncated.Data = truncated.Data[:len(truncated.Data)/2]
	_, _, err := image.DecodeConfig(bytes.NewReader(truncated.Data))
	require.NoError(t, err)
	for name, data := range map[string][]byte{
		"invalid header":     []byte("broken"),
		"incomplete image":   truncated.Data,
		"over decode budget": testJPEG(t, 10000, 4001).Data,
	} {
		t.Run(name, func(t *testing.T) {
			media := modelcontext.ResolvedMedia{
				ArtifactID: uuid.NewString(), Kind: modelcontext.AttachmentKindImage,
				MediaType: "image/jpeg", Data: data, SizeBytes: int64(len(data)),
			}
			client := openaichatcompletions.Client{
				BaseURL: "https://openrouter.ai/api/v1", EndpointPath: "/chat/completions",
				ProviderModelSlug: "openai/gpt-5.6",
				APIVariantOptions: json.RawMessage(`{"models":["anthropic/claude-opus-4.7"]}`),
			}
			request, err := client.Project(t.Context(), model.PrepareInput{
				Policy:  model.RequestPolicy{MaxOutputTokens: 1024},
				Context: uploadedImageBundle(media),
			})
			require.NoError(t, err)
			require.Empty(t, request.RenderedMedia)
			require.NotContains(t, string(request.Body), "image_url")
			require.Contains(t, string(request.Body), modelcontext.ArtifactPublicID(media.ArtifactID))
			require.Contains(t, string(request.Body), "not included in the current model context")
		})
	}
}

func TestClaudeImageThresholdWithDocuments(t *testing.T) {
	large := testJPEG(t, 4000, 400)
	small := testJPEG(t, 32, 32)
	doc := modelcontext.ResolvedMedia{
		ArtifactID: uuid.NewString(), Kind: modelcontext.AttachmentKindDocument,
		MediaType: "application/pdf", Data: []byte("%PDF-1.7"),
	}
	bundle := uploadedImageBundle(large)
	bundle.ResolvedMedia[small.ArtifactID] = small
	bundle.ResolvedMedia[doc.ArtifactID] = doc
	bundle.Messages[0].Content = imageRefs(small, 19)
	bundle.Messages = append(bundle.Messages, modelcontext.Message{
		Role: modelprotocol.RoleUser, Sequence: 4, Content: imageRefs(doc, 1),
	})
	for _, tc := range budgetWireClients(wireClientConfig{}) {
		if tc.name != "native/anthropic" && tc.name != "bedrock/anthropic" && tc.name != "openrouter/chat" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			request, err := tc.client.Project(t.Context(), model.PrepareInput{
				Context: bundle, Policy: model.RequestPolicy{MaxOutputTokens: 1024},
			})
			require.NoError(t, err)
			require.Len(t, request.RenderedMedia, 21)
			original := base64.StdEncoding.EncodeToString(large.Data)
			require.Equal(t, tc.name == "native/anthropic", bytes.Contains(request.Body, []byte(original)))
		})
	}
}
