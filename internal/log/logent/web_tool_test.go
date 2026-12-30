package logent

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/webaccess"
	log "github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/require"
)

func TestWebToolOwnsRequestAndPersistenceTraces(t *testing.T) {
	var buf bytes.Buffer
	parentCtx, parent := log.Start(log.WithLogger(t.Context(), testLogger(&buf)), "test.parent")
	ctx := WebToolCall(parentCtx, testID(1), testID(2), testID(3), testID(4), "web_search", "program")
	log.AttachHTTPRequest(ctx, log.HTTPRequestTraceRecord{
		Method: http.MethodPost, Host: "api.exa.ai", Path: "/search", StatusCode: http.StatusOK, Start: time.Now(),
	})
	log.AttachDBQuery(ctx, log.DBQueryTraceRecord{Name: "CompleteTool", Start: time.Now()})
	WebToolResult(ctx, "succeeded", "")
	parent.Done(parentCtx)

	records := logRecords(t, &buf)
	require.Len(t, records, 2)
	require.Equal(t, "web_tool.result", records[0]["event.name"])
	require.Equal(t, records[1]["event.id"], records[0]["parent.event.id"])
	for _, field := range []string{"http.subrequests.count", "db.queries.count"} {
		require.EqualValues(t, 1, records[0][field])
		require.NotContains(t, records[1], field)
	}
}

func TestFetchStatusRetryAndTelemetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Set-Cookie", "state=secret-cookie")
		_, _ = io.WriteString(w, "secret-page")
	}))
	defer srv.Close()
	var buf bytes.Buffer
	ctx := log.WithLogger(t.Context(), slog.New(log.NewJSONHandler(&buf, nil)))
	started := time.Now()
	ctx = WebToolCall(ctx, testID(1), testID(2), testID(3), testID(4), "web_fetch", "model")
	fetcher := webaccess.NewFetcher(webaccess.FetcherOptions{AllowLoopback: true})
	result, err := fetcher.Fetch(ctx, webaccess.FetchRequest{URL: srv.URL + "/secret-path?token=secret-query"})
	WebToolRetrieved(ctx, result.Observation)
	require.NoError(t, err)
	require.Equal(t, "secret-page", result.Content)
	require.EqualValues(t, 2, hits.Load())
	require.NotContains(t, buf.String(), "web_tool.result")
	WebToolResult(ctx, "succeeded", "")
	WebToolResult(ctx, "failed", "malformed")
	require.NotContains(t, buf.String(), "secret")
	require.NotContains(t, buf.String(), srv.URL)
	fields := oneRecord(t, &buf)
	require.Equal(t, "web_tool.result", fields["event.name"])
	require.Equal(t, "retry", fields["web.recovery_method"])
	require.Equal(t, "model", fields["tool_call.caller"])
	require.Equal(t, "web_fetch", fields["tool_call.name"])
	require.Equal(t, "info", fields["level"])
	require.Equal(t, "direct", fields["web.provider"])
	require.Equal(t, float64(len(result.Content)), fields["web.extracted_bytes"])
	require.NotContains(t, fields, "web.failure_stage")
	require.Equal(t, testID(1).String(), fields["org.id"])
	require.Equal(t, testID(2).String(), fields["project.id"])
	require.Equal(t, testID(3).String(), fields["agent.id"])
	require.Equal(t, testID(4).String(), fields["tool_call.id"])
	raw, ok := fields["event.started_at"].(string)
	require.True(t, ok)
	stamp, err := time.Parse(time.RFC3339Nano, raw)
	require.NoError(t, err)
	require.False(t, stamp.Before(started))
	duration, ok := fields["event.duration"].(float64)
	require.True(t, ok)
	require.GreaterOrEqual(t, duration, float64(200*time.Millisecond))
	require.Equal(t, float64(2), fields["web.attempts"])
	require.Equal(t, float64(503), fields["web.retry_status_code"])
	require.Equal(t, webaccess.ErrorCodeFetchFailed, fields["web.retry_reason"])
	require.Equal(t, float64(200), fields["web.status_code"])
}

func TestWebToolResultPreservesRetrievalFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<title>Access denied</title>Private payload")
	}))
	defer srv.Close()
	fetcher := webaccess.NewFetcher(webaccess.FetcherOptions{AllowLoopback: true})
	for _, failure := range []string{"", "tool_result_persistence_failed"} {
		var buf bytes.Buffer
		ctx := log.WithLogger(t.Context(), testLogger(&buf))
		ctx = WebToolCall(ctx, testID(1), testID(2), testID(3), testID(4), "web_fetch", "program")
		result, err := fetcher.Fetch(ctx, webaccess.FetchRequest{URL: srv.URL})
		WebToolRetrieved(ctx, result.Observation)
		require.Error(t, err)
		WebToolResult(ctx, "failed", failure)
		require.NotContains(t, buf.String(), srv.URL)
		require.NotContains(t, buf.String(), "Private payload")
		row := oneRecord(t, &buf)
		require.Equal(t, "program", row["tool_call.caller"])
		require.Equal(t, float64(http.StatusOK), row["web.status_code"])
		require.NotContains(t, row, "web.extracted_bytes")
		if failure == "" {
			require.Equal(t, "info", row["level"])
			require.Equal(t, "extract", row["web.failure_stage"])
			require.Equal(t, webaccess.ErrorCodeFetchDenied, row["web.reason"])
		} else {
			require.Equal(t, "error", row["level"])
			require.Equal(t, "persistence", row["web.failure_stage"])
			require.Equal(t, failure, row["web.reason"])
			require.Equal(t, webaccess.ErrorCodeFetchDenied, row["web.retrieval_reason"])
		}
	}
}
