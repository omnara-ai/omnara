package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestServerHandler(t *testing.T) {
	set := New()
	handler := ServerHandler(set, nil)

	healthReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	healthRec := httptest.NewRecorder()
	handler.ServeHTTP(healthRec, healthReq)
	require.Equal(t, http.StatusOK, healthRec.Code, "health status")
	var health map[string]string
	require.NoError(t, json.Unmarshal(healthRec.Body.Bytes(), &health), "decode health response")
	require.Equal(t, "ok", health["status"], "health status body")
	require.NotEmpty(t, health["started_at"], "expected started_at")

	readyReq := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	readyRec := httptest.NewRecorder()
	handler.ServeHTTP(readyRec, readyReq)
	require.Equal(t, http.StatusOK, readyRec.Code, "ready status")
	var ready map[string]string
	require.NoError(t, json.Unmarshal(readyRec.Body.Bytes(), &ready), "decode ready response")
	require.Equal(t, "ready", ready["status"], "ready status body")

	metricsReq := httptest.NewRequest(http.MethodGet, ScrapePath, nil)
	metricsRec := httptest.NewRecorder()
	handler.ServeHTTP(metricsRec, metricsReq)
	require.Equal(t, http.StatusOK, metricsRec.Code, "metrics status")
	body := metricsRec.Body.String()
	require.NotEmpty(t, body, "expected metrics output")
	require.NotContains(t, body, "omnara_", "metrics server should not record its own HTTP traffic:\n%s", body)
}

func TestServerHandlerReadyzNotReady(t *testing.T) {
	set := New()
	handler := ServerHandler(set, func(context.Context) error {
		return errors.New("database unavailable")
	})

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "ready status")
	var body map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), "decode ready response")
	require.Equal(t, "not_ready", body["status"], "ready status body")
}
