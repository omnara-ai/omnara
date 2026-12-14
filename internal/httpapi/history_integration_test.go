//go:build integration

package httpapi

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/apimcp"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

type blockedHistoryWriter struct {
	*httptest.ResponseRecorder
	started chan struct{}
	resume  chan struct{}
}

func (w *blockedHistoryWriter) Write(data []byte) (int, error) {
	select {
	case <-w.started:
	default:
		close(w.started)
		<-w.resume
	}
	return w.ResponseRecorder.Write(data)
}

func TestHistoryAdmissionAcrossTransports(t *testing.T) {
	t.Parallel()
	pool := openIntegrationDB(t, t.Context())
	store := newIntegrationStore(pool)
	server := mustNewServer(t, store)
	server.smallHistory = newHistoryQueue("small", 1, 2, time.Minute)
	handler := newIntegrationHTTPHandler(server.Handler(), pool, store)
	project := bootstrapPublicHTTPProject(t, handler, "history")
	launch := launchPublicHTTPAgent(t, handler, project, "history", project.AdminToken, http.StatusCreated)
	agentID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])
	path := project.ProjectPath + "/agents/" + agentID

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	get := func(suffix string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, path+suffix, nil)
		for key, value := range project.adminBrowserAuthHeaders() {
			r.Header.Set(key, value)
		}
		return performRequest(handler, r)
	}
	mcpRequest := func() *http.Request {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{
			"name":"agents_events_list","arguments":{"orgID":%q,"projectID":%q,"agentID":%q}}}`,
			project.OrgID, project.ProjectID, agentID)
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, apimcp.Path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("Authorization", "Bearer "+project.AdminToken)
		return r
	}

	writer := &blockedHistoryWriter{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(writer, mcpRequest())
	}()
	resume := sync.OnceFunc(func() { close(writer.resume); <-done })
	defer resume()
	select {
	case <-writer.started:
	case <-ctx.Done():
		t.Fatal("MCP delivery never started")
	}

	for _, suffix := range []string{"/events?limit=500", "/turns", "/events/stream"} {
		rec := get(suffix)
		require.Equal(t, http.StatusTooManyRequests, rec.Code, "%s: %s", suffix, rec.Body)
		require.Equal(t, "1", rec.Header().Get("Retry-After"))
		require.Contains(t, rec.Body.String(), `"rate_limited"`)
	}
	limited := performRequest(handler, mcpRequest())
	require.Contains(t, limited.Body.String(), "rate_limited")
	require.Contains(t, limited.Body.String(), "retry after 1s")
	require.Equal(t, http.StatusOK, get("").Code)
	require.Equal(t, http.StatusBadRequest, get("/events?limit=501").Code)

	other, err := server.smallHistory.reserve(ctx, uuid.New())
	require.NoError(t, err)
	require.NoError(t, other.acquire(ctx), "a slow client must not hold the build slot")
	resume()
	require.Contains(t, writer.Body.String(), "next_after_sequence")
	third, err := server.smallHistory.reserve(ctx, uuid.New())
	require.NoError(t, err)
	full := get("/events")
	require.Equal(t, http.StatusServiceUnavailable, full.Code)
	require.Equal(t, "1", full.Header().Get("Retry-After"))
	third.release()

	disconnected, disconnect := context.WithCancel(ctx)
	defer disconnect()
	req := mcpRequest().WithContext(disconnected)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}()
	require.Eventually(t, func() bool {
		server.smallHistory.mu.Lock()
		defer server.smallHistory.mu.Unlock()
		return len(server.smallHistory.rotation) == 2
	}, 5*time.Second, time.Millisecond)
	disconnect()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("detached MCP call kept waiting for the build slot after disconnect")
	}
	other.release()
	require.Equal(t, http.StatusOK, get("/events").Code)
}

func TestHistoryStreamReleasesCapacityAtLiveTail(t *testing.T) {
	t.Parallel()
	pool := openIntegrationDB(t, t.Context())
	store := newIntegrationStore(pool)
	server := mustNewServer(t, store)
	server.bulkHistory = newHistoryQueue("bulk", 1, 2, 10*time.Millisecond)
	handler := newIntegrationHTTPHandler(server.Handler(), pool, store)
	project := bootstrapPublicHTTPProject(t, handler, "replay")
	launch := launchPublicHTTPAgent(t, handler, project, "replay", project.AdminToken, http.StatusCreated)
	agent := testutil.RequireType[map[string]any](t, launch["agent"])
	path := project.ProjectPath + "/agents/" + testutil.RequireType[string](t, agent["id"])
	config := agent["current_config_id"]
	for i := range defaultEventPageLimit {
		source := fmt.Sprintf("instruction: Step %d\nmodel:\n  provider_config: openai-prod\n  name: gpt-test\n", i)
		body := integrationHTTPJSON(t, map[string]any{
			"source_format": "yaml", "source": source, "expected_current_config_id": config,
		})
		updated := requestJSONWithHeaders(t, handler, http.MethodPost, path+"/config", body,
			fmt.Sprintf("step-%d", i), http.StatusOK, authHeaders(project.AdminToken))
		config = testutil.RequireType[map[string]any](t, updated["agent_config"])["id"]
	}
	headers := authHeaders(project.AdminToken)
	held, err := server.bulkHistory.reserve(t.Context(), project.OrgUUID)
	require.NoError(t, err)
	for _, suffix := range []string{"/events?limit=500", "/events?before_sequence=0&limit=500", "/turns?limit=50"} {
		requestJSONWithHeaders(t, handler, http.MethodGet, path+suffix, "", "", http.StatusTooManyRequests, headers)
	}
	for _, suffix := range []string{"/events?limit=500&after_sequence=1", "/events?limit=500&before_sequence=101"} {
		requestJSONWithHeaders(t, handler, http.MethodGet, path+suffix, "", "", http.StatusOK, headers)
	}
	held.release()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	other, err := server.bulkHistory.reserve(ctx, uuid.New())
	require.NoError(t, err)
	require.NoError(t, other.acquire(ctx))
	stream := httptest.NewRequestWithContext(ctx, http.MethodGet, path+"/events/stream", nil)
	stream.Header.Set("Authorization", "Bearer "+project.AdminToken)
	interrupted := performRequest(handler, stream)
	require.Equal(t, http.StatusOK, interrupted.Code)
	require.Contains(t, interrupted.Body.String(), "event: error\n")
	require.Contains(t, interrupted.Body.String(), `"code":"service_unavailable"`)
	other.release()

	httpServer := httptest.NewServer(handler)
	defer httpServer.Close()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+path+"/events/stream", nil)
	require.NoError(t, err)
	r.Header.Set("Authorization", "Bearer "+project.AdminToken)
	res, err := http.DefaultClient.Do(r)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)
	scanner := bufio.NewScanner(res.Body)
	for i := 1; i <= int(defaultEventPageLimit)+1; i++ {
		for scanner.Scan() && !strings.HasPrefix(scanner.Text(), "id: ") {
		}
		require.NoError(t, scanner.Err())
		require.Equal(t, fmt.Sprintf("id: %d", i), scanner.Text())
	}
	require.Eventually(t, func() bool {
		server.bulkHistory.mu.Lock()
		defer server.bulkHistory.mu.Unlock()
		return server.bulkHistory.outstanding == 0
	}, time.Second, time.Millisecond)
	requestJSONWithHeaders(t, handler, http.MethodGet, path+"/events?limit=500", "", "", http.StatusOK, headers)
}
