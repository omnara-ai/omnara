package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	nethttpmiddleware "github.com/oapi-codegen/nethttp-middleware"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	httpauth "github.com/omnara-ai/omnara/internal/httpapi/auth"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/httpapi/publicevents"
	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/omnara-ai/omnara/observability/metrics"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

var (
	httpTestOrgID         = testHTTPID(1)
	httpTestProjectID     = testHTTPID(2)
	httpTestAgentID       = testHTTPID(3)
	httpTestTurnID        = testHTTPID(4)
	httpTestModelContext  = testHTTPID(5)
	httpTestToolCallID    = testHTTPID(6)
	httpTestInteractionID = testHTTPID(7)
	httpTestArtifactID    = testHTTPID(8)
	httpTestInputID       = testHTTPID(10)
	httpTestActorID       = testHTTPID(13)
)

func testHTTPID(last byte) uuid.UUID {
	return uuid.UUID{0x01, 0x92, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, last}
}

func testPublicID(t *testing.T, kind publicid.Kind, id uuid.UUID) string {
	t.Helper()
	value, err := publicid.Encode(kind, id)
	require.NoError(t, err, "encode public id")
	return value
}

func mustNewUnitServer(t *testing.T, opts ...Option) *Server {
	t.Helper()
	serverOpts := append(
		[]Option{
			WithAgentEventWakeupSubscriber(noopAgentNotificationSubscriber{}),
			WithAgentToolCallUpdateSubscriber(noopAgentNotificationSubscriber{}),
			WithAgentStreamDeltaSubscriber(noopAgentNotificationSubscriber{}),
		},
		opts...,
	)
	server, err := New(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, serverOpts...)
	require.NoError(t, err, "create http api server")
	t.Cleanup(server.Close)
	return server
}

func TestNewRejectsIncompleteDaemonNotificationConfiguration(t *testing.T) {
	t.Parallel()
	subscriber := noopDaemonWakeupSubscriber{}
	presence := noopDaemonPresenceStore{}
	for _, tc := range []struct {
		name   string
		store  *storage.Store
		option Option
	}{
		{name: "subscriber", store: &storage.Store{}, option: WithDaemonNotifications(nil, presence, uuid.New())},
		{name: "presence", store: &storage.Store{}, option: WithDaemonNotifications(subscriber, nil, uuid.New())},
		{
			name:   "replica id",
			store:  &storage.Store{},
			option: WithDaemonNotifications(subscriber, presence, uuid.Nil),
		},
		{name: "store", option: WithDaemonNotifications(subscriber, presence, uuid.New())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := New(slog.New(slog.NewTextHandler(io.Discard, nil)), tc.store,
				WithAgentEventWakeupSubscriber(noopAgentNotificationSubscriber{}),
				WithAgentToolCallUpdateSubscriber(noopAgentNotificationSubscriber{}),
				WithAgentStreamDeltaSubscriber(noopAgentNotificationSubscriber{}), tc.option)
			require.Error(t, err, "New accepted incomplete daemon notification configuration")
		})
	}
}

func TestAppHandlerServesHealthz(t *testing.T) {
	t.Parallel()
	server := mustNewUnitServer(t)
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()

	server.Handler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, "expected 200")
	require.Equal(t, `{"status":"ok"}`, strings.TrimSpace(rec.Body.String()), "healthz body")
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"), "healthz Cache-Control")
}

func TestAppHandlerHealthzSubpathIsNotFound(t *testing.T) {
	t.Parallel()
	server := mustNewUnitServer(t)
	req := httptest.NewRequest(http.MethodGet, "/healthz/db", nil)
	rec := httptest.NewRecorder()

	server.Handler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusNotFound, rec.Code, "expected 404")
}

func TestAppHandlerRootIsEmpty404WithCSP(t *testing.T) {
	t.Parallel()
	server := mustNewUnitServer(t)
	handler := server.Handler()

	rootReq := httptest.NewRequest(http.MethodGet, "/", nil)
	rootRec := httptest.NewRecorder()
	handler.ServeHTTP(rootRec, rootReq)
	if rootRec.Code != http.StatusNotFound || rootRec.Body.Len() != 0 {
		t.Fatalf("root response status=%d body=%q, want empty 404", rootRec.Code, rootRec.Body.String())
	}
	require.Equal(t, "default-src 'none'; connect-src 'self'", rootRec.Header().Get("Content-Security-Policy"), "root CSP")

	unknownReq := httptest.NewRequest(http.MethodGet, "/does-not-exist", nil)
	unknownRec := httptest.NewRecorder()
	handler.ServeHTTP(unknownRec, unknownReq)
	require.Equal(t, http.StatusNotFound, unknownRec.Code, "unknown route response status")
	require.Contains(t, unknownRec.Body.String(), `"error":"not found"`, "unknown route response status")
}

func apiMetricsBody(set *metrics.Set) string {
	w := httptest.NewRecorder()
	set.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, metrics.ScrapePath, nil))
	return w.Body.String()
}

func requireAPIRequestMetric(t *testing.T, set *metrics.Set, sample string) {
	t.Helper()
	require.Eventually(t, func() bool {
		return strings.Contains(apiMetricsBody(set), "omnara_api_"+sample+"\n")
	}, 2*time.Second, 10*time.Millisecond, "missing sample %s", sample)
}

func TestStreamAttemptsBeforeAuthentication(t *testing.T) {
	t.Parallel()
	set := metrics.New()
	handler := mustNewUnitServer(t, WithAPIRequestRecorder(metrics.NewAPIRequestRecorder(set))).Handler()
	for _, path := range []string{
		"/api/v1/orgs/o/projects/p/agents/a/events/stream",
		"/api/v1/daemon/runtimes/r/socket",
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(method, path, nil))
			require.Equal(t, http.StatusUnauthorized, w.Code)
		}
	}
	body := apiMetricsBody(set)
	require.Contains(t, body, `stream_unopened_total{kind="agent_sse"} 1`)
	require.Contains(t, body, `stream_unopened_total{kind="daemon_websocket"} 1`)
	require.Contains(t, body, `non_stream_request_duration_seconds_count{kind="http",status_class="4xx"} 6`)
}

func TestMetricsEndpointExposesRouteMetricsWithoutAuth(t *testing.T) {
	t.Parallel()
	set := metrics.New()
	server := mustNewUnitServer(t, WithHTTPRecorder(metrics.NewHTTPRecorder(set, metrics.SubsystemAPI)),
		WithAPIRequestRecorder(metrics.NewAPIRequestRecorder(set)))
	handler := server.Handler()
	metricsHandler := metrics.ServerHandler(set, nil)

	orgPath := testPublicID(t, publicid.KindOrganization, httpTestOrgID)
	protectedReq := httptest.NewRequest(http.MethodPost, "/api/v1/orgs/"+orgPath+"/projects", strings.NewReader(`{}`))
	protectedRec := httptest.NewRecorder()
	handler.ServeHTTP(protectedRec, protectedReq)
	require.Equal(t, http.StatusUnauthorized, protectedRec.Code, "protected status")
	mcpRec := httptest.NewRecorder()
	handler.ServeHTTP(mcpRec, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	require.Equal(t, http.StatusUnauthorized, mcpRec.Code)

	metricsReq := httptest.NewRequest(http.MethodGet, metrics.ScrapePath, nil)
	metricsRec := httptest.NewRecorder()
	metricsHandler.ServeHTTP(metricsRec, metricsReq)
	require.Equal(t, http.StatusOK, metricsRec.Code, "metrics status body=%s", metricsRec.Body.String())
	body := metricsRec.Body.String()
	for _, want := range []string{
		`go_goroutines`,
		`omnara_api_requests_total`,
		`code="401"`,
		`route="/api/v1/orgs/{orgID}/projects"`,
		`omnara_api_request_duration_seconds_bucket`,
		`omnara_api_non_stream_request_duration_seconds_count{kind="http",status_class="4xx"} 1`,
		`omnara_api_non_stream_request_duration_seconds_count{kind="mcp",status_class="4xx"} 1`,
		`omnara_api_non_stream_request_duration_seconds_count{kind="mcp",status_class="2xx"} 0`,
	} {
		require.Contains(t, body, want, "metrics output missing %q:\n%s", want, body)
	}
	require.NotContains(t, body, `route="`+metrics.ScrapePath+`"`,
		"metrics endpoint should not count its own scrape:\n%s", body)
}

func TestWebConfigRoute(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		opts           []Option
		wantBillingURL string
		wantAPIURL     string
		wantPublicURL  string
		wantDocker     bool
	}{
		{
			name: "public config set",
			opts: []Option{
				WithBillingURL("https://billing.omnara.test/credits/"),
				WithPublicAPIURL("https://api.omnara.test/v1/"),
				WithPublicURL("https://dashboard.omnara.test/"),
				WithDockerPoolsEnabled(),
			},
			wantBillingURL: "https://billing.omnara.test/credits",
			wantAPIURL:     "https://api.omnara.test/v1",
			wantPublicURL:  "https://dashboard.omnara.test",
			wantDocker:     true,
		},
		{name: "unset values omitted"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := mustNewUnitServer(t, tt.opts...)
			rec := httptest.NewRecorder()
			target := webConfigPath
			if tt.wantPublicURL != "" {
				target = tt.wantPublicURL + webConfigPath
			}
			server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
			require.Equal(t, http.StatusOK, rec.Code, "web config status")
			var body map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), "decode web config")
			for key, want := range map[string]string{
				"billing_url": tt.wantBillingURL,
				"api_url":     tt.wantAPIURL,
				"public_url":  tt.wantPublicURL,
			} {
				got, ok := body[key]
				if want == "" {
					require.False(t, ok, "web config includes %s when unset: %v", key, body)
					continue
				}
				if got != want {
					t.Fatalf("%s = %v, want %q", key, got, want)
				}
			}
			if got, ok := body["docker_pools_enabled"]; ok != tt.wantDocker || (ok && got != true) {
				t.Fatalf("docker_pools_enabled = %v (present %t), want %t", got, ok, tt.wantDocker)
			}
		})
	}
}

