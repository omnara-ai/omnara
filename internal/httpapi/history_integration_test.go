//go:build integration

package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/apimcp"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/observability/metrics"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/require"
)

type blockedHistoryWriter struct {
	*httptest.ResponseRecorder
	started  chan struct{}
	resume   chan struct{}
	deadline time.Time
	flushErr error
}

func (w *blockedHistoryWriter) SetWriteDeadline(t time.Time) error {
	w.deadline = t
	return nil
}

func (w *blockedHistoryWriter) FlushError() error {
	select {
	case <-w.started:
	default:
		close(w.started)
		<-w.resume
	}
	w.ResponseRecorder.Flush()
	return w.flushErr
}

func scrapeHistoryMetrics(set *metrics.Set) string {
	w := httptest.NewRecorder()
	set.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, metrics.ScrapePath, nil))
	return w.Body.String()
}

func blockHistoryFlush(t *testing.T, handler http.Handler, r *http.Request) (*blockedHistoryWriter, func()) {
	t.Helper()
	w := &blockedHistoryWriter{
		ResponseRecorder: httptest.NewRecorder(), started: make(chan struct{}), resume: make(chan struct{}),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(w, r)
	}()
	resume := sync.OnceFunc(func() { close(w.resume); <-done })
	t.Cleanup(resume)
	select {
	case <-w.started:
	case <-done:
		t.Fatalf("response ended before flush with status %d", w.Code)
	case <-r.Context().Done():
		t.Fatal("response did not flush")
	}
	require.False(t, w.deadline.IsZero())
	return w, resume
}

