//go:build integration && servicee2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestServiceE2EAssistantDashboardTools(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	env := newDaemonOnlyServiceE2EEnvironment(t, ctx, "assistant-panel")
	env.startAPI(t, ctx)
	project := env.bootstrapProjectViaAPI(t, ctx, "assistant-panel", "openai-prod", "service-e2e-local")
	grants := env.requestJSON(t, ctx, "GET", project.projectPath+"/model-grants", nil, "", project.adminToken, 200)
	var modelID string
	for _, item := range testutil.RequireType[[]any](t, grants["data"]) {
		model := testutil.RequireType[map[string]any](t, testutil.RequireType[map[string]any](t, item)["model"])
		if model["provider_config"] == "openai-prod" && model["name"] == "service-e2e-local" {
			modelID = testutil.RequireType[string](t, model["id"])
			break
		}
	}
	require.NotEmpty(t, modelID)
	created := env.requestBrowserJSON(t, ctx, "POST", "/api/v1/orgs/"+project.orgID+"/assistant-agents",
		map[string]any{
			"project_id": project.projectID, "model_id": modelID,
		}, "", project.adminSession, project.adminCSRF, 200)
	agentID := testutil.RequireType[string](t, created["agent_id"])
	agentUUID := mustDecodeServiceE2EPublicID(t, publicid.KindAgent, agentID)
	var requests atomic.Int64
	const openedPage = "It opened /models."
	const pointed = "The user can see it marked."
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode model request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var name, callID string
		var arguments any
		switch requests.Add(1) {
		case 1:
			tools := string(mustJSON(body["tools"]))
			for _, name := range []string{"dashboard_click", "dashboard_point_at"} {
				if !strings.Contains(tools, name) {
					t.Errorf("missing %s from model request", name)
				}
			}
			if strings.Contains(tools, "mcp__omnara") {
				t.Error("assistant was given an Omnara API tool")
			}
			name, callID, arguments = "dashboard_click", "click", map[string]any{"target": "Models"}
		case 2:
			if !requestContainsToolResult(body, "click", openedPage) {
				t.Error("the dashboard's answer did not reach the assistant")
			}
			name, callID, arguments = "dashboard_point_at", "point", map[string]any{"target": "New provider"}
		case 3:
			if !requestContainsToolResult(body, "point", pointed) {
				t.Error("the dashboard's answer to pointing did not reach the assistant")
			}
			name, callID, arguments = "dashboard_click", "unanswered", map[string]any{"target": "Usage"}
		case 4:
			if !requestContainsToolResult(body, "unanswered", "No result was submitted within 5 seconds.") {
				t.Error("a click with no dashboard to answer did not time out")
			}
			_, _ = w.Write([]byte(`{"id":"done","status":"completed","output":[{"id":"message",` +
				`"type":"message","content":[{"type":"output_text","text":"Done."}]}],` +
				`"usage":{"input_tokens":10,"output_tokens":5}}`))
			return
		default:
			t.Error("unexpected additional model request")
			http.Error(w, "unexpected request", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(mustJSON(map[string]any{
			"id": "response_" + callID, "status": "completed",
			"output": []map[string]any{{
				"id": "fc_" + callID, "type": "function_call", "call_id": callID,
				"name": name, "arguments": string(mustJSON(arguments)),
			}}, "usage": map[string]any{"input_tokens": 10, "output_tokens": 5},
		}))
	}))
	defer model.Close()
	worker := env.startWorker(t, ctx, project.projectID,
		serviceWorkerOptions{ProviderConfig: "openai-prod", BaseURL: model.URL, LogLevel: "info"})
	env.startMaintenance(t, ctx)
	project.createInput(t, ctx, agentID, "Show me how to add a model provider.")
	for _, answered := range [][2]string{{"dashboard_click", openedPage}, {"dashboard_point_at", pointed}} {
		name, answer := answered[0], answered[1]
		var call uuid.UUID
		waitForServiceE2ECondition(t, ctx, func() (bool, string) {
			err := env.db.QueryRow(ctx, `SELECT id FROM tool_calls
                WHERE agent_id=$1 AND name=$2 AND state='ready'`, agentUUID, name).Scan(&call)
			return err == nil, "assistant did not call " + name + ": " + worker.logExcerpt()
		})
		callID, err := publicid.Encode(publicid.KindToolCall, call)
		require.NoError(t, err)
		env.requestBrowserJSON(t, ctx, "POST", project.projectPath+"/agents/"+agentID+"/tool-calls/"+callID+"/result",
			map[string]any{
				"outcome":        "succeeded",
				"content_blocks": []map[string]string{{"type": "text", "text": answer}},
			}, "", project.adminSession, project.adminCSRF, 201)
	}
	waitForServiceE2ECondition(t, ctx, func() (bool, string) {
		return requests.Load() == 4, fmt.Sprintf("requests=%d: %s", requests.Load(), worker.logExcerpt())
	})
	interactions := env.requestJSON(t, ctx, "GET", project.projectPath+"/agents/"+agentID+"/interactions",
		nil, "", project.adminToken, 200)
	require.Empty(t, testutil.RequireType[[]any](t, interactions["data"]), "no tool asks for approval")
	var machines int
	require.NoError(t, env.db.QueryRow(ctx, `SELECT count(*) FROM machines`).Scan(&machines))
	require.Zero(t, machines)
}