func TestAuthProtectsOpenAPIRoutes(t *testing.T) {
	t.Parallel()
	server := mustNewUnitServer(t)
	handler := server.Handler()

	orgPath := testPublicID(t, publicid.KindOrganization, httpTestOrgID)
	protectedReq := httptest.NewRequest(http.MethodGet, "/api/v1/orgs/"+orgPath, nil)
	protectedRec := httptest.NewRecorder()
	handler.ServeHTTP(protectedRec, protectedReq)
	require.Equal(t, http.StatusUnauthorized, protectedRec.Code, "v1 status")
}

func TestAuthProtectsLogoutRoute(t *testing.T) {
	t.Parallel()
	server := mustNewUnitServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()

	server.Handler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code, "logout status")
}

func TestWithTrustedProxyCIDRsLogsInvalidCIDR(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))

	server, err := New(log, nil, WithAgentEventWakeupSubscriber(noopAgentNotificationSubscriber{}),
		WithAgentToolCallUpdateSubscriber(noopAgentNotificationSubscriber{}),
		WithAgentStreamDeltaSubscriber(noopAgentNotificationSubscriber{}),
		WithTrustedProxyCIDRs([]string{"10.0.0.0/24", "not-a-cidr"}))
	require.NoError(t, err, "create server")
	require.Equal(t, 1, len(server.trustedProxyNets), "trusted proxy CIDRs")
	got := buf.String()
	require.Contains(t, got, "ignoring invalid trusted proxy CIDR", "log output")
	require.Contains(t, got, "not-a-cidr", "log output")
}

func newRequestEventCapture() (*bytes.Buffer, *slog.Logger) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
			switch attr.Key {
			case slog.TimeKey:
				return slog.Attr{}
			case slog.LevelKey:
				if level, ok := attr.Value.Any().(slog.Level); ok {
					attr.Value = slog.StringValue(strings.ToLower(level.String()))
				}
			case slog.MessageKey:
				attr.Key = "message"
			}
			return attr
		},
	}))
	return &buf, log
}

func decodeRequestEvent(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	var event map[string]any
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &event), "decode request event %s", buf.String())
	return event
}

func requestQueryDetail(t *testing.T, event map[string]any, index int) map[string]any {
	t.Helper()
	raw, ok := event["db.queries.details"].(string)
	require.True(t, ok, "expected db.queries.details to be a JSON string")
	var queries []map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &queries))
	require.Greater(t, len(queries), index)
	return queries[index]
}

func TestRequestLogEmitsWideHTTPEvent(t *testing.T) {
	buf, log := newRequestEventCapture()
	handler := requestEvents(log, nil, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logent.Org(r.Context(), identitystore.OrgRecord{ID: httpTestOrgID})
		w.WriteHeader(http.StatusTeapot)
		if _, err := w.Write([]byte("teapot")); err != nil {
			t.Errorf("write response: %v", err)
			return
		}
	}))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/test?ignored=true", nil)
	req.Header.Set("User-Agent", "request-log-test")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusTeapot, rec.Code, "status")
	event := decodeRequestEvent(t, buf)
	for key, want := range map[string]any{
		"level":               "warn",
		"message":             "http.request",
		"event.name":          "http.request",
		"http.method":         http.MethodPost,
		"http.path":           "/api/v1/test",
		"http.user_agent":     "request-log-test",
		"http.status_code":    float64(http.StatusTeapot),
		"http.response_bytes": float64(len("teapot")),
		"org.id":              httpTestOrgID.String(),
	} {
		if got := event[key]; got != want {
			t.Fatalf("%s=%v want=%v in event %+v", key, got, want, event)
		}
	}
	if event["event.id"] == "" {
		t.Fatalf("event.id missing in event %+v", event)
	}
	_, ok := event["event.duration"]
	require.True(t, ok, "event.duration missing in event %+v", event)
}

func TestRequestLogAttachesHandlerErrorOnErrorResponse(t *testing.T) {
	buf, log := newRequestEventCapture()
	handlerErr := apierror.ProjectScoped(context.Canceled)
	handler := requestEvents(log, nil, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, r, handlerErr)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusInternalServerError, rec.Code, "status")
	event := decodeRequestEvent(t, buf)
	for key, want := range map[string]any{
		"level":            "error",
		"error.message":    context.Canceled.Error() + "\n" + handlerErr.Error(),
		"http.status_code": float64(http.StatusInternalServerError),
	} {
		if got := event[key]; got != want {
			t.Fatalf("%s=%v want=%v in event %+v", key, got, want, event)
		}
	}
}

func TestRequestLogKeepsClientErrorMessage(t *testing.T) {
	buf, log := newRequestEventCapture()
	handlerErr := apierror.FromCode(openapi.ErrorCodeNotFound, "agent not found").WithCause(errors.New("lookup detail"))
	handler := requestEvents(log, nil, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, r, handlerErr)
	}))

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/test", nil))

	event := decodeRequestEvent(t, buf)
	if got := event["error.message"]; got != handlerErr.Error() {
		t.Fatalf("error.message=%v want=%v in event %+v", got, handlerErr.Error(), event)
	}
}

func TestRequestLogClassifiesCanceledHandlerError(t *testing.T) {
	buf, log := newRequestEventCapture()
	set := metrics.New()
	handlerErr := apierror.FromCode(openapi.ErrorCodeServiceUnavailable,
		"mapped dependency failure").WithCause(context.Canceled)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/test", func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, r, handlerErr)
	})
	handler := requestEvents(log, metrics.NewHTTPRecorder(set, metrics.SubsystemAPI), mux)(mux)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "status")
	var body openapi.Error
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response body: %v\n%s", err, rec.Body.String())
	}
	require.Equal(t, openapi.ErrorCodeServiceUnavailable, body.Code, "response code")
	event := decodeRequestEvent(t, buf)
	for key, want := range map[string]any{
		"level":                      "info",
		"http.status_code":           float64(http.StatusServiceUnavailable),
		"http.response_bytes":        float64(rec.Body.Len()),
		"http.request.cancel_cause":  context.Canceled.Error(),
		"http.request.cancel_source": "request_context",
	} {
		if got := event[key]; got != want {
			t.Fatalf("%s=%v want=%v in event %+v", key, got, want, event)
		}
	}
	_, ok := event["error.message"]
	require.False(t, ok, "canceled request has error.message in event %+v", event)
	metricsRec := httptest.NewRecorder()
	set.Handler().ServeHTTP(metricsRec, httptest.NewRequest(http.MethodGet, metrics.ScrapePath, nil))
	metricsBody := metricsRec.Body.String()
	for _, want := range []string{
		`omnara_api_requests_total{code="503",method="get",route="/api/v1/test"} 1`,
		`omnara_api_request_duration_seconds_count{code="503",method="get",route="/api/v1/test"} 1`,
		`omnara_api_requests_canceled_total{code="503",method="get",route="/api/v1/test"} 1`,
	} {
		require.Contains(t, metricsBody, want, "metrics output missing %q:\n%s", want, metricsBody)
	}
}