func TestHistoryAdmissionAcrossTransports(t *testing.T) {
	t.Parallel()
	pool := openIntegrationDB(t, t.Context())
	store := newIntegrationStore(pool)
	set := metrics.New()
	server := mustNewServer(t, store, WithHistoryMetrics(set),
		WithAPIRequestRecorder(metrics.NewAPIRequestRecorder(set)),
		WithHTTPRecorder(metrics.NewHTTPRecorder(set, metrics.SubsystemAPI)))
	server.smallHistory.perOrg, server.smallHistory.total, server.smallHistory.wait = 2, 3, time.Minute
	api := server.Handler()
	handler := newIntegrationHTTPHandler(api, pool, store)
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
	historyCall := func(id int) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{
			"name":"agents_events_list","arguments":{"orgID":%q,"projectID":%q,"agentID":%q}}}`,
			id, project.OrgID, project.ProjectID, agentID)
	}
	mcpRequest := func(body string) *http.Request {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, apimcp.Path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("Authorization", "Bearer "+project.AdminToken)
		return r
	}

	listen := `{"jsonrpc":"2.0","id":2,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true}}}`
	first := holdHistoryRead(t, server.smallHistory, uuid.New())
	second := holdHistoryRead(t, server.smallHistory, uuid.New())
	mixed, finishBatch := blockHistoryFlush(t, api, mcpRequest("["+listen+","+historyCall(1)+"]"))
	first.release()
	second.release()
	finishBatch()
	require.NoError(t, ctx.Err())
	require.Contains(t, mixed.Body.String(), "next_after_sequence")
	require.Empty(t, mixed.Result().Header.Get("Content-Length"))
	require.Zero(t, server.smallHistory.outstanding)
	requireAPIRequestMetric(t, set, `stream_unopened_total{kind="mcp_subscription"} 1`)
	requireAPIRequestMetric(t, set, `stream_setup_duration_seconds_count{kind="mcp_subscription"} 0`)

	batch := "[" + historyCall(1) + "," + historyCall(2) + "," + historyCall(3) + "]"
	writer, resume := blockHistoryFlush(t, api, mcpRequest(batch))
	require.Contains(t, scrapeHistoryMetrics(set), `omnara_api_history_delivering{class="small"} 2`)
	require.Contains(t, writer.Body.String(), "concurrency_limited")
	require.Contains(t, writer.Body.String(), `\"retry_after_seconds\":1`)

	for _, suffix := range []string{"/events?limit=500", "/turns", "/events/stream"} {
		rec := get(suffix)
		require.Equal(t, http.StatusTooManyRequests, rec.Code, "%s: %s", suffix, rec.Body)
		require.Equal(t, "1", rec.Header().Get("Retry-After"))
		require.Contains(t, rec.Body.String(), `"concurrency_limited"`)
		require.NotContains(t, rec.Body.String(), "retry_after_seconds")
	}
	liveCtx, closeLive := context.WithCancel(ctx)
	defer closeLive()
	tail := httptest.NewRequestWithContext(liveCtx, http.MethodGet, path+"/events/stream?after_sequence=1", nil)
	tail.Header.Set("Authorization", "Bearer "+project.AdminToken)
	live, resumeLive := blockHistoryFlush(t, api, tail)
	require.Equal(t, ": ok\n\n", live.Body.String())
	closeLive()
	resumeLive()

	require.Equal(t, http.StatusOK, get("").Code)

	writer.flushErr = os.ErrDeadlineExceeded
	resume()
	body := scrapeHistoryMetrics(set)
	require.Contains(t, body, `omnara_api_history_delivering{class="small"} 0`)
	require.Contains(t, body, `omnara_api_response_write_failures_total{reason="timeout",route="/mcp"} 1`)
	require.True(t, writer.deadline.IsZero())
	require.Equal(t, strconv.Itoa(writer.Body.Len()), writer.Result().Header.Get("Content-Length"))
	require.Contains(t, writer.Body.String(), "next_after_sequence")

	other := holdHistoryRead(t, server.smallHistory, uuid.New())
	third := holdHistoryRead(t, server.smallHistory, uuid.New())
	disconnected, disconnect := context.WithCancel(ctx)
	defer disconnect()
	req := mcpRequest(historyCall(4)).WithContext(disconnected)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}()
	require.Eventually(t, func() bool {
		server.smallHistory.mu.Lock()
		defer server.smallHistory.mu.Unlock()
		return len(server.smallHistory.rotation) == 1
	}, 5*time.Second, time.Millisecond)
	disconnect()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("detached MCP call kept waiting for the build slot after disconnect")
	}
	require.Contains(t, scrapeHistoryMetrics(set),
		`omnara_api_requests_total{code="503",method="get",route="/api/v1/orgs/{orgID}/projects/{projectID}/agents/{agentID}/events"} 1`)

	last, err := server.smallHistory.reserve(&historyStats{}, uuid.New())
	require.NoError(t, err)
	full := get("/events")
	require.Equal(t, http.StatusServiceUnavailable, full.Code)
	require.Equal(t, "1", full.Header().Get("Retry-After"))
	last.release()
	other.release()
	third.release()

	rest := httptest.NewRequestWithContext(ctx, http.MethodGet, path+"/events", nil)
	rest.Header.Set("Authorization", "Bearer "+project.AdminToken)
	page, resumePage := blockHistoryFlush(t, api, rest)
	require.Contains(t, scrapeHistoryMetrics(set), `omnara_api_history_reservations{class="small"} 1`)
	require.Contains(t, scrapeHistoryMetrics(set),
		fmt.Sprintf(`omnara_api_history_delivery_bytes{class="small"} %d`, page.Body.Len()))
	resumePage()
	require.Contains(t, scrapeHistoryMetrics(set), `omnara_api_history_delivery_bytes{class="small"} 0`)
	require.True(t, page.deadline.IsZero())
	require.Equal(t, strconv.Itoa(page.Body.Len()), page.Result().Header.Get("Content-Length"))
	server.smallHistory.included = int64(page.Body.Len() * 3 / 2)
	require.True(t, server.smallHistory.bytes.TryAcquire(historyExtraBytes))
	require.Equal(t, http.StatusOK, get("/events").Code)
	rejected := performRequest(api, mcpRequest(historyCall(5)))
	require.Contains(t, rejected.Body.String(), "history capacity exhausted")
	server.smallHistory.bytes.Release(historyExtraBytes)
	require.Contains(t, performRequest(api, mcpRequest(historyCall(6))).Body.String(), "next_after_sequence")
}

