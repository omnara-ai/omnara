package model_test

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/anthropicmessages"
	"github.com/omnara-ai/omnara/internal/model/geminiinteractions"
	"github.com/omnara-ai/omnara/internal/model/openaichatcompletions"
	"github.com/omnara-ai/omnara/internal/model/openairesponses"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/stretchr/testify/require"
)

func TestProviderClientsExposeRuntimeMediaProjection(t *testing.T) {
	const artifactID = "019b18be-0000-7000-8000-00000000c001"
	bundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{{
			Role: modelprotocol.RoleUser,
			Content: json.RawMessage(`[
				{"type":"media_ref","artifact_id":"` + artifactID + `"}
			]`),
		}},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{
			artifactID: {
				ArtifactID: artifactID,
				Kind:       modelcontext.AttachmentKindImage,
				MediaType:  "image/png",
				SizeBytes:  16,
				Data:       []byte("image"),
			},
		},
	}
	clients := map[string]model.Client{
		"anthropic messages":  anthropicmessages.Client{},
		"gemini interactions": geminiinteractions.Client{},
		"openai chat":         openaichatcompletions.Client{},
		"openai responses":    openairesponses.Client{},
	}
	for name, client := range clients {
		t.Run(name, func(t *testing.T) {
			projector := model.MediaProjectorForClient(client)
			if projector == nil {
				t.Fatal("outer provider client does not expose its media projector")
			}
			projected := projector.ProjectRenderedMedia(bundle)
			require.Len(t, projected, 1, "projected media")
			require.Equal(t, artifactID, projected[0].Media.ArtifactID, "projected media")
		})
	}
}

func TestMediaProjectorOmitsHistoricalMediaForUnsupportedModalities(t *testing.T) {
	const artifactID = "019b18be-0000-7000-8000-00000000c021"
	const (
		text  = modelcontext.InputModalityText
		image = modelcontext.InputModalityImage
		file  = modelcontext.InputModalityFile
		audio = modelcontext.InputModalityAudio
	)
	mediaRef := json.RawMessage(`[{"type":"media_ref","artifact_id":"` + artifactID + `"}]`)
	openingInputID := uuid.New()
	clients := map[string]func(model.Capabilities) model.Client{
		"anthropic messages": func(c model.Capabilities) model.Client {
			return anthropicmessages.Client{ModelCapabilities: c}
		},
		"gemini interactions": func(c model.Capabilities) model.Client {
			return geminiinteractions.Client{ModelCapabilities: c}
		},
		"openai chat": func(c model.Capabilities) model.Client {
			return openaichatcompletions.Client{ModelCapabilities: c}
		},
		"openai responses": func(c model.Capabilities) model.Client {
			return openairesponses.Client{ModelCapabilities: c}
		},
	}
	textOnly := model.Capabilities{InputModalities: []string{modelcontext.InputModalityText}}
	clients := map[string]model.Client{
		"anthropic messages": anthropicmessages.Client{ProviderModelSlug: "claude-sonnet-5", ModelCapabilities: textOnly},
		"openai chat":        openaichatcompletions.Client{ModelCapabilities: textOnly},
		"openai responses":   openairesponses.Client{ModelCapabilities: textOnly},
	}
	openingInputID := uuid.New()
	for name, client := range clients {
		t.Run(name, func(t *testing.T) {
			projector := model.MediaProjectorForClient(client)
			historical := projector.ProjectRenderedMedia(modelcontext.Bundle{
				Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser, Content: mediaRef}},
				ToolResults: []modelcontext.ToolResultRef{{
					Name:                "storage_read",
					SourceEventSequence: 2,
					ContentParts:        mediaRef,
				}},
				ResolvedMedia: resolved,
			})
		}
	}
}

func TestMediaProjectorKeepsHistoricalRouteParsedPDFForTextOnlyModels(t *testing.T) {
	const artifactID = "019b18be-0000-7000-8000-00000000c022"
	client := openaichatcompletions.Client{
		APIVariant:        modelprotocol.APIVariantOpenRouter,
		ModelCapabilities: model.Capabilities{InputModalities: []string{modelcontext.InputModalityText}},
	}
	rendered := model.MediaProjectorForClient(client).ProjectRenderedMedia(modelcontext.Bundle{
		Messages: []modelcontext.Message{{
			Sequence: 1, Role: modelprotocol.RoleUser,
			Content: json.RawMessage(`[{"type":"media_ref","artifact_id":"` + artifactID + `"}]`),
		}},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{artifactID: {
			ArtifactID: artifactID, Kind: modelcontext.AttachmentKindDocument, MediaType: "application/pdf",
		}},
	})
	require.Len(t, rendered, 1)
	require.True(t, rendered[0].RouteParsed)
}

