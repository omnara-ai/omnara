//go:build integration && servicee2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	httpauth "github.com/omnara-ai/omnara/internal/httpapi/auth"
	"github.com/stretchr/testify/require"
)

func (e *serviceE2EEnvironment) newAPIRequest(
	ctx context.Context,
	method, path string,
	body io.Reader,
) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, e.apiURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Host = e.publicURLHost
	return req, nil
}

func (e *serviceE2EEnvironment) requestJSON(
	t *testing.T,
	ctx context.Context,
	method, path string,
	body any,
	idempotencyKey, token string,
	want int,
) map[string]any {
	t.Helper()
	req := e.newJSONAPIRequest(t, ctx, method, path, body, idempotencyKey)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return doServiceJSONRequest(t, req, want)
}

func (e *serviceE2EEnvironment) requestBrowserJSON(
	t *testing.T,
	ctx context.Context,
	method, path string,
	body any,
	idempotencyKey, sessionToken, csrfToken string,
	want int,
) map[string]any {
	t.Helper()
	req := e.newJSONAPIRequest(t, ctx, method, path, body, idempotencyKey)
	req.Header.Set("Origin", e.publicURL)
	req.Header.Set(httpauth.CSRFHeaderName, csrfToken)
	req.AddCookie(&http.Cookie{Name: httpauth.BrowserSessionCookieName, Value: sessionToken})
	req.AddCookie(&http.Cookie{Name: httpauth.CSRFCookieName, Value: csrfToken})
	return doServiceJSONRequest(t, req, want)
}

func mustJSON(value any) []byte {
	body, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return body
}

func (e *serviceE2EEnvironment) newJSONAPIRequest(
	t *testing.T,
	ctx context.Context,
	method, path string,
	body any,
	idempotencyKey string,
) *http.Request {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(mustJSON(body))
	}
	req, err := e.newAPIRequest(ctx, method, path, reader)
	require.NoError(t, err, "new request")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	return req
}

func doServiceJSONRequest(t *testing.T, req *http.Request, want int) map[string]any {
	t.Helper()
	method, path := req.Method, req.URL.RequestURI()
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err, "%s %s", method, path)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err, "read %s %s response", method, path)
	require.Equal(t, want, resp.StatusCode, "%s %s body=%s", method, path, data)
	var out map[string]any
	require.NoError(t, json.Unmarshal(data, &out), "decode %s %s body=%s", method, path, data)
	return out
}