func TestBulkHistoryLeavesRoomForAnotherOrganizationDuringSlowDownloads(t *testing.T) {
	t.Parallel()
	pool := openIntegrationDB(t, t.Context())
	store := newIntegrationStore(pool)
	set := metrics.New()
	server := mustNewServer(t, store, WithHistoryMetrics(set))
	api := server.Handler()
	handler := newIntegrationHTTPHandler(api, pool, store)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	request := func(seed string) *http.Request {
		project := bootstrapPublicHTTPProject(t, handler, seed)
		launch := launchPublicHTTPAgent(t, handler, project, seed, project.AdminToken, http.StatusCreated)
		agent := testutil.RequireType[map[string]any](t, launch["agent"])
		path := project.ProjectPath + "/agents/" + testutil.RequireType[string](t, agent["id"]) + "/turns?limit=50"
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer "+project.AdminToken)
		return r
	}
	var finish []func()
	for _, r := range []*http.Request{request("first"), request("second")} {
		for range 8 {
			_, resume := blockHistoryFlush(t, api, r.Clone(ctx))
			finish = append(finish, resume)
		}
		limited := performRequest(handler, r.Clone(ctx))
		require.Equal(t, http.StatusTooManyRequests, limited.Code)
		require.Equal(t, "1", limited.Header().Get("Retry-After"))
	}
	require.Equal(t, http.StatusOK, performRequest(handler, request("third")).Code)
	body := scrapeHistoryMetrics(set)
	require.Contains(t, body, `omnara_api_history_reservations{class="bulk"} 16`)
	require.Contains(t, body, `omnara_api_history_delivering{class="bulk"} 16`)
	require.Contains(t, body, `omnara_api_history_active_builds{class="bulk"} 0`)
	require.Contains(t, body, `omnara_api_history_wait_seconds_count{class="bulk",stage="queue"} 17`)
	require.Contains(t, body, `omnara_api_history_wait_seconds_count{class="bulk",stage="encoder"} 17`)
	require.Contains(t, body, `omnara_api_history_rejections_total{class="bulk",reason="organization"} 2`)
	for _, resume := range finish {
		resume()
	}
	body = scrapeHistoryMetrics(set)
	require.Contains(t, body, `omnara_api_history_reservations{class="bulk"} 0`)
	require.Contains(t, body, `omnara_api_history_delivering{class="bulk"} 0`)
}

func TestHistoryBytePaginationPreservesLargeEvents(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	server := mustNewServer(t, store)
	api := server.Handler()
	handler := newIntegrationHTTPHandler(api, pool, store)
	project := bootstrapPublicHTTPProject(t, handler, "large-history")
	launch := launchPublicHTTPAgent(t, handler, project, "large-history", project.AdminToken, http.StatusCreated)
	agent := testutil.RequireType[map[string]any](t, launch["agent"])
	id := testutil.RequireType[string](t, agent["id"])
	agentID := mustPublicHTTPID(t, publicid.KindAgent, id)
	path := project.ProjectPath + "/agents/" + id
	runtime, call := claimHTTPModelCallForAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		executionstore.AgentRecord{ID: agentID})
	identity := loadModelCallProviderIdentityForHTTPTest(t, ctx, store, project.ProjectUUID, call.Context)
	const mib = 1024 * 1024
	text := strings.Repeat("<&", 3*mib/2)
	tool := model.ResponsePart{
		Type: model.ResponsePartTypeToolCall, ProviderCallID: "call_write", ToolName: "write",
		ToolInput: json.RawMessage(`{"content":"` + strings.Repeat("x", 3*mib/2) + `"}`),
	}
	response, err := model.NewResponseEnvelopeForStorage(identity.Slug, identity.APIFormat, identity.APIVariant,
		model.Response{
			ID: "oversized", StopReason: model.StopReasonToolUse,
			Content: []model.ResponsePart{{Type: "text", Text: text}, tool},
		})
	require.NoError(t, err)
	_, calls, err := store.Execution().RecordToolCallSourceAndCompleteContext(ctx,
		executionstore.RecordToolCallSourceAndCompleteContextInput{
			ProjectID: project.ProjectUUID, AgentID: agentID, RuntimeLockID: runtime.ID,
			ModelCallContextID: call.Context.ID, ProviderResponse: response,
			ToolCallBindings: []executionstore.ToolCallBindingInput{{
				ProviderCallID: tool.ProviderCallID, Type: toolcatalog.ToolTypeCustom,
			}},
		})
	require.NoError(t, err)
	require.Len(t, calls, 1)

	get := func(suffix string) map[string]any {
		return requestJSONWithHeaders(t, handler, http.MethodGet, path+suffix, "", "", http.StatusOK,
			authHeaders(project.AdminToken))
	}
	first := get("/events?limit=500")
	require.Equal(t, true, first["has_more"])
	require.EqualValues(t, 2, first["next_after_sequence"])
	last := get("/events?after_sequence=2")
	require.Equal(t, false, last["has_more"])
	require.EqualValues(t, 3, last["next_after_sequence"])
	data := testutil.RequireType[[]any](t, last["data"])
	require.Len(t, data, 1)
	output := testutil.RequireType[map[string]any](t, data[0])
	require.True(t, publicEventContainsText(output, text))
	callID, err := publicid.Encode(publicid.KindToolCall, calls[0].ID)
	require.NoError(t, err)
	require.True(t, publicEventContainsToolCall(output, callID))
	latest := get("/events?before_sequence=0")
	require.EqualValues(t, 3, latest["next_before_sequence"])
	require.Nil(t, get("/events?before_sequence=3")["next_before_sequence"])
	overflow := server.smallHistory.bytes
	held := int64(historyExtraBytes - mib)
	require.True(t, overflow.TryAcquire(held))
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, path+"/turns?limit=1", nil)
	req.Header.Set("Authorization", "Bearer "+project.AdminToken)
	blocked, resume := blockHistoryFlush(t, api, req)
	require.Less(t, blocked.Body.Len(), 3*len(text))
	busy := httptest.NewRequestWithContext(ctx, http.MethodGet, path+"/turns?limit=100", nil)
	busy.Header = req.Header.Clone()
	result := performRequest(handler, busy)
	require.Equal(t, http.StatusServiceUnavailable, result.Code)
	require.Equal(t, "1", result.Header().Get("Retry-After"))
	require.EqualValues(t, 2, get("/events?limit=500")["next_after_sequence"])
	resume()
	turns := get("/turns?limit=100")
	overflow.Release(held)
	require.EqualValues(t, 2, turns["next_before_turn_sequence"])
	turnID := testutil.RequireType[string](t, output["turn_id"])
	sequences := pageThroughTurnEventSequences(t, handler, path+"/turns/"+turnID+"/events", project.AdminToken, 500)
	require.Equal(t, []int64{3, 2}, sequences)
	requireHistoryReplay(t, handler, path, project.AdminToken, 3)
	require.True(t, overflow.TryAcquire(historyExtraBytes))
	overflow.Release(historyExtraBytes)
}

