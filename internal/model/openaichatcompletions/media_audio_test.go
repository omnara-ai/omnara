package openaichatcompletions

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/stretchr/testify/require"
)

const mediaTestAudioID = "019b18be-0000-7000-8000-00000000c0a1"

var audioTestCapabilities = model.Capabilities{InputModalities: []string{"text", "audio"}}

func audioTestBundle(mediaType string) modelcontext.Bundle {
	return modelcontext.Bundle{
		Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[
			{"type":"text","text":"what key is this in?"},
			{"type":"media_ref","artifact_id":"` + mediaTestAudioID + `"}
		]`)}},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{mediaTestAudioID: {
			ArtifactID: mediaTestAudioID,
			Kind:       modelcontext.AttachmentKindAudio,
			MediaType:  mediaType,
			Filename:   "take.audio",
			SizeBytes:  1024 * 1024,
			Data:       []byte("audio bytes"),
		}},
	}
}

func TestPrepareBuildsInputAudioParts(t *testing.T) {
	for mediaType, format := range map[string]string{
		"audio/wav":  "wav",
		"audio/mpeg": "mp3",
		"audio/mp4":  "m4a",
		"audio/flac": "flac",
	} {
		client := Client{
			EndpointPath:      testEndpointPath,
			ProviderModelSlug: "google/gemini-test",
			APIVariant:        modelprotocol.APIVariantOpenRouter,
			ModelCapabilities: audioTestCapabilities,
		}
		bundle := audioTestBundle(mediaType)
		require.Len(t, client.ProjectRenderedMedia(bundle), 1, "project %s", mediaType)
		prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: bundle})
		require.NoError(t, err, "prepare %s", mediaType)
		var payload struct {
			Messages []struct {
				Content []struct {
					Type       string `json:"type"`
					Text       string `json:"text"`
					InputAudio struct {
						Data   string `json:"data"`
						Format string `json:"format"`
					} `json:"input_audio"`
				} `json:"content"`
			} `json:"messages"`
		}
		require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
		require.Len(t, payload.Messages, 1, "unexpected messages for %s: %s", mediaType, prepared.Body)
		require.Len(t, payload.Messages[0].Content, 3, "unexpected messages for %s: %s", mediaType, prepared.Body)
		content := payload.Messages[0].Content
		if content[1].Text != "artifact_id: "+mediaTestPublicID(mediaTestAudioID) ||
			content[2].Type != "input_audio" || content[2].InputAudio.Format != format ||
			content[2].InputAudio.Data != "YXVkaW8gYnl0ZXM=" {
			t.Fatalf("unexpected audio part for %s: %s", mediaType, prepared.Body)
		}
	}
}

func TestProjectRenderedMediaGatesAudioOnInputModalities(t *testing.T) {
	bundle := audioTestBundle("audio/mpeg")
	for _, tc := range []struct {
		name       string
		modalities []string
		want       bool
	}{
		{"unspecified", nil, false},
		{"audio", []string{"text", "audio"}, true},
		{"no audio", []string{"text", "image", "file"}, false},
	} {
		client := Client{
			ProviderModelSlug: "google/gemini-test",
			APIVariant:        modelprotocol.APIVariantOpenRouter,
			ModelCapabilities: model.Capabilities{InputModalities: tc.modalities},
		}
		rendered := client.ProjectRenderedMedia(bundle)
		require.Equal(t, tc.want, len(rendered) == 1, "%s: rendered = %+v", tc.name, rendered)
		if !tc.want {
			continue
		}
		if rendered[0].InputModality() != modelcontext.InputModalityAudio ||
			rendered[0].TokenEstimate != 2048 {
			t.Fatalf("%s: unexpected audio projection: %+v", tc.name, rendered[0])
		}
	}
}

func TestProjectRenderedMediaGatesAudioFormatOnAPIVariant(t *testing.T) {
	for _, variant := range []modelprotocol.APIVariant{
		modelprotocol.APIVariantDefault,
		modelprotocol.APIVariantBedrock,
		modelprotocol.APIVariantOpenRouter,
	} {
		for mediaType, openRouterOnly := range map[string]bool{
			"audio/wav":  false,
			"audio/mpeg": false,
			"audio/mp4":  true,
			"audio/flac": true,
		} {
			client := Client{
				ProviderModelSlug: "gpt-audio-test",
				APIVariant:        variant,
				EndpointPath:      testEndpointPath,
				ModelCapabilities: audioTestCapabilities,
			}
			want := !openRouterOnly || variant == modelprotocol.APIVariantOpenRouter
			bundle := audioTestBundle(mediaType)
			rendered := client.ProjectRenderedMedia(bundle)
			require.Equal(t, want, len(rendered) == 1, "%s %s: rendered = %+v", variant, mediaType, rendered)
			// The request must apply the same gate even when the bytes are loaded.
			prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: bundle})
			require.NoError(t, err, "%s %s: prepare", variant, mediaType)
			require.Equal(t, want, strings.Contains(string(prepared.Body), "input_audio"), "%s %s: body = %s", variant,
				mediaType, prepared.Body)
		}
	}
}

func TestProjectRenderedMediaOmitsToolResultAudio(t *testing.T) {
	bundle := audioTestBundle("audio/wav")
	bundle.Messages = nil
	bundle.ToolResults = []modelcontext.ToolResultRef{{
		Name:                "record",
		SourceEventSequence: 2,
		ContentParts:        json.RawMessage(`[{"type":"media_ref","artifact_id":"` + mediaTestAudioID + `"}]`),
	}}
	client := Client{ProviderModelSlug: "google/gemini-test", ModelCapabilities: audioTestCapabilities}
	require.Len(t, client.ProjectRenderedMedia(bundle), 0, "rendered")
}

func TestPrepareOmitsLoadedAudioWithoutDeclaredAudioModality(t *testing.T) {
	client := Client{
		EndpointPath:      testEndpointPath,
		ProviderModelSlug: "byo-model",
		APIVariant:        modelprotocol.APIVariantOpenRouter,
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: audioTestBundle("audio/mpeg")})
	require.NoError(t, err, "prepare")
	require.NotContains(t, string(prepared.Body), "input_audio",
		"audio sent without a declared audio modality: %s", prepared.Body)
}

func TestPrepareKeepsUnloadedAudioAsReference(t *testing.T) {
	bundle := audioTestBundle("audio/flac")
	resolved := bundle.ResolvedMedia[mediaTestAudioID]
	resolved.Data = nil
	bundle.ResolvedMedia[mediaTestAudioID] = resolved
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: bundle})
	require.NoError(t, err, "prepare")
	body := string(prepared.Body)
	require.NotContains(t, body, "input_audio", "unloaded audio was not preserved as a reference")
	require.Contains(t, body, mediaTestPublicID(mediaTestAudioID), "unloaded audio was not preserved as a reference")
}
