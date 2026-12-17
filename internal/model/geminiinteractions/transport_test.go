package geminiinteractions

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

func TestRespondStreamsToInteractionsEndpoint(t *testing.T) {
	var (
		gotPath    string
		gotKey     string
		gotAccept  string
		gotBody    []byte
		gotReadErr error
		gotPayload map[string]any
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("X-Goog-Api-Key")
		gotAccept = r.Header.Get("Accept")
		gotBody, gotReadErr = io.ReadAll(r.Body)

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w,
			"event: interaction.created\n"+
				`data: {"event_type":"interaction.created","interaction":{"id":"int_1","model":"gemini-4-hydrogen","status":"in_progress"}}`+"\n\n"+
				"event: step.start\n"+
				`data: {"event_type":"step.start","index":0,"step":{"type":"model_output"}}`+"\n\n"+
				"event: step.delta\n"+
				`data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"pong"}}`+"\n\n"+
				"event: step.stop\n"+
				`data: {"event_type":"step.stop","index":0}`+"\n\n"+
				"event: interaction.completed\n"+
				`data: {"event_type":"interaction.completed","interaction":{"id":"int_1","model":"gemini-4-hydrogen","status":"completed","usage":{"total_input_tokens":5,"total_output_tokens":1,"total_tokens":6}}}`+"\n\n"+
				"event: done\n"+
				"data: [DONE]\n\n",
		)
	}))
	defer server.Close()

	client := Client{
		Auth:              route.HeaderAuth{Header: "x-goog-api-key", Value: "test-key"},
		BaseURL:           server.URL + "/v1beta",
		EndpointPath:      "/interactions",
		ProviderModelSlug: "gemini-4-hydrogen",
		HTTPClient:        server.Client(),
	}

	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{
				{Role: modelprotocol.RoleUser, Sequence: 1, Content: json.RawMessage(`[{"type":"text","text":"ping"}]`)},
			},
		},
	})
	require.NoError(t, err)
	resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: prepared.Body})
	require.NoError(t, err)
	require.NoError(t, gotReadErr)
	require.NoError(t, json.Unmarshal(gotBody, &gotPayload))

	require.Equal(t, "/v1beta/interactions", gotPath)
	require.Equal(t, "test-key", gotKey)
	require.Equal(t, "text/event-stream", gotAccept)
	require.Equal(t, true, gotPayload["stream"])
	require.Equal(t, false, gotPayload["store"])
	require.Equal(t, "gemini-4-hydrogen", gotPayload["model"])
	require.Equal(t, "pong", resp.Text())
}

func TestPrepareRequiresEndpointPath(t *testing.T) {
	client := Client{ProviderModelSlug: "gemini-4-hydrogen"}
	_, err := client.Prepare(context.Background(), model.PrepareInput{})
	require.ErrorContains(t, err, "endpoint path")
}