func TestProviderMediaProjectionMatchesSerializedRepresentations(t *testing.T) {
	const (
		imageID         = "019b18be-0000-7000-8000-00000000c011"
		pdfID           = "019b18be-0000-7000-8000-00000000c012"
		textID          = "019b18be-0000-7000-8000-00000000c013"
		officeID        = "019b18be-0000-7000-8000-00000000c014"
		officeMediaType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	)
	bundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{{
			Role: modelprotocol.RoleUser,
			Content: json.RawMessage(`[
				{"type":"media_ref","artifact_id":"` + imageID + `"},
				{"type":"media_ref","artifact_id":"` + pdfID + `"},
				{"type":"media_ref","artifact_id":"` + textID + `"},
				{"type":"media_ref","artifact_id":"` + officeID + `"}
			]`),
		}},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{
			imageID: {ArtifactID: imageID, Kind: modelcontext.AttachmentKindImage, MediaType: "image/png"},
			pdfID:   {ArtifactID: pdfID, Kind: modelcontext.AttachmentKindDocument, MediaType: "application/pdf"},
			textID:  {ArtifactID: textID, Kind: modelcontext.AttachmentKindDocument, MediaType: "text/plain", SizeBytes: 16},
			officeID: {
				ArtifactID: officeID,
				Kind:       modelcontext.AttachmentKindDocument,
				MediaType:  officeMediaType,
			},
		},
	}
	tests := []struct {
		name   string
		client model.Client
		want   map[string]string
	}{
		{
			name:   "chat sends only supported documents",
			client: openaichatcompletions.Client{},
			want: map[string]string{
				imageID: modelcontext.MediaRepresentationInline + "/image",
				pdfID:   modelcontext.MediaRepresentationInline + "/file",
				textID:  modelcontext.MediaRepresentationInlineText + "/",
			},
		},
		{
			name:   "openrouter chat sends only supported documents",
			client: openaichatcompletions.Client{APIVariant: modelprotocol.APIVariantOpenRouter},
			want: map[string]string{
				imageID: modelcontext.MediaRepresentationInline + "/image",
				pdfID:   modelcontext.MediaRepresentationInline + "/",
				textID:  modelcontext.MediaRepresentationInlineText + "/",
			},
		},
		{
			name: "chat omits historical PDF excluded by grant",
			client: openaichatcompletions.Client{
				ModelCapabilities: model.Capabilities{InputModalities: []string{"text", "image"}},
			},
			want: map[string]string{
				imageID: modelcontext.MediaRepresentationInline + "/image",
				textID:  modelcontext.MediaRepresentationInlineText + "/",
			},
		},
		{
			name:   "anthropic sends supported media",
			client: anthropicmessages.Client{},
			want: map[string]string{
				imageID: modelcontext.MediaRepresentationInline + "/image",
				pdfID:   modelcontext.MediaRepresentationInline + "/file",
				textID:  modelcontext.MediaRepresentationInlineText + "/",
			},
		},
		{
			name:   "gemini sends supported media",
			client: geminiinteractions.Client{},
			want: map[string]string{
				imageID: modelcontext.MediaRepresentationInline + "/image",
				pdfID:   modelcontext.MediaRepresentationInline + "/file",
				textID:  modelcontext.MediaRepresentationInlineText + "/",
			},
		},
		{
			name:   "responses sends images and documents",
			client: openairesponses.Client{},
			want: map[string]string{
				imageID:  modelcontext.MediaRepresentationInline + "/image",
				pdfID:    modelcontext.MediaRepresentationInline + "/file",
				textID:   modelcontext.MediaRepresentationInlineText + "/",
				officeID: modelcontext.MediaRepresentationInline + "/file",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			projected := model.MediaProjectorForClient(test.client).ProjectRenderedMedia(bundle)
			got := make(map[string]string, len(projected))
			for _, item := range projected {
				got[item.Media.ArtifactID] = item.Representation + "/" + item.InputModality()
			}
			require.True(t, maps.Equal(got, test.want), "projected media = %+v, want %+v", got, test.want)
		})
	}
}
