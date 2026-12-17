package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/httpapi/apimcp"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAPIDispatchEmitsRequestEvent(t *testing.T) {
	t.Parallel()
	buf, log := newRequestEventCapture()
	server, err := New(log, nil, WithAgentEventWakeupSubscriber(noopAgentNotificationSubscriber{}),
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
