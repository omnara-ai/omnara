//go:build integration

package httpapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

// Both endpoints that open a turn must read the traceparent through the
// generated binding, which rejects a header sent as several fields.
func TestTraceParentHeaderReachesStoredInputsHTTP(t *testing.T) {
	ctx := t.Context()
	handler, pool := newMediaIntegrationHandler(t, ctx)
	project := bootstrapPublicHTTPProject(t, handler, "trace-context")
	profile := createPublicHTTPAgent(t, handler, project, "trace-context", project.AdminToken)
	profileID := testutil.RequireType[string](t, profile["id"])
	const traceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

	post := func(path, body string, traceParents ...string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+project.AdminToken)
		for _, value := range traceParents {
			request.Header.Add(traceParentHeader, value)
		}
		// A tracestate is accepted and not kept, however many fields carry it.
		request.Header.Add("Tracestate", "vendor=a")
		request.Header.Add("Tracestate", "other=b")
		response := performRequest(handler, request)
		require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
		return response
	}
	// The stored traceparent of the agent's content input with the given text.
	stored := func(text string) (traceParent *string) {
		require.NoError(t, pool.QueryRow(ctx, `
			SELECT input.trace_parent
			FROM agent_inputs input
			JOIN content_blocks block ON block.owner_agent_input_id = input.id
			WHERE block.text_content = $1`, text).Scan(&traceParent))
		return traceParent
	}

	launchBody := func(message string) string {
		return `{"profile":"` + profileID + `","message":"` + message + `"}`
	}
	launched := post(project.ProjectPath+"/agents", launchBody("launch single"), traceParent)
	require.Equal(t, traceParent, *stored("launch single"))

	post(project.ProjectPath+"/agents", launchBody("launch repeated"), traceParent, traceParent)
	require.Nil(t, stored("launch repeated"))

	envelope := decodeJSONBody(t, launched)
	agentID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, envelope["agent"])["id"])
	inputs := project.ProjectPath + "/agents/" + agentID + "/inputs"
	inputBody := func(text string) string {
		return `{"content_blocks":[{"type":"text","text":"` + text + `"}]}`
	}
	post(inputs, inputBody("input single"), traceParent)
	require.Equal(t, traceParent, *stored("input single"))

	post(inputs, inputBody("input repeated"), traceParent, traceParent)
	require.Nil(t, stored("input repeated"))
}