func TestRequestLogPreservesHandlerErrorWhenRequestIsCanceled(t *testing.T) {
	buf, log := newRequestEventCapture()
	handlerErr := apierror.FromCode(openapi.ErrorCodeServiceUnavailable,
		"mapped dependency failure").WithCause(errors.New("query agent row: connection refused"))
	handler := requestEvents(log, nil, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logpkg.Error(r.Context(), context.Canceled)
		writeAPIError(w, r, handlerErr)
	}))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "status")
	event := decodeRequestEvent(t, buf)
	for key, want := range map[string]any{
		"level":                      "error",
		"error.message":              errors.Join(context.Canceled, errors.Unwrap(handlerErr), handlerErr).Error(),
		"http.status_code":           float64(http.StatusServiceUnavailable),
		"http.request.cancel_cause":  context.Canceled.Error(),
		"http.request.cancel_source": "request_context",
	} {
		if got := event[key]; got != want {
			t.Fatalf("%s=%v want=%v in event %+v", key, got, want, event)
		}
	}
}

func TestRequestLogPreservesHandlerPanicWhenRequestIsCanceled(t *testing.T) {
	buf, log := newRequestEventCapture()
	handler := requestEvents(log, nil, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		logpkg.Error(r.Context(), context.Canceled)
		panic("boom")
	}))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusInternalServerError, rec.Code, "status")
	event := decodeRequestEvent(t, buf)
	for key, want := range map[string]any{
		"level":                      "error",
		"error.message":              "context canceled\nhttp handler panicked: boom",
		"http.status_code":           float64(http.StatusInternalServerError),
		"http.request.cancel_cause":  context.Canceled.Error(),
		"http.request.cancel_source": "request_context",
	} {
		if got := event[key]; got != want {
			t.Fatalf("%s=%v want=%v in event %+v", key, got, want, event)
		}
	}
	stack, _ := event["error.stack"].(string)
	require.Contains(t, stack, "TestRequestLogPreservesHandlerPanicWhenRequestIsCanceled",
		"error.stack missing panic origin in event %+v", event)
}

func TestRequestLogClassifiesCanceledAuthenticationError(t *testing.T) {
	buf, log := newRequestEventCapture()
	handler := requestEvents(log, nil, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logent.AuthFailedError(r.Context(), logent.AuthSchemeBearer, logent.TokenKindPersonalAccess,
			logent.AuthResultUnavailable, context.Canceled)
		apierror.Write(w, openapi.ErrorCodeAuthenticationUnavailable)
	}))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "status")
	event := decodeRequestEvent(t, buf)
	for key, want := range map[string]any{
		"level":                      "info",
		"auth.result":                string(logent.AuthResultUnavailable),
		"http.status_code":           float64(http.StatusServiceUnavailable),
		"http.request.cancel_cause":  context.Canceled.Error(),
		"http.request.cancel_source": "request_context",
	} {
		if got := event[key]; got != want {
			t.Fatalf("%s=%v want=%v in event %+v", key, got, want, event)
		}
	}
	_, ok := event["error.message"]
	require.False(t, ok, "canceled request has error.message in event %+v", event)
}

func TestRequestLogAttachesRequestErrorOnBadRequest(t *testing.T) {
	requestErr := errors.New("request body must contain a single JSON value")
	tests := []struct {
		name  string
		serve http.HandlerFunc
	}{
		{"strict request error", func(w http.ResponseWriter, r *http.Request) {
			openAPIRequestErrorHandler(w, r, requestErr)
		}},
		{"route binding error", func(w http.ResponseWriter, r *http.Request) {
			openAPIErrorHandler(w, r, requestErr)
		}},
		{"validation error", func(w http.ResponseWriter, r *http.Request) {
			handle := openAPIValidationErrorHandler(routeHints{}, "")
			handle(r.Context(), requestErr, w, r, nethttpmiddleware.ErrorHandlerOpts{StatusCode: http.StatusBadRequest})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf, log := newRequestEventCapture()
			handler := requestEvents(log, nil, nil)(tt.serve)

			req := httptest.NewRequest(http.MethodPost, "/api/v1/test", nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code, "status")
			event := decodeRequestEvent(t, buf)
			for key, want := range map[string]any{
				"level":            "warn",
				"error.message":    requestErr.Error(),
				"http.status_code": float64(http.StatusBadRequest),
			} {
				if got := event[key]; got != want {
					t.Fatalf("%s=%v want=%v in event %+v", key, got, want, event)
				}
			}
		})
	}
}

func TestRequestLogRecoversHandlerPanic(t *testing.T) {
	buf, log := newRequestEventCapture()
	handler := requestEvents(log, nil, nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusInternalServerError, rec.Code, "status")
	var body openapi.Error
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response body: %v\n%s", err, rec.Body.String())
	}
	require.Equal(t, openapi.ErrorCodeInternalError, body.Code, "response code")
	event := decodeRequestEvent(t, buf)
	for key, want := range map[string]any{
		"level":            "error",
		"error.message":    "http handler panicked: boom",
		"http.status_code": float64(http.StatusInternalServerError),
	} {
		if got := event[key]; got != want {
			t.Fatalf("%s=%v want=%v in event %+v", key, got, want, event)
		}
	}
	stack, _ := event["error.stack"].(string)
	require.Contains(t, stack, "TestRequestLogRecoversHandlerPanic",
		"error.stack missing panic origin in event %+v", event)
}

func TestRequestLogAbortsPartialResponseOnHandlerPanic(t *testing.T) {
	buf, log := newRequestEventCapture()
	handler := requestEvents(log, nil, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write([]byte("partial")); err != nil {
			t.Errorf("write response: %v", err)
			return
		}
		panic("boom")
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	rec := httptest.NewRecorder()
	recovered := func() (recovered any) {
		defer func() { recovered = recover() }()
		handler.ServeHTTP(rec, req)
		return nil
	}()

	if err, ok := recovered.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
		t.Fatalf("recovered=%v want=%v", recovered, http.ErrAbortHandler)
	}
	event := decodeRequestEvent(t, buf)
	for key, want := range map[string]any{
		"level":                    "error",
		"error.message":            "http handler panicked: boom",
		"http.status_code":         float64(http.StatusInternalServerError),
		"http.written_status_code": float64(http.StatusOK),
		"http.response_aborted":    true,
	} {
		if got := event[key]; got != want {
			t.Fatalf("%s=%v want=%v in event %+v", key, got, want, event)
		}
	}
	stack, _ := event["error.stack"].(string)
	require.Contains(t, stack, "TestRequestLogAbortsPartialResponseOnHandlerPanic",
		"error.stack missing panic origin in event %+v", event)
}

func TestAgentInteractionResponseOmitsInternalPermissionAuthority(t *testing.T) {
	authorization, err := toolpermission.NewAuthorization("set_interaction_handler",
		json.RawMessage(`{"destination":null}`))
	require.NoError(t, err, "build permission authorization")
	mode, ok := toolpermission.FindMode(toolpermission.CommonModeDescriptors(), toolpermission.ModeAlwaysAsk)
	require.True(t, ok, "always_ask permission mode missing")
	value, err := toolpermission.NewAllowDenyForm("Permission requested for set_interaction_handler",
		[]interactionform.ContextItem{{Label: "Destination", Value: "Omnara dashboard"}})
	require.NoError(t, err, "build permission interaction form")
	permissionRequest, err := toolpermission.NewRequest(mode,
		toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk), authorization, value)
	require.NoError(t, err, "build permission request")
	requestJSON, err := json.Marshal(permissionRequest)
	require.NoError(t, err, "marshal permission request")
	record := executionstore.AgentInteractionRecord{
		ID:                 httpTestInteractionID,
		ProjectID:          httpTestProjectID,
		AgentID:            httpTestAgentID,
		TurnID:             httpTestTurnID,
		ModelCallContextID: httpTestModelContext,
		ToolCallID:         httpTestToolCallID,
		InteractionKind:    "permission",
		State:              executionstore.AgentInteractionStateOpen,
		Request:            requestJSON,
		Resolution:         json.RawMessage(`{}`),
		CreatedAt:          time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC),
	}
	response, err := agentInteractionResponseFromRecord(httpTestOrgID, record)
	require.NoError(t, err, "project response")
	body, err := json.Marshal(response)
	require.NoError(t, err, "marshal response")
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(body, &decoded), "decode response")
	for _, field := range []string{"turn_id", "model_call_context_id"} {
		_, ok := decoded[field]
		require.False(t, ok, "public response leaked %s: %s", field, string(body))
	}
	request, ok := decoded["request"].(map[string]any)
	if !ok {
		t.Fatalf("request shape = %#v", decoded["request"])
	}
	_, exposed := request["authorization"]
	require.False(t, exposed, "public response exposed internal authorization: %+v", request)
	if request["title"] != "Permission requested for set_interaction_handler" {
		t.Fatalf("public response lost interaction form title: %+v", request)
	}
	if decoded["tool_name"] != "set_interaction_handler" {
		t.Fatalf("public response lost permission tool name: %+v", decoded)
	}
	if toolCallID, ok := decoded["tool_call_id"].(string); !ok || !strings.HasPrefix(toolCallID, "tcl_") {
		t.Fatalf("public response lost tool call id: %+v", decoded)
	}
	questions, ok := request["questions"].([]any)
	require.True(t, ok, "public response lost permission question: %+v", request)
	require.Len(t, questions, 1, "public response lost permission question: %+v", request)
}

