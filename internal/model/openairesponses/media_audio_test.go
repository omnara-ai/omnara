package openairesponses

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/stretchr/testify/require"
)

func TestAudioStaysAnArtifactReference(t *testing.T) {
	const artifactID = "019b18be-0000-7000-8000-00000000c0a1"
	bundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{{Sequence: 1, Role: "user", Content: json.RawMessage(`[
			{"type":"media_ref","artifact_id":"` + artifactID + `"}
		]`)}},
		ResolvedMedia: map[string]modelcontext.ResolvedMedia{artifactID: {
			ArtifactID: artifactID,
			Kind:       modelcontext.AttachmentKindAudio,
			MediaType:  "audio/mpeg",
			Filename:   "take.mp3",
			Data:       []byte("audio bytes"),
		}},
	}
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	require.Len(t, client.ProjectRenderedMedia(bundle), 0, "rendered")
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: bundle})
	require.NoError(t, err, "prepare")
	body := string(prepared.Body)
	require.NotContains(t, body, "YXVkaW8gYnl0ZXM=", "audio was not preserved as a reference")
	require.Contains(t, body, mediaTestPublicID(artifactID), "audio was not preserved as a reference")
}
