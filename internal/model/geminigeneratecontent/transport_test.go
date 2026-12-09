package geminigeneratecontent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/stretchr/testify/require"
)

func TestGeminiEndpointURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		endpoint geminiEndpoint
		want     string
		wantErr  bool
	}{
		{
			name: "default base url and /models path",
			endpoint: geminiEndpoint{
				Path:              "/models",
				ProviderModelSlug: "gemini-2.5-flash",
			},
			want: "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse",
		},
		{
			name: "strips leading models/ prefix from slug",
			endpoint: geminiEndpoint{
				BaseURL:           "https://generativelanguage.googleapis.com/v1beta/",
				Path:              "/models",
				ProviderModelSlug: "models/gemini-3.5-flash",
			},
			want: "https://generativelanguage.googleapis.com/v1beta/models/gemini-3.5-flash:streamGenerateContent?alt=sse",
		},
		{
			name: "supports vertex publisher models path",
			endpoint: geminiEndpoint{
				BaseURL:           "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/us-central1",
				Path:              "/publishers/google/models",
				ProviderModelSlug: "gemini-2.5-pro",
			},
			want: "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/us-central1/publishers/google/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
		},
		{
			name: "supports {model} placeholder",
			endpoint: geminiEndpoint{
				BaseURL:           "https://proxy.example.test/v1beta",
				Path:              "/models/{model}:generateContent",
				ProviderModelSlug: "gemini-2.5-flash",
			},
			want: "https://proxy.example.test/v1beta/models/gemini-2.5-flash:generateContent",
		},
		{
			name: "missing slug fails",
			endpoint: geminiEndpoint{
				Path: "/models",
			},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := tc.endpoint.URL()
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestRespondSendsHeaderAuthAndParsesNonStreamJSONFallback(t *testing.T) {
	t.Parallel()
	var gotPath, gotQuery, gotHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotHeader = r.Header.Get("X-Goog-Api-Key")
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"responseId": "resp_nonstream",
			"modelVersion": "gemini-2.5-flash",
			"candidates": [{
				"content": {"role": "model", "parts": [{"text": "Hello from JSON"}]},
				"finishReason": "STOP"
			}],
			"usageMetadata": {"promptTokenCount": 10, "candidatesTokenCount": 3, "totalTokenCount": 13}
		}`))
	}))
	defer server.Close()

	client := Client{
		Auth:              route.HeaderAuth{Header: "x-goog-api-key", Value: "AIza-secret"},
		BaseURL:           server.URL + "/v1beta",
		EndpointPath:      "/models",
		ProviderModelSlug: "gemini-2.5-flash",
		HTTPClient:        server.Client(),
	}
	resp, err := client.Respond(context.Background(), model.Request{
		ProviderRequest: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	})
	require.NoError(t, err)
	require.Equal(t, "/v1beta/models/gemini-2.5-flash:streamGenerateContent", gotPath)
	require.Equal(t, "alt=sse", gotQuery)
	require.Equal(t, "AIza-secret", gotHeader)
	require.Equal(t, "Hello from JSON", resp.Text())
	require.Equal(t, model.StopReasonEndTurn, resp.StopReason)
}