func TestPublicEventResponseExposesModelCallContextOnlyForModelOutput(t *testing.T) {
	now := time.Date(2026, 5, 8, 12, 30, 0, 0, time.UTC)
	modelOutput, err := publicevents.EventFromReadRecord(executionstore.AgentEventReadRecord{
		ID:                 testHTTPID(21),
		OrgID:              httpTestOrgID,
		ProjectID:          httpTestProjectID,
		AgentID:            httpTestAgentID,
		RootAgentID:        httpTestAgentID,
		TurnID:             httpTestTurnID,
		TurnSequence:       1,
		Sequence:           9,
		EventKind:          string(events.KindModelOutput),
		ModelCallContextID: httpTestModelContext,
		ModelStopReason:    model.StopReasonEndTurn,
		ContentBlocks:      json.RawMessage(`[]`),
		ModelUsage: modelenvelope.Usage{
			InputTokens:         modelenvelope.Reported(12),
			UncachedInputTokens: modelenvelope.Reported(2),
			CacheReadTokens:     modelenvelope.Reported(10),
			OutputTokens:        modelenvelope.Reported(3),
		},
		ProviderMetadata: modelenvelope.ProviderMetadata{
			OpenRouter: modelenvelope.OpenRouterMetadata{Provider: "Moonshot AI"},
		},
		CreatedAt: now,
	})
	require.NoError(t, err, "model output event response")
	modelOutputEvent, err := modelOutput.AsModelOutputEvent()
	require.NoError(t, err, "decode model output event")
	wantModelContextID := testPublicID(t, publicid.KindModelCallContext, httpTestModelContext)
	require.Equal(t, wantModelContextID, modelOutputEvent.ModelCallContextId, "model_call_context_id")
	require.NotNil(t, modelOutputEvent.Usage, "model output usage")
	require.Equal(t, 12, *modelOutputEvent.Usage.InputTokensTotal, "model output usage")
	require.Equal(t, 10, *modelOutputEvent.Usage.CacheReadInputTokens, "model output usage")
	require.Equal(t, 3, *modelOutputEvent.Usage.OutputTokensTotal, "model output usage")
	require.Equal(t, `{"openrouter":{"provider":"Moonshot AI"}}`, string(modelOutputEvent.ProviderMetadata),
		"model output provider metadata = %s", modelOutputEvent.ProviderMetadata)
	withoutEvidence, err := publicevents.EventFromReadRecord(executionstore.AgentEventReadRecord{
		ID:                 testHTTPID(23),
		OrgID:              httpTestOrgID,
		ProjectID:          httpTestProjectID,
		AgentID:            httpTestAgentID,
		RootAgentID:        httpTestAgentID,
		TurnID:             httpTestTurnID,
		TurnSequence:       1,
		Sequence:           11,
		EventKind:          string(events.KindModelOutput),
		ModelCallContextID: httpTestModelContext,
		ModelStopReason:    model.StopReasonEndTurn,
		ContentBlocks:      json.RawMessage(`[]`),
		CreatedAt:          now,
	})
	require.NoError(t, err, "model output event response without evidence")
	assertNoJSONField(t, withoutEvidence, "usage")
	assertNoJSONField(t, withoutEvidence, "provider_metadata")

	agentInput, err := publicevents.EventFromReadRecord(executionstore.AgentEventReadRecord{
		ID:                 testHTTPID(22),
		OrgID:              httpTestOrgID,
		ProjectID:          httpTestProjectID,
		AgentID:            httpTestAgentID,
		RootAgentID:        httpTestAgentID,
		TurnID:             httpTestTurnID,
		TurnSequence:       1,
		Sequence:           10,
		EventKind:          string(events.KindAgentInput),
		InputKind:          "content",
		ActorID:            httpTestActorID,
		AgentInputID:       httpTestInputID,
		ModelCallContextID: httpTestModelContext,
		ContentBlocks:      json.RawMessage(`[]`),
		CreatedAt:          now,
	})
	require.NoError(t, err, "agent input event response")
	assertNoJSONField(t, agentInput, "model_call_context_id")
}

func TestPublicModelOutputEventAcceptsEveryDurableStopReason(t *testing.T) {
	reasons := []model.StopReason{
		model.StopReasonEndTurn,
		model.StopReasonToolUse,
		model.StopReasonMaxTokens,
		model.StopReasonRefusal,
		model.StopReasonContentFilter,
		model.StopReasonError,
	}
	for _, reason := range reasons {
		t.Run(string(reason), func(t *testing.T) {
			response, err := publicevents.EventFromReadRecord(executionstore.AgentEventReadRecord{
				ID:                 testHTTPID(26),
				OrgID:              httpTestOrgID,
				ProjectID:          httpTestProjectID,
				AgentID:            httpTestAgentID,
				RootAgentID:        httpTestAgentID,
				TurnID:             httpTestTurnID,
				TurnSequence:       1,
				Sequence:           11,
				EventKind:          string(events.KindModelOutput),
				ModelCallContextID: httpTestModelContext,
				ModelStopReason:    reason,
				ContentBlocks:      json.RawMessage(`[{"type":"text","text":"durable output"}]`),
				CreatedAt:          time.Date(2026, 5, 8, 13, 0, 0, 0, time.UTC),
			})
			require.NoError(t, err, "project %s model output", reason)
			output, err := response.AsModelOutputEvent()
			require.NoError(t, err, "decode %s model output", reason)
			require.Equal(t, string(reason), string(output.StopReason), "stop reason = %q, want %q", output.StopReason, reason)
		})
	}
}

