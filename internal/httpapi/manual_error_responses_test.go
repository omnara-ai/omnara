package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/stretchr/testify/require"
)

func TestDaemonRuntimeUnregisteredResponseIncludesStableCode(t *testing.T) {
	rec := httptest.NewRecorder()
	require.NoError(t, daemonRuntimeUnregisteredResponse().
		VisitSocketMachineDaemonRuntimeResponse(rec), "write daemon runtime response")
	assertManualErrorResponse(t, rec, http.StatusGone, openapi.ErrorCodeDaemonRuntimeUnregistered,
		"daemon runtime is no longer registered for this machine")
}

func TestStreamEventsUnsupportedResponseIncludesStableCode(t *testing.T) {
	rec := httptest.NewRecorder()
	writer := struct{ http.ResponseWriter }{ResponseWriter: rec}
	_, ok := any(writer).(http.Flusher)
	require.False(t, ok, "test response writer unexpectedly implements http.Flusher")
	require.NoError(t, (streamEventsLiveResponse{}).VisitStreamEventsResponse(writer), "write unsupported stream response")
	assertManualErrorResponse(t, rec, http.StatusServiceUnavailable, openapi.ErrorCodeServiceUnavailable,
		"service unavailable: streaming unsupported")
}

func assertManualErrorResponse(
	t *testing.T,
	rec *httptest.ResponseRecorder,
	wantStatus int,
	wantCode openapi.ErrorCode,
	wantMessage string,
) {
	t.Helper()
	var response openapi.Error
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&response), "decode error response")
	require.Equal(t, wantStatus, rec.Code, "error response status body=%+v", response)
	require.Equal(t, wantCode, response.Code, "error response status body=%+v", response)
	require.Equal(t, wantMessage, response.Error, "error response status body=%+v", response)
}
