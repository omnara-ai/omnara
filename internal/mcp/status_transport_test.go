package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/stretchr/testify/require"
)

func registerAgainst(t *testing.T, status int, body string) error {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	_, err := RegisterClient(context.Background(), server.URL+"/register",
		&oauthex.ClientRegistrationMetadata{RedirectURIs: []string{"https://example.com/callback"}}, server.Client())
	require.Error(t, err, "RegisterClient returned no error for status %d", status)
	return err
}

func TestRegisterClientReportsFailureStatus(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "service unavailable", status: http.StatusServiceUnavailable, body: `{"error":"temporarily_unavailable"}`},
		{name: "too many requests", status: http.StatusTooManyRequests, body: ""},
		{name: "forbidden", status: http.StatusForbidden, body: "denied"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := registerAgainst(t, tt.status, tt.body)
			got, ok := HTTPStatus(err)
			require.True(t, ok, "HTTPStatus for error %q", err)
			require.Equal(t, tt.status, got, "HTTPStatus for error %q", err)
		})
	}
}

func TestRegisterClientKeepsTypedRejection(t *testing.T) {
	err := registerAgainst(t, http.StatusBadRequest, `{"error":"invalid_redirect_uri","error_description":"nope"}`)
	var rejected *oauthex.ClientRegistrationError
	require.ErrorAs(t, err, &rejected, "err")
	require.Equal(t, "invalid_redirect_uri", rejected.ErrorCode, "err")
	_, ok := HTTPStatus(err)
	require.False(t, ok, "400 rejection should not carry an HTTP status: %v", err)
}