func TestPublicResourceResponsesHideInternalExecutionAuthority(t *testing.T) {
	now := time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC)
	size := int64(42)
	agentResponse, err := publicAgentResponseFromRecord(executionstore.AgentRecord{
		ID:             httpTestAgentID,
		OrgID:          httpTestOrgID,
		ProjectID:      httpTestProjectID,
		State:          "active",
		IdempotencyKey: "idem_internal",
		CreatedAt:      now,
		UpdatedAt:      now,
	})
	require.NoError(t, err, "agent response")
	artifactResponse, err := publicArtifactResponseFromRecord(httpTestOrgID, artifactstore.ArtifactRecord{
		ID:             httpTestArtifactID,
		ProjectID:      httpTestProjectID,
		AgentID:        httpTestAgentID,
		ContentType:    "text/plain",
		Filename:       "log.txt",
		Digest:         "sha256:test",
		SizeBytes:      &size,
		IdempotencyKey: "idem_internal",
		CreatedAt:      now,
	})
	require.NoError(t, err, "artifact response")
	inputResponse, err := publicAgentInputResponseFromRecord(executionstore.AgentInputRecord{
		ID:                  httpTestInputID,
		ProjectID:           httpTestProjectID,
		AgentID:             httpTestAgentID,
		State:               "received",
		ActorID:             httpTestActorID,
		InputKind:           "content",
		InputIdempotencyKey: "public-input-key",
		QueuedAt:            now,
		Metadata:            json.RawMessage(`{"visible":true,"source_event_id":"evt_internal","operation_key":"op_internal"}`),
	})
	require.NoError(t, err, "agent input response")
	require.NotNil(t, inputResponse.InputIdempotencyKey, "agent input idempotency key")
	require.Equal(t, "public-input-key", *inputResponse.InputIdempotencyKey, "agent input idempotency key")
	nonContentInputResponse, err := publicAgentInputResponseFromRecord(executionstore.AgentInputRecord{
		ID:                  testHTTPID(27),
		ProjectID:           httpTestProjectID,
		AgentID:             httpTestAgentID,
		State:               "received",
		InputKind:           "control",
		InputIdempotencyKey: "non-content-key",
		QueuedAt:            now,
	})
	require.NoError(t, err, "non-content agent input response")
	require.Nil(t, nonContentInputResponse.InputIdempotencyKey, "non-content agent input idempotency key")
	eventResponses, err := publicevents.EventsFromReadRecords([]executionstore.AgentEventReadRecord{
		{
			ID:            testHTTPID(16),
			OrgID:         httpTestOrgID,
			ProjectID:     httpTestProjectID,
			AgentID:       httpTestAgentID,
			RootAgentID:   httpTestAgentID,
			TurnID:        httpTestTurnID,
			TurnSequence:  1,
			Sequence:      4,
			EventKind:     string(events.KindToolResult),
			ToolCallID:    httpTestToolCallID,
			ToolOutcome:   executionstore.ToolResultOutcomeSucceeded,
			ContentBlocks: json.RawMessage(`[{"type":"text","text":"ok"}]`),
			CreatedAt:     now,
		},
		{
			ID:            testHTTPID(17),
			OrgID:         httpTestOrgID,
			ProjectID:     httpTestProjectID,
			AgentID:       httpTestAgentID,
			RootAgentID:   httpTestAgentID,
			TurnID:        httpTestTurnID,
			TurnSequence:  1,
			Sequence:      5,
			EventKind:     string(events.KindAgentInput),
			InputKind:     "content",
			ActorID:       httpTestActorID,
			AgentInputID:  httpTestInputID,
			ContentBlocks: json.RawMessage(`[{"type":"text","text":"input"}]`),
			CreatedAt:     now,
		},
		{
			ID:                  testHTTPID(18),
			OrgID:               httpTestOrgID,
			ProjectID:           httpTestProjectID,
			AgentID:             httpTestAgentID,
			RootAgentID:         httpTestAgentID,
			TurnID:              httpTestTurnID,
			TurnSequence:        1,
			Sequence:            6,
			EventKind:           string(events.KindAgentInput),
			InputKind:           "control",
			InputIdempotencyKey: "non-content-key",
			ControlType:         "cancel_current",
			ActorID:             httpTestActorID,
			AgentInputID:        testHTTPID(23),
			ContentBlocks:       json.RawMessage(`[]`),
			CreatedAt:           now,
		},
		{
			ID:                 testHTTPID(19),
			OrgID:              httpTestOrgID,
			ProjectID:          httpTestProjectID,
			AgentID:            httpTestAgentID,
			RootAgentID:        httpTestAgentID,
			TurnID:             httpTestTurnID,
			TurnSequence:       1,
			Sequence:           7,
			EventKind:          string(events.KindModelOutput),
			ModelCallContextID: httpTestModelContext,
			ModelStopReason:    model.StopReasonEndTurn,
			ContentBlocks:      json.RawMessage(`[{"type":"text","text":"output"}]`),
			CreatedAt:          now,
		},
		{
			ID:                  testHTTPID(24),
			OrgID:               httpTestOrgID,
			ProjectID:           httpTestProjectID,
			AgentID:             httpTestAgentID,
			RootAgentID:         httpTestAgentID,
			TurnID:              httpTestTurnID,
			TurnSequence:        1,
			Sequence:            8,
			EventKind:           string(events.KindAgentInput),
			InputKind:           "interaction_response",
			ActorID:             httpTestActorID,
			AgentInputID:        testHTTPID(25),
			TargetInteractionID: httpTestInteractionID,
			ContentBlocks:       json.RawMessage(`[]`),
			CreatedAt:           now,
		},
	})
	require.NoError(t, err, "event responses")
	toolResultEvent, err := eventResponses[0].AsToolResultEvent()
	require.NoError(t, err, "decode tool result event")
	require.Equal(t, openapi.ToolCallOutcomeSucceeded, toolResultEvent.Outcome, "tool result event outcome")
	controlEvent, err := eventResponses[2].AsAgentInputEvent()
	require.NoError(t, err, "decode control event")
	require.Nil(t, controlEvent.InputIdempotencyKey, "control event idempotency key")
	interactionResponseEvent, err := eventResponses[4].AsAgentInputEvent()
	require.NoError(t, err, "decode interaction response event")
	wantInteractionID := testPublicID(t, publicid.KindAgentInteraction, httpTestInteractionID)
	require.NotNil(t, interactionResponseEvent.InteractionId, "interaction_id")
	require.Equal(t, wantInteractionID, *interactionResponseEvent.InteractionId, "interaction_id")
	for _, eventResponse := range eventResponses {
		kind, err := eventResponse.Discriminator()
		require.NoError(t, err, "decode event discriminator")
		if kind != string(events.KindAgentInput) {
			continue
		}
		assertNoJSONField(t, eventResponse, "payload")
	}
	responses := []any{agentResponse, artifactResponse, inputResponse, eventResponses}

	for _, response := range responses {
		body, err := json.Marshal(response)
		require.NoError(t, err, "marshal response")
		assertPublicJSONDoesNotContain(t, body, `"idempotency_key"`, "operation_fingerprint", "operation_key",
			"previous_backlog_position", "provider_call_id", "provider_metadata", "provider_operation_id",
			"provider_response_id", "producer_runtime_generation", "producer_runtime_lock_id", "storage_provider",
			"storage_key", "storage_handle", "runtime_lock_id", "machine_connection_id", "lease_id",
			"connector_installation_id", "source_event_id", "process_id", "new_backlog_position", "mctx_internal",
			"mcn_internal", "postgres://artifact_blobs", "pop_internal", "ddp_nested", "lse_nested", "op_internal",
			"resp_internal", "tcl_internal")
		if bytes.Contains(body, []byte(`"structured_data"`)) &&
			(!bytes.Contains(body, []byte(`"raw":"user raw value"`)) ||
				!bytes.Contains(body, []byte(`"raw":"payload raw value"`))) {
			t.Fatalf("public projection must preserve legitimate raw content fields: %s", string(body))
		}
	}
}

func TestPublicContentBlocksRewritesArtifactReferenceIDs(t *testing.T) {
	publicArtifactID := testPublicID(t, publicid.KindArtifact, httpTestArtifactID)
	blocks, err := publicevents.ToolResultContentBlocks(json.RawMessage(
		`[{"type":"media_ref","artifact_id":"` + httpTestArtifactID.String() +
			`","exclude_from_model_context":true,"metadata":{"source":"test"}}]`,
	))
	require.NoError(t, err, "project public content blocks")
	block, err := blocks[0].AsMediaRefContentBlock()
	require.NoError(t, err, "decode media reference block")
	require.Equal(t, publicArtifactID, block.ArtifactId, "artifact_id")
	if block.ExcludeFromModelContext == nil || !*block.ExcludeFromModelContext {
		t.Fatalf("exclude_from_model_context = %v, want true", block.ExcludeFromModelContext)
	}
	require.Equal(t, "test", block.Metadata["source"], "metadata = %v, want source=test", block.Metadata)
}

func TestPublicContentBlocksRewritesToolCallReferenceIDs(t *testing.T) {
	publicToolCallID := testPublicID(t, publicid.KindToolCall, httpTestToolCallID)
	blocks, err := publicevents.ModelOutputContentBlocks(json.RawMessage(
		`[{"type":"tool_call","tool_call_id":"` + httpTestToolCallID.String() +
			`","tool_type":"built_in","name":"lookup_customer","input":{}}]`,
	))
	require.NoError(t, err, "project public content blocks")
	block, err := blocks[0].AsModelToolCallContentBlock()
	require.NoError(t, err, "decode tool call block")
	require.Equal(t, publicToolCallID, block.ToolCallId, "tool_call_id")
}

func TestPublicContentBlocksPreservesStructuredDataByFieldName(t *testing.T) {
	blocks, err := publicevents.ToolResultContentBlocks(json.RawMessage(
		`[{"type":"structured_data","value":{"process_id":"domain-process","operation_key":"domain-operation"}}]`,
	))
	require.NoError(t, err, "project public content blocks")
	body, err := json.Marshal(blocks)
	require.NoError(t, err, "marshal public content blocks")
	got := string(body)
	require.Contains(t, got, `"process_id":"domain-process"`, "structured data was rewritten")
	require.Contains(t, got, `"operation_key":"domain-operation"`, "structured data was rewritten")
}

