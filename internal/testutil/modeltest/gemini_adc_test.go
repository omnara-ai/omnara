package modeltest

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

func TestResolveLiveGeminiEndpoint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		baseURL      string
		endpointPath string
		projectID    string
		location     string
		wantBaseURL  string
		wantPath     string
	}{
		{
			name:        "vertex global default when project is set",
			projectID:   "my-gcp-project",
			wantBaseURL: "https://aiplatform.googleapis.com/v1/projects/my-gcp-project/locations/global",
			wantPath:    "/publishers/google/models",
		},
		{
			name:        "vertex regional endpoint",
			projectID:   "my-gcp-project",
			location:    "us-central1",
			wantBaseURL: "https://us-central1-aiplatform.googleapis.com/v1/projects/my-gcp-project/locations/us-central1",
			wantPath:    "/publishers/google/models",
		},
		{
			name:        "explicit generative language base url",
			baseURL:     "https://generativelanguage.googleapis.com/v1beta/",
			projectID:   "my-gcp-project",
			wantBaseURL: "https://generativelanguage.googleapis.com/v1beta",
			wantPath:    "/models",
		},
		{
			name:        "explicit vertex base url defaults publisher path",
			baseURL:     "https://europe-west4-aiplatform.googleapis.com/v1/projects/p/locations/europe-west4",
			wantBaseURL: "https://europe-west4-aiplatform.googleapis.com/v1/projects/p/locations/europe-west4",
			wantPath:    "/publishers/google/models",
		},
		{
			name:        "no project falls back to generative language API",
			wantBaseURL: "https://generativelanguage.googleapis.com/v1beta",
			wantPath:    "/models",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotBase, gotPath := resolveLiveGeminiEndpoint(tc.baseURL, tc.endpointPath, tc.projectID, tc.location)
			require.Equal(t, tc.wantBaseURL, gotBase)
			require.Equal(t, tc.wantPath, gotPath)
		})
	}
}

func TestParseGoogleCredentialsType(t *testing.T) {
	t.Parallel()
	got, err := parseGoogleCredentialsType([]byte(`{"type":"service_account"}`))
	require.NoError(t, err)
	require.Equal(t, google.ServiceAccount, got)

	got, err = parseGoogleCredentialsType([]byte(`{"type":"authorized_user"}`))
	require.NoError(t, err)
	require.Equal(t, google.AuthorizedUser, got)

	_, err = parseGoogleCredentialsType([]byte(`{"type":"unknown_type"}`))
	require.Error(t, err)
}

func TestLiveGeminiADCAuthAppliesBearerAndQuotaProject(t *testing.T) {
	t.Parallel()
	adc := LiveGeminiADC{
		TokenSource:  oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "ya29.test-token"}),
		QuotaProject: "quota-proj",
	}
	req, err := http.NewRequest(http.MethodPost, "https://aiplatform.googleapis.com/v1/test", nil)
	require.NoError(t, err)
	require.NoError(t, adc.Auth().Apply(req))
	require.Equal(t, "Bearer ya29.test-token", req.Header.Get("Authorization"))
	require.Equal(t, "quota-proj", req.Header.Get("X-Goog-User-Project"))
}
