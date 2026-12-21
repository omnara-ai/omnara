package httprequest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

	"github.com/omnara-ai/omnara/observability/metrics"
	"github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/require"
)

type failingFlusher struct{ *httptest.ResponseRecorder }

func (failingFlusher) FlushError() error { return io.ErrClosedPipe }

func TestHandlerForwardsStreamFlushErrors(t *testing.T) {
	var logs bytes.Buffer
	var flushErr error
	handler := Handler(Config{Logger: testLogger(&logs)}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		flushErr = http.NewResponseController(w).Flush()
	}))
	handler.ServeHTTP(failingFlusher{httptest.NewRecorder()}, httptest.NewRequest(http.MethodGet, "/stream", nil))
	require.ErrorIs(t, flushErr, io.ErrClosedPipe)
}

func TestHandlerEmitsRoutedRequestEvent(t *testing.T) {
	var logs bytes.Buffer
	mux := http.NewServeMux()
	mux.HandleFunc("GET /orgs/{org}/test", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("short"))
	})
	handler := Handler(Config{Logger: testLogger(&logs)}, mux)

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/orgs/org_123/test?token=secret", nil))

	event := oneLogRecord(t, &logs)
	for key, want := range map[string]any{
		"message":             "http.request",
		"level":               "warn",
		"http.path":           "/orgs/org_123/test",
		"http.route":          "GET /orgs/{org}/test",
		"http.status_code":    float64(http.StatusTeapot),
		"http.response_bytes": float64(len("short")),
	} {
		if event[key] != want {
			t.Fatalf("%s = %v, want %v in %+v", key, event[key], want, event)
		}
	}
	require.NotContains(t, logs.String(), "secret", "query string was logged")
}

type failingWriter struct {
	*httptest.ResponseRecorder
	writeErr error
}

func (w failingWriter) Write(p []byte) (int, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return w.ResponseRecorder.Write(p)
}

func (w failingWriter) FlushError() error { return context.DeadlineExceeded }

func TestHandlerCountsFirstWriteFailureWithoutChangingStatus(t *testing.T) {
	for _, tc := range []struct {
		reason string
		err    error
	}{{"disconnect", syscall.EPIPE}, {"timeout", nil}} {
		t.Run(tc.reason, func(t *testing.T) {
			var logs bytes.Buffer
			var flushErr error
			set := metrics.New()
			mux := http.NewServeMux()
			mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("data"))
				flushErr = http.NewResponseController(w).Flush()
			})
			handler := Handler(Config{
				Logger: testLogger(&logs), Metrics: metrics.NewHTTPRecorder(set, metrics.SubsystemAPI),
			}, mux)
			request := httptest.NewRequest(http.MethodGet, "/items/123", nil)
			handler.ServeHTTP(failingWriter{httptest.NewRecorder(), tc.err}, request)
			require.ErrorIs(t, flushErr, context.DeadlineExceeded)
			event := oneLogRecord(t, &logs)
			require.Equal(t, float64(http.StatusOK), event["http.status_code"])
			require.Equal(t, tc.reason, event["http.response_write_failure"])
			scrape := httptest.NewRecorder()
			set.Handler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, metrics.ScrapePath, nil))
			require.Contains(t, scrape.Body.String(),
				`omnara_api_response_write_failures_total{reason="`+tc.reason+`",route="/items/{id}"} 1`)
			require.Equal(t, 1, strings.Count(scrape.Body.String(), "omnara_api_response_write_failures_total{"))
		})
	}
}

func TestHandlerWritesInternalErrorForPanic(t *testing.T) {
	var logs bytes.Buffer
	handler := Handler(Config{
		Logger: testLogger(&logs),
		WriteInternalError: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"internal"}`))
		},
	}, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}))
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/panic", nil))

	require.Equal(t, http.StatusInternalServerError, response.Code, "response")
	require.Equal(t, `{"error":"internal"}`, response.Body.String(), "response")
	event := oneLogRecord(t, &logs)
	if event["level"] != "error" || event["error.message"] != "http handler panicked: boom" ||
		event["http.status_code"] != float64(http.StatusInternalServerError) {
		t.Fatalf("event = %+v", event)
	}
	stack, _ := event["error.stack"].(string)
	require.NotEmpty(t, stack, "panic stack missing: %+v", event)
}

func TestHandlerDefaultsInternalErrorResponse(t *testing.T) {
	panicking := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })
	handler := Handler(Config{Logger: testLogger(&bytes.Buffer{})}, panicking)
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/panic", nil))

	require.Equal(t, http.StatusInternalServerError, response.Code, "status")
}

func TestHandlerAbortsStartedResponseOnPanic(t *testing.T) {
	var logs bytes.Buffer
	handler := Handler(Config{Logger: testLogger(&logs)}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wideevent.Level(r.Context(), wideevent.DebugLevel)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"partial":`))
		panic("boom")
	}))

	recovered := serveRecovering(handler, httptest.NewRequest(http.MethodPost, "/panic", nil))

	if err, ok := recovered.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
		t.Fatalf("recovered = %v, want %v", recovered, http.ErrAbortHandler)
	}
	event := oneLogRecord(t, &logs)
	if event["level"] != "error" || event["http.response_aborted"] != true ||
		event["http.written_status_code"] != float64(http.StatusCreated) ||
		event["http.status_code"] != float64(http.StatusInternalServerError) {
		t.Fatalf("event = %+v", event)
	}
}