func TestPublicContentBlocksPreserveEveryStructuredJSONType(t *testing.T) {
	raw := json.RawMessage(
		`[{"type":"structured_data","value":{"answer":9007199254740993}},{"type":"structured_data","value":["first",2,false,null]},{"type":"structured_data","value":"plain string"},{"type":"structured_data","value":17.5},{"type":"structured_data","value":true},{"type":"structured_data","value":null}]`,
	)
	blocks, err := publicevents.ToolResultContentBlocks(raw)
	require.NoError(t, err, "project public content blocks")
	body, err := json.Marshal(blocks)
	require.NoError(t, err, "marshal public content blocks")
	require.Equal(t, string(raw), string(body), "structured data round trip = %s, want %s", body, raw)
}

func TestPublicToolCallInputPreservesLargeJSONIntegers(t *testing.T) {
	raw := json.RawMessage(`[{"type":"tool_call","tool_call_id":"` + httpTestToolCallID.String() +
		`","tool_type":"built_in","name":"lookup_customer","input":{"account_id":9007199254740993}}]`)
	blocks, err := publicevents.ModelOutputContentBlocks(raw)
	require.NoError(t, err, "project public content blocks")
	body, err := json.Marshal(blocks)
	require.NoError(t, err, "marshal public content blocks")
	require.True(t, bytes.Contains(body, []byte(`"account_id":9007199254740993`)), "tool input lost numeric precision: %s",
		body)
}

func TestPublicContentBlocksRejectMisplacedFields(t *testing.T) {
	tests := []struct {
		name    string
		project func(json.RawMessage) error
		raw     json.RawMessage
	}{
		{
			name: "agent input provider replay",
			project: func(raw json.RawMessage) error {
				_, err := publicevents.AgentInputContentBlocks(raw)
				return err
			},
			raw: json.RawMessage(`[{"type":"text","text":"hello","provider_replay":{"opaque":true}}]`),
		},
		{
			name: "model output tool field on text",
			project: func(raw json.RawMessage) error {
				_, err := publicevents.ModelOutputContentBlocks(raw)
				return err
			},
			raw: json.RawMessage(
				`[{"type":"text","text":"hello","tool_call_id":"00000000-0000-4000-8000-000000000001"}]`,
			),
		},
		{
			name: "model output nonobject tool input",
			project: func(raw json.RawMessage) error {
				_, err := publicevents.ModelOutputContentBlocks(raw)
				return err
			},
			raw: json.RawMessage(`[{"type":"tool_call","tool_call_id":"` + httpTestToolCallID.String() +
				`","tool_type":"built_in","name":"lookup_customer","input":null}]`),
		},
		{
			name: "tool result provider item",
			project: func(raw json.RawMessage) error {
				_, err := publicevents.ToolResultContentBlocks(raw)
				return err
			},
			raw: json.RawMessage(`[{"type":"structured_data","value":{"ok":true},"provider_item_id":"item_1"}]`),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Error(t, test.project(test.raw), "misplaced content block field was accepted: %s", test.raw)
		})
	}
}

func assertPublicJSONDoesNotContain(t *testing.T, body []byte, forbidden ...string) {
	t.Helper()
	text := string(body)
	for _, value := range forbidden {
		require.NotContains(t, text, value, "public response leaked %q: %s", value, text)
	}
}

func TestAPIAuthIsClosedByDefault(t *testing.T) {
	t.Parallel()
	server := mustNewUnitServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/orgs/org_test/projects/prj_test/agents", nil)
	rec := httptest.NewRecorder()

	server.Handler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code, "expected unauthorized by default")
}

