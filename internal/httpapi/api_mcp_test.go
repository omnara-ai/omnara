package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/httpapi/apimcp"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/observability/metrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAPIDispatchEmitsRequestEvent(t *testing.T) {
	t.Parallel()
	set := metrics.New()
	buf, log := newRequestEventCapture()
	server, err := New(log, nil, WithAPIRequestRecorder(metrics.NewAPIRequestRecorder(set)),
		WithAgentEventWakeupSubscriber(noopAgentNotificationSubscriber{}),
		WithAgentToolCallUpdateSubscriber(noopAgentNotificationSubscriber{}),
		WithAgentStreamDeltaSubscriber(noopAgentNotificationSubscriber{}))
	require.NoError(t, err, "create server")
	t.Cleanup(server.Close)
	server.Handler()

	request := httptest.NewRequest(http.MethodGet, openAPIBasePath+"/orgs", nil)
	request = request.WithContext(apimcp.ContextWithToolCall(request.Context(),
		apimcp.ToolCall{Tool: "orgs_list", OperationID: "ListOrganizations"}))
	recorder := httptest.NewRecorder()
	server.dispatchAPIRequest(recorder, request)

	requireAPIRequestMetric(t, set, `non_stream_request_duration_seconds_count{kind="http",status_class="4xx"} 0`)
	require.Equal(t, http.StatusForbidden, recorder.Code, "status")
	event := decodeRequestEvent(t, buf)
	want := map[string]any{
		"event.name":           "http.request",
		"http.method":          http.MethodGet,
		"http.path":            openAPIBasePath + "/orgs",
		"http.status_code":     float64(http.StatusForbidden),
		"mcp.tool":             "orgs_list",
		"openapi.operation_id": "ListOrganizations",
		"level":                "warn",
	}
	for key, value := range want {
		if event[key] != value {
			t.Errorf("%s = %v, want %v", key, event[key], value)
		}
	}
}

func TestMCPSubscriptionTiming(t *testing.T) {
	t.Parallel()
	set := metrics.New()
	server := mustNewUnitServer(t, WithAPIRequestRecorder(metrics.NewAPIRequestRecorder(set)))
	handler := requestEventsWithTiming(server.log, server.recorder, nil, server.apiRequests)
	ts := httptest.NewServer(handler(apimcp.NewHandler(server.apiMCP)))
	defer ts.Close()
	client := ts.Client()
	client.Timeout = 5 * time.Second
	send := func(method, params string) *http.Response {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":{"_meta":{` +
			`"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
			`"io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"},` +
			`"io.modelcontextprotocol/clientCapabilities":{}}` + params + `}}`
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+apimcp.Path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", method)
		resp, err := client.Do(req)
		require.NoError(t, err)
		return resp
	}
	for _, tc := range []struct{ method, params string }{
		{"tools/list", ""},
		{"subscriptions/listen", `,"notifications":{}`},
	} {
		resp := send(tc.method, tc.params)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
	requireAPIRequestMetric(t, set, `stream_unopened_total{kind="mcp_subscription"} 1`)
	requireAPIRequestMetric(t, set, `non_stream_request_duration_seconds_count{kind="mcp",status_class="2xx"} 2`)
	resp := send("subscriptions/listen", `,"notifications":{"toolsListChanged":true}`)
	requireAPIRequestMetric(t, set, `streams_active{kind="mcp_subscription"} 1`)
	requireAPIRequestMetric(t, set, `stream_lifetime_seconds_count{kind="mcp_subscription"} 0`)
	require.NoError(t, resp.Body.Close())
	requireAPIRequestMetric(t, set, `stream_lifetime_seconds_count{kind="mcp_subscription"} 1`)
	requireAPIRequestMetric(t, set, `streams_active{kind="mcp_subscription"} 0`)
	requireAPIRequestMetric(t, set, `non_stream_request_duration_seconds_count{kind="mcp",status_class="2xx"} 2`)
}

func TestAPIMCPToolsMapToOperationPolicies(t *testing.T) {
	t.Parallel()
	spec, err := openapi.GetSpec()
	require.NoError(t, err, "load spec")
	specOperationIDs := make(map[string]string)
	for _, item := range spec.Paths.Map() {
		for _, op := range item.Operations() {
			specOperationIDs[strings.ToLower(op.OperationID)] = op.OperationID
		}
	}
	for _, tool := range apimcp.Tools {
		specOperationID, ok := specOperationIDs[strings.ToLower(tool.OperationID)]
		if !ok {
			t.Errorf("tool %q references unknown operation %q", tool.Name, tool.OperationID)
			continue
		}
		_, ok = openAPIOperationPolicies[operationID(specOperationID)]
		assert.True(t, ok, "tool %q operation %q has no policy", tool.Name, specOperationID)
	}
}