func requireHistoryReplay(t *testing.T, handler http.Handler, path, token string, last int) {
	t.Helper()
	server := httptest.NewServer(handler)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path+"/events/stream", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := server.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	require.Equal(t, http.StatusOK, res.StatusCode)
	scan := bufio.NewScanner(res.Body)
	scan.Buffer(nil, 2*executionstore.HistoryPagePayloadBytes)
	for seq := 1; seq <= last; seq++ {
		for {
			require.True(t, scan.Scan(), "missing event %d: %v", seq, scan.Err())
			if strings.HasPrefix(scan.Text(), "id: ") {
				break
			}
		}
		require.Equal(t, fmt.Sprintf("id: %d", seq), scan.Text())
		require.True(t, scan.Scan())
		require.True(t, strings.HasPrefix(scan.Text(), "event: "))
		require.True(t, scan.Scan())
		data, ok := bytes.CutPrefix(scan.Bytes(), []byte("data: "))
		require.True(t, ok && json.Valid(data), "missing or incomplete data for event %d", seq)
		require.True(t, scan.Scan())
		require.Empty(t, scan.Bytes())
	}
}

func TestBulkHistoryAdmissionAndLiveTail(t *testing.T) {
	t.Parallel()
	pool := openIntegrationDB(t, t.Context())
	store := newIntegrationStore(pool)
	set := metrics.New()
	server := mustNewServer(t, store, WithHistoryMetrics(set))
	server.bulkHistory.perOrg, server.bulkHistory.total, server.bulkHistory.wait = 1, 3, 10*time.Millisecond
	handler := newIntegrationHTTPHandler(server.Handler(), pool, store)
	project := bootstrapPublicHTTPProject(t, handler, "replay")
	launch := launchPublicHTTPAgent(t, handler, project, "replay", project.AdminToken, http.StatusCreated)
	agent := testutil.RequireType[map[string]any](t, launch["agent"])
	agentID := testutil.RequireType[string](t, agent["id"])
	path := project.ProjectPath + "/agents/" + agentID
	config := agent["current_config_id"]
	for i := range defaultEventPageLimit + 1 {
		source := fmt.Sprintf("instruction: Step %d\nmodel:\n  provider_config: openai-prod\n  name: gpt-test\n", i)
		body := integrationHTTPJSON(t, map[string]any{
			"source_format": "yaml", "source": source, "expected_current_config_id": config,
		})
		updated := requestJSONWithHeaders(t, handler, http.MethodPost, path+"/config", body,
			fmt.Sprintf("step-%d", i), http.StatusOK, authHeaders(project.AdminToken))
		config = testutil.RequireType[map[string]any](t, updated["agent_config"])["id"]
	}
	headers := authHeaders(project.AdminToken)
	held, err := server.bulkHistory.reserve(&historyStats{}, project.OrgUUID)
	require.NoError(t, err)
	checkGrowingHistory(t, server, project, agentID)
	require.Contains(t, scrapeHistoryMetrics(set), `omnara_api_history_rejections_total{class="live",reason="memory"} 1`)
	turns := requestJSONWithHeaders(t, handler, http.MethodGet, path+"/turns?limit=1", "", "", http.StatusOK, headers)
	turnData := testutil.RequireType[[]any](t, turns["data"])
	require.Len(t, turnData, 1)
	newest := testutil.RequireType[map[string]any](t, turnData[0])
	turnPath := "/turns/" + testutil.RequireType[string](t, newest["id"])
	tracePath := path + turnPath + "/trace"
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	get := func(url string) *http.Request {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		r.Header.Set("Authorization", "Bearer "+project.AdminToken)
		return r
	}
	limited := performRequest(handler, get(tracePath))
	require.Equal(t, http.StatusTooManyRequests, limited.Code)
	require.Equal(t, "1", limited.Header().Get("Retry-After"))
	for _, suffix := range []string{
		"/events?limit=500", "/events?before_sequence=0&limit=500", "/events/stream",
		"/turns?limit=50", turnPath + "/events?limit=500",
	} {
		requestJSONWithHeaders(t, handler, http.MethodGet, path+suffix, "", "", http.StatusTooManyRequests, headers)
	}
	for _, suffix := range []string{
		"/events?limit=500&after_sequence=2", "/events?limit=500&before_sequence=101", turnPath + "/events?limit=100",
	} {
		requestJSONWithHeaders(t, handler, http.MethodGet, path+suffix, "", "", http.StatusOK, headers)
	}
	held.release()
	server.bulkHistory.included = 0
	oversized, err := server.smallHistory.reserve(&historyStats{}, uuid.New())
	require.NoError(t, err)
	require.NoError(t, oversized.reserveBytes(2*historyExtraBytes))
	require.Equal(t, http.StatusServiceUnavailable, performRequest(handler, get(tracePath)).Code)
	oversized.release()
	require.Contains(t, scrapeHistoryMetrics(set), `omnara_api_history_rejections_total{class="bulk",reason="memory"} 1`)
	trace, finishTrace := blockHistoryFlush(t, server.Handler(), get(tracePath))
	requestJSONWithHeaders(t, handler, http.MethodGet, path+"/events?limit=500", "", "",
		http.StatusTooManyRequests, headers)
	finishTrace()
	require.Equal(t, http.StatusOK, trace.Code)
	require.Contains(t, trace.Body.String(), "resourceSpans")
	require.True(t, server.bulkHistory.bytes.TryAcquire(historyExtraBytes))
	server.bulkHistory.bytes.Release(historyExtraBytes)
	server.bulkHistory.included = executionstore.HistoryPagePayloadBytes

	holdBoth := func() func() {
		first := holdHistoryRead(t, server.bulkHistory, uuid.New())
		second := holdHistoryRead(t, server.bulkHistory, uuid.New())
		return func() { first.release(); second.release() }
	}
	release := holdBoth()
	busy := performRequest(handler, get(path+"/events/stream"))
	require.Equal(t, http.StatusServiceUnavailable, busy.Code)
	require.Equal(t, "1", busy.Header().Get("Retry-After"))
	require.Contains(t, busy.Body.String(), `"code":"service_unavailable"`)
	require.NotContains(t, busy.Body.String(), ": ok")
	release()

	interrupted, resume := blockHistoryFlush(t, server.Handler(), get(path+"/events/stream"))
	release = holdBoth()
	resume()
	require.Equal(t, http.StatusOK, interrupted.Code)
	require.Contains(t, interrupted.Body.String(), "id: 100\n")
	require.Contains(t, interrupted.Body.String(), "event: error\n")
	require.Contains(t, interrupted.Body.String(), `"code":"service_unavailable"`)
	require.Contains(t, interrupted.Body.String(), "retry: 1000\nevent: error\n")
	require.Contains(t, scrapeHistoryMetrics(set), `omnara_api_history_rejections_total{class="bulk",reason="timeout"} 2`)
	release()

	requireHistoryReplay(t, handler, path, project.AdminToken, int(defaultEventPageLimit)+2)
	require.Eventually(t, func() bool {
		server.bulkHistory.mu.Lock()
		defer server.bulkHistory.mu.Unlock()
		return server.bulkHistory.outstanding == 0
	}, time.Second, time.Millisecond)
	requestJSONWithHeaders(t, handler, http.MethodGet, path+"/events?limit=500", "", "", http.StatusOK, headers)
}

