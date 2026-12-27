package httpapi

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/apimcp"
	httpauth "github.com/omnara-ai/omnara/internal/httpapi/auth"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/stretchr/testify/require"
)

type countingRateLimiter struct {
	counts map[string]int
	window time.Duration
	err    error
}

func (l *countingRateLimiter) Allow(ctx context.Context, key string, limit int, window time.Duration) error {
	l.window = window
	if err := ctx.Err(); err != nil {
		return err
	}
	if l.err != nil {
		return l.err
	}
	if l.counts == nil {
		l.counts = map[string]int{}
	}
	l.counts[key]++
	if l.counts[key] > limit {
		return httpauth.ErrRateLimited
	}
	return nil
}

func serveAs(
	handler http.Handler,
	principal identitystore.PrincipalRecord,
	method, path string,
) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, nil)
	request = request.WithContext(context.WithValue(request.Context(), principalContextKey{}, principal))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestLimitAPIRequestsSharesBudgetsPerAccountAndBucket(t *testing.T) {
	limiter := &countingRateLimiter{}
	server := &Server{apiRateLimit: &apiRateLimit{limiter: limiter, readsPerHour: 20, writesPerHour: 10, burst: 2}}
	handler := server.limitAPIRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	userID, orgID := uuid.New(), uuid.New()
	pat := identitystore.NewPersonalAccessTokenPrincipal(userID, uuid.New())
	oauth := identitystore.NewOAuthAccessTokenPrincipal(userID, uuid.New())
	firstOrgKey := identitystore.NewOrgAPIKeyPrincipal(orgID, uuid.New())
	secondOrgKey := identitystore.NewOrgAPIKeyPrincipal(orgID, uuid.New())
	path := openAPIBasePath + "/me"

	for _, principal := range []identitystore.PrincipalRecord{pat, oauth, firstOrgKey, secondOrgKey} {
		require.Equal(t, http.StatusNotFound, serveAs(handler, principal, http.MethodGet, path).Code,
			"read within budget status")
	}
	for _, principal := range []identitystore.PrincipalRecord{pat, firstOrgKey} {
		limited := serveAs(handler, principal, http.MethodGet, path)
		require.Equal(t, http.StatusTooManyRequests, limited.Code, "over-budget read")
		require.Equal(t, "180", limited.Header().Get("Retry-After"), "over-budget read")
		require.Contains(t, limited.Body.String(), "retry after 180s", "over-budget read")
	}
	require.Equal(t, http.StatusNotFound, serveAs(handler, oauth, http.MethodPost, path).Code,
		"write after reads ran out status")
	browser := identitystore.NewBrowserSessionPrincipal(userID, uuid.New())
	uncharged := []struct {
		principal identitystore.PrincipalRecord
		path      string
	}{{pat, apimcp.Path}, {browser, "/api/auth/security/revoke-all"}}
	for _, request := range uncharged {
		require.Equal(t, http.StatusNotFound, serveAs(handler, request.principal, http.MethodPost, request.path).Code, "%s",
			request.path)
	}
	for _, browserPath := range []string{path, integrationOAuthCallbackPath} {
		require.Equal(t, http.StatusTooManyRequests, serveAs(handler, browser, http.MethodGet, browserPath).Code,
			"browser read of %s", browserPath)
	}
	machineID := uuid.New()
	daemon := identitystore.NewMachineDaemonPrincipal(orgID, machineID, uuid.New())
	require.Equal(t, http.StatusNotFound, serveAs(handler, daemon, http.MethodGet, path).Code,
		"daemon read after the org's reads ran out status")

	want := map[string]int{
		"api:20:2:user:" + userID.String() + ":read":       5,
		"api:10:2:user:" + userID.String() + ":write":      1,
		"api:20:2:org:" + orgID.String() + ":read":         3,
		"api:20:2:machine:" + machineID.String() + ":read": 1,
	}
	if !maps.Equal(limiter.counts, want) || limiter.window != 6*time.Minute {
		t.Fatalf("charged buckets = %v with last window %s, want %v with 6m", limiter.counts, limiter.window, want)
	}
}

func TestLimitAPIRequestsLogsOnlyLimitsAndErrors(t *testing.T) {
	cases := []struct {
		name       string
		limit      *apiRateLimit
		wantStatus int
		wantResult any
		wantError  any
	}{
		{name: "off", wantStatus: http.StatusNoContent},
		{
			name:       "unlimited bucket",
			limit:      &apiRateLimit{limiter: &countingRateLimiter{err: httpauth.ErrRateLimited}, writesPerHour: 1, burst: 1},
			wantStatus: http.StatusNoContent,
		},
		{
			name:       "allowed",
			limit:      &apiRateLimit{limiter: &countingRateLimiter{}, readsPerHour: 1, burst: 1},
			wantStatus: http.StatusNoContent,
		},
		{
			name:       "limited",
			limit:      &apiRateLimit{limiter: &countingRateLimiter{err: httpauth.ErrRateLimited}, readsPerHour: 1, burst: 1},
			wantStatus: http.StatusTooManyRequests,
			wantResult: "limited",
		},
		{
			name: "limiter error",
			limit: &apiRateLimit{
				limiter:      &countingRateLimiter{err: errors.New("redis unavailable")},
				readsPerHour: 1,
				burst:        1,
			},
			wantStatus: http.StatusNoContent,
			wantResult: "error",
			wantError:  "redis unavailable",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf, log := newRequestEventCapture()
			server := &Server{apiRateLimit: tc.limit}
			handler := requestEvents(log, nil, nil)(server.limitAPIRequests(http.HandlerFunc(
				func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) },
			)))
			principal := identitystore.NewPersonalAccessTokenPrincipal(uuid.New(), uuid.New())

			require.Equal(t, tc.wantStatus, serveAs(handler, principal, http.MethodGet, openAPIBasePath+"/me").Code, "status")
			event := decodeRequestEvent(t, buf)
			var wantAccount any
			if tc.wantResult != nil {
				wantAccount = "user:" + principal.ID.String()
			}
			got := []any{event["rate_limit.result"], event["rate_limit.account"], event["rate_limit.error"]}
			want := []any{tc.wantResult, wantAccount, tc.wantError}
			require.True(t, slices.Equal(got, want), "rate limit result, account, error = %v, want %v", got, want)
		})
	}
}

func TestLimitAPIRequestsIgnoresClientDisconnect(t *testing.T) {
	buf, log := newRequestEventCapture()
	server := &Server{apiRateLimit: &apiRateLimit{limiter: &countingRateLimiter{}, readsPerHour: 1, burst: 1}}
	handler := requestEvents(log, nil, nil)(server.limitAPIRequests(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) },
	)))
	principal := identitystore.NewPersonalAccessTokenPrincipal(uuid.New(), uuid.New())
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), principalContextKey{}, principal))
	cancel()

	request := httptest.NewRequestWithContext(ctx, http.MethodGet, openAPIBasePath+"/me", nil)
	handler.ServeHTTP(httptest.NewRecorder(), request)
	if result := decodeRequestEvent(t, buf)["rate_limit.result"]; result != nil {
		t.Fatalf("rate_limit.result = %v after a client disconnect, want none", result)
	}
}