func TestFlattenedRouteTableMatchesOnlyExactNestedRoutes(t *testing.T) {
	server := mustNewUnitServer(t)
	mux := http.NewServeMux()
	server.registerRoutes(mux)
	handler := maxBody(requestBodyLimit, uploadBudget)(mux)
	orgPath := testPublicID(t, publicid.KindOrganization, httpTestOrgID)
	projectPath := testPublicID(t, publicid.KindProject, httpTestProjectID)
	agentPath := testPublicID(t, publicid.KindAgent, httpTestAgentID)
	turnPath := testPublicID(t, publicid.KindAgentTurn, httpTestTurnID)
	nestedAgentPath := testPublicID(t, publicid.KindAgent, testHTTPID(20))
	agentProfilePath := testPublicID(t, publicid.KindAgentProfile, testHTTPID(25))
	agentConfigPath := testPublicID(t, publicid.KindAgentConfig, testHTTPID(28))
	interactionPath := testPublicID(t, publicid.KindAgentInteraction, httpTestInteractionID)
	inputPath := testPublicID(t, publicid.KindAgentInput, httpTestInputID)
	toolCallPath := testPublicID(t, publicid.KindToolCall, testHTTPID(33))
	artifactPath := testPublicID(t, publicid.KindArtifact, httpTestArtifactID)
	machinePath := testPublicID(t, publicid.KindMachine, testHTTPID(21))
	tokenPath := testPublicID(t, publicid.KindMachineDaemonToken, testHTTPID(22))
	runtimePath := testPublicID(t, publicid.KindDaemonRuntime, testHTTPID(23))
	grantPath := testPublicID(t, publicid.KindProjectMachineGrant, testHTTPID(24))
	poolPath := testPublicID(t, publicid.KindMachinePool, testHTTPID(26))
	poolGrantPath := testPublicID(t, publicid.KindProjectMachinePoolGrant, testHTTPID(27))
	secretPath := testPublicID(t, publicid.KindSecret, testHTTPID(29))
	modelProviderConfigPath := testPublicID(t, publicid.KindModelProviderConfig, testHTTPID(30))
	configuredModelPath := testPublicID(t, publicid.KindConfiguredModel, testHTTPID(31))
	modelGrantPath := testPublicID(t, publicid.KindProjectModelGrant, testHTTPID(32))
	tests := []struct {
		name    string
		method  string
		path    string
		body    string
		headers map[string]string
		want    int
	}{
		{
			name:    "create org route exact match",
			method:  http.MethodPost,
			path:    "/api/v1/orgs",
			body:    `{}`,
			headers: map[string]string{"Idempotency-Key": "route-match"},
			want:    http.StatusForbidden,
		},
		{
			name:   "create project route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/projects",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "list projects route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/projects",
			want:   http.StatusForbidden,
		},
		{
			name:   "create agent config route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agent-configs",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "get agent config route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agent-configs/" + agentConfigPath,
			want:   http.StatusForbidden,
		},
		{
			name:   "create agent profile route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agent-profiles",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "get agent profile route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agent-profiles/" + agentProfilePath,
			want:   http.StatusForbidden,
		},
		{
			name:   "update agent profile config route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agent-profiles/" + agentProfilePath + "/config",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "rename agent profile route exact match",
			method: http.MethodPatch,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agent-profiles/" + agentProfilePath,
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "slack setup route exact match",
			method: http.MethodPost,
			path: "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/integrations/" +
				strings.Replace(agentProfilePath, "aprf_", "itg_", 1) +
				"/slack-setup",
			body: `{}`,
			want: http.StatusForbidden,
		},
		{
			name:   "integration oauth callback route exact match",
			method: http.MethodGet,
			path:   integrationOAuthCallbackPath,
			want:   http.StatusServiceUnavailable,
		},
		{
			name:   "integration events provider route exact match",
			method: http.MethodPost,
			path:   slackEventsPath,
			want:   http.StatusBadRequest,
		},
		{
			name:   "integration actions provider route exact match",
			method: http.MethodPost,
			path:   slackActionsPath,
			want:   http.StatusBadRequest,
		},
		{
			name:   "create agent route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "get agent route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + agentPath,
			want:   http.StatusForbidden,
		},
		{
			name:   "update agent config route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/config",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "create input route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/inputs",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "list tool calls route exact match",
			method: http.MethodGet,
			path: "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath +
				"/tool-calls",
			want: http.StatusForbidden,
		},
		{
			name:   "submit tool call result route exact match",
			method: http.MethodPost,
			path: "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath +
				"/tool-calls/" + toolCallPath + "/result",
			body: `{}`,
			want: http.StatusForbidden,
		},
		{
			name:   "list turns route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/turns",
			want:   http.StatusForbidden,
		},
		{
			name:   "list turn events route exact match",
			method: http.MethodGet,
			path: "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/turns/" +
				turnPath + "/events",
			want: http.StatusForbidden,
		},
		{
			name:   "list events route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/events",
			want:   http.StatusForbidden,
		},
		{
			name:   "stream events route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/events/stream",
			want:   http.StatusForbidden,
		},
		{
			name:   "cancel agent route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/cancel",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "archive agent route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/archive",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "list interactions route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/interactions",
			want:   http.StatusForbidden,
		},
		{
			name:   "resolve interaction route exact match",
			method: http.MethodPost,
			path: "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/interactions/" +
				interactionPath + "/resolve",
			body: `{}`,
			want: http.StatusForbidden,
		},
		{
			name:   "list backlog route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/inputs/backlog",
			want:   http.StatusForbidden,
		},
		{
			name:   "cancel input route exact match",
			method: http.MethodPost,
			path: "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/inputs/" +
				inputPath + "/cancel",
			body: `{}`,
			want: http.StatusForbidden,
		},
		{
			name:   "move input route exact match",
			method: http.MethodPost,
			path: "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/inputs/" +
				inputPath + "/move",
			body: `{}`,
			want: http.StatusForbidden,
		},
		{
			name:   "promote input route exact match",
			method: http.MethodPost,
			path: "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/inputs/" +
				inputPath + "/promote_to_steering",
			body: `{}`,
			want: http.StatusForbidden,
		},
		{
			name:   "demote input route exact match",
			method: http.MethodPost,
			path: "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/inputs/" +
				inputPath + "/demote_to_queued",
			body: `{}`,
			want: http.StatusForbidden,
		},
		{
			name:   "artifact route exact match",
			method: http.MethodGet,
			path: "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/artifacts/" +
				artifactPath,
			want: http.StatusForbidden,
		},
		{
			name:   "artifact content route exact match",
			method: http.MethodGet,
			path: "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/" + nestedAgentPath + "/artifacts/" +
				artifactPath + "/content",
			want: http.StatusForbidden,
		},
		{
			name:   "list project machines route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/machines",
			want:   http.StatusForbidden,
		},
		{
			name:   "create project machine grant route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/machine-grants",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "list project machine grant route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/machine-grants",
			want:   http.StatusForbidden,
		},
		{
			name:   "delete project machine grant route exact match",
			method: http.MethodDelete,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/machine-grants/" + grantPath,
			want:   http.StatusForbidden,
		},
		{
			name:   "create org invitation route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/invitations",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "create machine route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/machines",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "list machines route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/machines",
			want:   http.StatusForbidden,
		},
		{
			name:   "get machine route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/machines/" + machinePath,
			want:   http.StatusForbidden,
		},
		{
			name:   "delete machine route exact match",
			method: http.MethodDelete,
			path:   "/api/v1/orgs/" + orgPath + "/machines/" + machinePath,
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "create machine pool route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/machine-pools",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "list machine pools route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/machine-pools",
			want:   http.StatusForbidden,
		},
		{
			name:   "get machine pool route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/machine-pools/" + poolPath,
			want:   http.StatusForbidden,
		},
		{
			name:   "update machine pool route exact match",
			method: http.MethodPut,
			path:   "/api/v1/orgs/" + orgPath + "/machine-pools/" + poolPath,
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "delete machine pool route exact match",
			method: http.MethodDelete,
			path:   "/api/v1/orgs/" + orgPath + "/machine-pools/" + poolPath,
			want:   http.StatusForbidden,
		},
		{
			name:   "create model provider config route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/model-provider-configs",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "list model provider configs route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/model-provider-configs",
			want:   http.StatusForbidden,
		},
		{
			name:   "get model provider config route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/model-provider-configs/" + modelProviderConfigPath,
			want:   http.StatusForbidden,
		},
		{
			name:   "update model provider config route exact match",
			method: http.MethodPut,
			path:   "/api/v1/orgs/" + orgPath + "/model-provider-configs/" + modelProviderConfigPath,
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "delete model provider config route exact match",
			method: http.MethodDelete,
			path:   "/api/v1/orgs/" + orgPath + "/model-provider-configs/" + modelProviderConfigPath,
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "create configured model route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/model-provider-configs/" + modelProviderConfigPath + "/models",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "list configured models route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/model-provider-configs/" + modelProviderConfigPath + "/models",
			want:   http.StatusForbidden,
		},
		{
			name:   "update configured model route exact match",
			method: http.MethodPut,
			path: "/api/v1/orgs/" + orgPath + "/model-provider-configs/" + modelProviderConfigPath + "/models/" +
				configuredModelPath,
			body: `{}`,
			want: http.StatusForbidden,
		},
		{
			name:   "delete configured model route exact match",
			method: http.MethodDelete,
			path: "/api/v1/orgs/" + orgPath + "/model-provider-configs/" + modelProviderConfigPath + "/models/" +
				configuredModelPath,
			body: `{}`,
			want: http.StatusForbidden,
		},
		{
			name:   "create project model grant route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/model-grants",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "list project model grants route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/model-grants",
			want:   http.StatusForbidden,
		},
		{
			name:   "update project model grant route exact match",
			method: http.MethodPatch,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/model-grants/" + modelGrantPath,
			body:   `{"max_output_tokens":1024}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "delete project model grant route exact match",
			method: http.MethodDelete,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/model-grants/" + modelGrantPath,
			want:   http.StatusForbidden,
		},
		{
			name:   "create project machine pool grant route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/machine-pool-grants",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "list project machine pool grant route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/machine-pool-grants",
			want:   http.StatusForbidden,
		},
		{
			name:   "get project machine pool grant route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/machine-pool-grants/" + poolGrantPath,
			want:   http.StatusForbidden,
		},
		{
			name:   "update project machine pool grant route exact match",
			method: http.MethodPatch,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/machine-pool-grants/" + poolGrantPath,
			body:   `{"description":"updated"}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "delete project machine pool grant route exact match",
			method: http.MethodDelete,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/machine-pool-grants/" + poolGrantPath,
			want:   http.StatusForbidden,
		},
		{
			name:   "update secret route exact match",
			method: http.MethodPatch,
			path:   "/api/v1/orgs/" + orgPath + "/secrets/" + secretPath,
			body:   `{"metadata":{}}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "create daemon token route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/machines/" + machinePath + "/daemon-tokens",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "create daemon token accepts empty optional body",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/machines/" + machinePath + "/daemon-tokens",
			want:   http.StatusForbidden,
		},
		{
			name:   "list daemon token route exact match",
			method: http.MethodGet,
			path:   "/api/v1/orgs/" + orgPath + "/machines/" + machinePath + "/daemon-tokens",
			want:   http.StatusForbidden,
		},
		{
			name:   "revoke daemon token route exact match",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/machines/" + machinePath + "/daemon-tokens/" + tokenPath + "/revoke",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "daemon runtime route exact match",
			method: http.MethodPost,
			path:   "/api/v1/daemon/runtimes",
			body:   `{}`,
			want:   http.StatusForbidden,
		},
		{
			name:   "daemon socket route exact match",
			method: http.MethodGet,
			path:   "/api/v1/daemon/runtimes/" + runtimePath + "/socket",
			want:   http.StatusForbidden,
		},
		{
			name:   "daemon end route exact match",
			method: http.MethodPost,
			path:   "/api/v1/daemon/runtimes/" + runtimePath + "/end",
			want:   http.StatusForbidden,
		},
		{
			name:   "daemon sleep route exact match",
			method: http.MethodPost,
			path:   "/api/v1/daemon/runtimes/" + runtimePath + "/sleep",
			want:   http.StatusForbidden,
		},
		{
			name:   "extra segment rejected",
			method: http.MethodPost,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents/extra",
			want:   http.StatusNotFound,
		},
		{
			name:   "wrong method rejected through json not found",
			method: http.MethodPut,
			path:   "/api/v1/orgs/" + orgPath + "/projects/" + projectPath + "/agents",
			want:   http.StatusNotFound,
		},
		{
			name:   "escaped slash in project id rejected",
			method: http.MethodPost,
			path:   "/api/v1/orgs/org_test/projects/prj%2Ftest/agents",
			want:   http.StatusNotFound,
		},
		{
			name:   "escaped slash in leaf id rejected",
			method: http.MethodGet,
			path:   "/api/v1/orgs/org_test/projects/prj_test/agents/agt_test/artifacts/art%2Ftest",
			want:   http.StatusNotFound,
		},
		{
			name:   "escaped slash in org id rejected",
			method: http.MethodPost,
			path:   "/api/v1/orgs/org%2Ftest/projects/prj_test/agents",
			want:   http.StatusNotFound,
		},
		{
			name:   "escaped slash in runtime id rejected",
			method: http.MethodGet,
			path:   "/api/v1/daemon/runtimes/drt%2Ftest/socket",
			want:   http.StatusNotFound,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body io.Reader
			if tt.body != "" {
				body = strings.NewReader(tt.body)
			}
			req := httptest.NewRequest(tt.method, tt.path, body)
			for name, value := range tt.headers {
				req.Header.Set(name, value)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, tt.want, rec.Code, "%s %s body=%s", tt.method, tt.path, rec.Body.String())
		})
	}
}

func TestSafeReturnToRejectsExternalForms(t *testing.T) {
	tests := map[string]string{
		"":                  "/",
		"login":             "/",
		"//evil.example":    "/",
		"/\\evil.example":   "/",
		"/safe/path?x=true": "/safe/path?x=true",
	}
	for input, want := range tests {
		require.Equal(t, want, httpauth.SafeReturnTo(input), "safeReturnTo(%q)", input)
	}
}

func TestWriteModelOutputDeltaFrameSkipsCompletedContext(t *testing.T) {
	modelCallContextID, err := publicID(publicid.KindModelCallContext, httpTestModelContext)
	require.NoError(t, err, "encode model context id")
	payload := json.RawMessage(
		`{"model_call_context_id":` + strconv.Quote(modelCallContextID) + `,"seq":1,"event":{"kind":"text_delta","delta":"late"}}`,
	)

	rec := httptest.NewRecorder()
	require.True(t, writeModelOutputDeltaFrame(rec, payload, map[string]struct{}{}),
		"writeModelOutputDeltaFrame returned false for active context")
	body := rec.Body.String()
	require.Contains(t, body, "event: model_output_delta", "active context delta was not written as SSE frame")
	require.Contains(t, body, `"model_call_context_id":`, "active context delta was not written as SSE frame")

	rec = httptest.NewRecorder()
	require.True(t, writeModelOutputDeltaFrame(rec, payload,
		map[string]struct{}{modelCallContextID: {}}), "writeModelOutputDeltaFrame returned false for completed context")
	require.Equal(t, "", rec.Body.String(), "completed context delta should be suppressed")
}

func TestWriteModelOutputDeltaFrameDropsInvalidJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	require.True(t, writeModelOutputDeltaFrame(rec, json.RawMessage(`{"seq":`), map[string]struct{}{}),
		"writeModelOutputDeltaFrame returned false for dropped payload")
	require.Equal(t, 0, rec.Body.Len(), "invalid stream delta was written as SSE: %q", rec.Body.String())
}

func TestWriteToolCallUpdateFrameIncludesInteraction(t *testing.T) {
	for _, interaction := range []*notifications.AgentInteractionUpdate{
		nil,
		{ID: httpTestInteractionID, InteractionKind: "permission", State: "open"},
	} {
		rec := httptest.NewRecorder()
		require.True(t, writeToolCallUpdateFrame(rec, notifications.ToolCallUpdatedCommitted{
			AgentID: httpTestAgentID, ToolCallID: httpTestToolCallID, State: "awaiting_permission",
			InteractionUpdate: interaction,
		}, publicevents.AgentContext{
			OrgID: httpTestOrgID, ProjectID: httpTestProjectID, AgentID: httpTestAgentID, RootAgentID: httpTestAgentID,
		}), "writeToolCallUpdateFrame returned false")
		body := rec.Body.String()
		require.True(t, strings.HasPrefix(body, "event: tool_call_update\ndata: "), "unexpected frame")
		require.NotContains(t, body, "\nid:", "unexpected frame")
		var payload openapi.ToolCallUpdate
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(body, "event: tool_call_update\ndata: ")), &payload))
		if interaction == nil {
			require.NotContains(t, body, "interaction_update", "absent interaction must be omitted: %q", body)
			continue
		}
		want := openapi.AgentInteractionUpdate{
			Id:              testPublicID(t, publicid.KindAgentInteraction, httpTestInteractionID),
			InteractionKind: openapi.AgentInteractionKindPermission, State: openapi.AgentInteractionStateOpen,
		}
		if payload.InteractionUpdate == nil || *payload.InteractionUpdate != want {
			t.Fatalf("interaction update = %+v, want %+v", payload.InteractionUpdate, want)
		}
	}
}

func TestWriteToolCallUpdateFrameIncludesReadyCustomCall(t *testing.T) {
	input := json.RawMessage(`{"email":"ada@example.com"}`)
	blob := func(size int) json.RawMessage {
		return json.RawMessage(`{"blob":"` + strings.Repeat("x", size-len(`{"blob":""}`)) + `"}`)
	}
	escaped := json.RawMessage(`{"html":"` + strings.Repeat("<", notifications.MaxToolCallUpdateInputBytes/4) + `"}`)
	for _, tc := range []struct {
		state     string
		input     json.RawMessage
		wantInput bool
	}{
		{"ready", input, true},
		{"ready", blob(notifications.MaxToolCallUpdateInputBytes), true},
		{"ready", blob(notifications.MaxToolCallUpdateInputBytes + 1), false},
		{"ready", escaped, false},
		{"ready", nil, false},
		{"completed", input, false},
	} {
		rec := httptest.NewRecorder()
		require.True(t, writeToolCallUpdateFrame(rec, notifications.ToolCallUpdatedCommitted{
			AgentID: httpTestAgentID, ToolCallID: httpTestToolCallID, State: tc.state,
			Name: "lookup_customer", Input: tc.input,
		}, publicevents.AgentContext{
			OrgID: httpTestOrgID, ProjectID: httpTestProjectID, AgentID: httpTestAgentID, RootAgentID: httpTestAgentID,
		}), "writeToolCallUpdateFrame returned false")
		var payload openapi.ToolCallUpdate
		body := strings.TrimPrefix(rec.Body.String(), "event: tool_call_update\ndata: ")
		require.NoError(t, json.Unmarshal([]byte(body), &payload))
		var wantInput json.RawMessage
		if tc.wantInput {
			wantInput = tc.input
		}
		gotName := payload.Name != nil && *payload.Name == "lookup_customer"
		if gotName != (tc.state == "ready") || string(payload.Input) != string(wantInput) {
			t.Fatalf("%s update = %+v, want input %v", tc.state, payload, tc.wantInput)
		}
	}
}

func TestWriteToolCallUpdateFrameSkipsUnknownState(t *testing.T) {
	rec := httptest.NewRecorder()
	require.True(t, writeToolCallUpdateFrame(rec, notifications.ToolCallUpdatedCommitted{
		ToolCallID: httpTestToolCallID,
		State:      "unknown",
	}, publicevents.AgentContext{
		OrgID: httpTestOrgID, ProjectID: httpTestProjectID, AgentID: httpTestAgentID, RootAgentID: httpTestAgentID,
	}), "writeToolCallUpdateFrame returned false for unknown state")
	require.Equal(t, 0, rec.Body.Len(), "unknown tool call state was written as SSE: %q", rec.Body.String())
}

func TestWriteSSEFrameEncodesMultilineData(t *testing.T) {
	rec := httptest.NewRecorder()
	require.True(t, writeSSEFrame(rec, "model_output_delta", "", "first\nevent: injected\r\nthird"),
		"writeSSEFrame returned false")
	want := "event: model_output_delta\n" +
		"data: first\n" +
		"data: event: injected\n" +
		"data: third\n\n"
	require.Equal(t, want, rec.Body.String(), "SSE frame")
}

func TestWriteSSEFrameRejectsInvalidFields(t *testing.T) {
	for _, tc := range []struct {
		name      string
		eventName string
		id        string
	}{
		{name: "event newline", eventName: "model_output_delta\nevent: injected"},
		{name: "id newline", eventName: "model_output_delta", id: "1\nid: injected"},
		{name: "id null", eventName: "model_output_delta", id: "1\x00ignored"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			require.False(t, writeSSEFrame(rec, tc.eventName, tc.id, `{}`), "writeSSEFrame returned true for an invalid field")
			require.Equal(t, 0, rec.Body.Len(), "invalid SSE field wrote partial frame %q", rec.Body.String())
		})
	}
}

func TestWriteSSEJSONFrameDoesNotWriteInvalidJSONValue(t *testing.T) {
	rec := httptest.NewRecorder()
	require.False(t, writeSSEJSONFrame(rec, "error", "", make(chan int)),
		"writeSSEJSONFrame returned true for an invalid JSON value")
	require.Equal(t, 0, rec.Body.Len(), "invalid JSON value wrote a partial SSE frame %q", rec.Body.String())
}

func assertNoJSONField(t *testing.T, value any, field string) {
	t.Helper()
	body, err := json.Marshal(value)
	require.NoError(t, err, "marshal value")
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &fields), "decode marshaled value")
	_, ok := fields[field]
	require.False(t, ok, "field %q must not be present in %s", field, body)
}