type streamFlushRecorder struct {
	*httptest.ResponseRecorder
	onFlush func()
}

func (w streamFlushRecorder) Flush() {
	w.ResponseRecorder.Flush()
	w.onFlush()
}

func checkGrowingHistory(t *testing.T, server *Server, project publicHTTPProject, id string) {
	t.Helper()
	agentID := mustPublicHTTPID(t, publicid.KindAgent, id)
	parent, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	owner := identitystore.ProjectRecord{ID: project.ProjectUUID}
	agent := executionstore.AgentRecord{ID: agentID, OrgID: project.OrgUUID, NextEventSequence: 2}
	ctx := withAgentScope(parent, identitystore.OrgRecord{ID: project.OrgUUID}, owner, agent)
	api := strictOpenAPIServer{server: server}
	limit := int32(500)
	forward, err := api.ListEvents(ctx, openapi.ListEventsRequestObject{Params: openapi.ListEventsParams{Limit: &limit}})
	require.NoError(t, err)
	backward, err := api.ListEvents(ctx, openapi.ListEventsRequestObject{
		Params: openapi.ListEventsParams{Limit: &limit, BeforeSequence: int64Ptr(0)},
	})
	require.NoError(t, err)
	check := func(visit func(http.ResponseWriter) error, cursor string, want float64) {
		t.Helper()
		w := httptest.NewRecorder()
		require.NoError(t, visit(w))
		body := decodeJSONBody(t, w)
		require.Len(t, body["data"], int(defaultEventPageLimit))
		require.True(t, testutil.RequireType[bool](t, body["has_more"]))
		require.Equal(t, want, body[cursor])
	}
	check(forward.VisitListEventsResponse, "next_after_sequence", 100)
	check(backward.VisitListEventsResponse, "next_before_sequence", 3)

	stream := httptest.NewRecorder()
	buf, logger := newRequestEventCapture()
	ctx, event := logpkg.Start(logpkg.WithLogger(ctx, logger), "http.request")
	server.streamAgentEvents(stream, httptest.NewRequestWithContext(ctx, http.MethodGet, "/events/stream", nil),
		owner, agent, 0, false)
	event.Done(ctx)
	require.Contains(t, stream.Body.String(), "id: 100\n")
	require.NotContains(t, stream.Body.String(), "id: 101\n")
	require.Contains(t, stream.Body.String(), "service_unavailable", "subsequent batches need bulk capacity")
	record := decodeRequestEvent(t, buf)
	require.Equal(t, "bulk", record["history.class"])
	require.Contains(t, record, "history.delivery_ms", "the first batch was delivered before bulk admission failed")

	agent.NextEventSequence = 1
	stream = httptest.NewRecorder()
	buf, logger = newRequestEventCapture()
	ctx, event = logpkg.Start(logpkg.WithLogger(parent, logger), "http.request")
	var estimate int64
	page := executionstore.HistoryPageRequest{
		Limit: defaultEventPageLimit,
		ReserveBytes: func(size int64) error {
			estimate = size
			return nil
		},
	}
	_, err = server.store.Execution().ListAgentEventsForRead(parent, owner.ID, agent.ID, 0, page)
	require.NoError(t, err)
	require.Positive(t, estimate)
	budget := server.liveEvents.bytes
	require.True(t, budget.TryAcquire(historyExtraBytes-estimate))
	var released bool
	writer := streamFlushRecorder{stream, func() {
		if strings.Contains(stream.Body.String(), "event: error") {
			released = budget.TryAcquire(estimate)
		}
	}}
	server.streamAgentEvents(writer, httptest.NewRequestWithContext(ctx, http.MethodGet, "/events/stream", nil),
		owner, agent, 0, false)
	require.True(t, released, "release the estimate before flushing the error frame")
	budget.Release(historyExtraBytes)
	event.Done(ctx)
	record = decodeRequestEvent(t, buf)
	require.Equal(t, "live", record["history.class"])
	require.Equal(t, "memory", record["history.rejected"])
	require.Contains(t, stream.Body.String(), "service_unavailable")
	require.NotContains(t, stream.Body.String(), "id: 1\n", "the first live batch must reserve space before delivery")
}