func TestHandlerPropagatesAbortHandler(t *testing.T) {
	var logs bytes.Buffer
	handler := Handler(Config{Logger: testLogger(&logs)}, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))

	recovered := serveRecovering(handler, httptest.NewRequest(http.MethodGet, "/abort", nil))

	if err, ok := recovered.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
		t.Fatalf("recovered = %v, want %v", recovered, http.ErrAbortHandler)
	}
	require.NotContains(t, logs.String(), "http handler panicked", "abort sentinel was logged as a panic")
}

func TestHandlerRecordsMetricsFromTheEventStatus(t *testing.T) {
	set := metrics.New(metrics.WithNamespace("test"))
	requests := metrics.NewAPIRequestRecorder(set)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /orgs/{org}/ok", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /orgs/{org}/guarded", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /canceled", func(_ http.ResponseWriter, request *http.Request) {
		wideevent.Error(request.Context(), context.Canceled)
	})
	mux.HandleFunc("POST /aborted", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		panic("boom")
	})
	mux.HandleFunc("POST /panic", func(http.ResponseWriter, *http.Request) {
		panic("boom")
	})
	guard := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/guarded") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r.WithContext(r.Context()))
	})
	handler := Handler(Config{
		Logger:  testLogger(&bytes.Buffer{}),
		Metrics: metrics.NewHTTPRecorder(set, metrics.SubsystemAPI),
		Mux:     mux,
		StartTimer: func(ctx context.Context, _ *http.Request) (context.Context, *metrics.APIRequestTimer) {
			return ctx, requests.Start(false)
		},
	}, guard)

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/orgs/org_123/ok", nil))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/orgs/org_123/guarded", nil))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/not-routed", nil))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "/canceled", nil))
	serveRecovering(handler, httptest.NewRequest(http.MethodPost, "/aborted", nil))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/panic", nil))

	scrape := httptest.NewRecorder()
	set.Handler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, metrics.ScrapePath, nil))
	body := scrape.Body.String()
	for _, want := range []string{
		`test_api_requests_total{code="200",method="get",route="/orgs/{org}/ok"} 1`,
		`test_api_requests_total{code="401",method="get",route="/orgs/{org}/guarded"} 1`,
		`test_api_requests_total{code="404",method="get",route="unmatched"} 1`,
		`test_api_requests_total{code="200",method="get",route="/canceled"} 1`,
		`test_api_requests_canceled_total{code="200",method="get",route="/canceled"} 1`,
		`test_api_requests_total{code="500",method="post",route="/aborted"} 1`,
		`test_api_request_duration_seconds_count{code="500",method="post",route="/aborted"} 1`,
		`test_api_non_stream_request_duration_seconds_count{kind="http",status_class="2xx"} 2`,
		`test_api_non_stream_request_duration_seconds_count{kind="http",status_class="4xx"} 2`,
		`test_api_non_stream_request_duration_seconds_count{kind="http",status_class="5xx"} 2`,
		`test_api_requests_in_flight 0`,
	} {
		require.Contains(t, body, want, "metrics missing %q:\n%s", want, body)
	}
	require.Equal(t, 1, strings.Count(body, "test_api_requests_canceled_total{"),
		"only the canceled request should count as canceled:\n%s", body)
	require.NotContains(t, body, "org_123", "raw request path leaked into metrics")
	require.NotContains(t, body, "not-routed", "raw request path leaked into metrics")
}

func serveRecovering(handler http.Handler, request *http.Request) (recovered any) {
	defer func() { recovered = recover() }()
	handler.ServeHTTP(httptest.NewRecorder(), request)
	return nil
}

type cancelOnLogHandler struct {
	slog.Handler
	cancel context.CancelFunc
}

func (h cancelOnLogHandler) Handle(ctx context.Context, record slog.Record) error {
	h.cancel()
	return h.Handler.Handle(ctx, record)
}

func TestHandlerCountsOnlyCancellationTheLogRecorded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var logs bytes.Buffer
	set := metrics.New(metrics.WithNamespace("test"))
	handler := Handler(Config{
		Logger:  slog.New(cancelOnLogHandler{Handler: wideevent.NewJSONHandler(&logs, nil), cancel: cancel}),
		Metrics: metrics.NewHTTPRecorder(set, metrics.SubsystemAPI),
	}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "/ok", nil))

	if record := oneLogRecord(t, &logs); record["http.request.cancel_cause"] != nil {
		t.Fatalf("request was canceled before its log was finalized: %v", record)
	}
	scrape := httptest.NewRecorder()
	set.Handler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, metrics.ScrapePath, nil))
	require.NotContains(t, scrape.Body.String(), "test_api_requests_canceled_total{",
		"canceled counter disagrees with the log")
}

func testLogger(output *bytes.Buffer) *slog.Logger {
	return slog.New(wideevent.NewJSONHandler(output, nil))
}

func oneLogRecord(t *testing.T, logs *bytes.Buffer) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	require.Len(t, lines, 1, "log records %s", logs.String())
	var record map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &record), "decode log")
	return record
}
