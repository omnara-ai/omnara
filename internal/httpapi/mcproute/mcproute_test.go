package mcproute

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPublicURL(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                    string
		publicAPIURL, publicURL string
		want                    string
	}{
		{"the API's own origin", "HTTPS://api.example.com/api/v1", "https://app.example.com", "https://api.example.com/mcp"},
		{"the app's origin when the API has none", "", "http://localhost:8000/", "http://localhost:8000/mcp"},
		{"nothing configured", " ", "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := PublicURL(test.publicAPIURL, test.publicURL)
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
	_, err := PublicURL("api.example.com", "")
	require.ErrorContains(t, err, "invalid public URL")
}
