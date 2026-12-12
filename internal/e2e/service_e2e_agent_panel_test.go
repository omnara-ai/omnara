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
	const usageTarget = `link "Usage" href=/usage [e1]`
	var requests atomic.Int64
	fail := failServiceE2EModelRequest(t)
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
			writeOpenAIFunctionCall(w, fail, "resp_unanswered", "unanswered", "dashboard_click",
				map[string]any{"target": usageTarget})
		case 2:
			if !requestContainsToolResult(body, "unanswered", "No result was submitted within 5 seconds.") {
				t.Error("a click with no dashboard to answer did not time out")
			}
			writeOpenAIMessage(w, fail, "done", "Done.")
		default:
			t.Error("unexpected additional model request")
			http.Error(w, "unexpected request", http.StatusInternalServerError)
			return
		}
	}))
	defer model.Close()
	worker := env.startWorker(t, ctx, project.projectID,
		serviceWorkerOptions{ProviderConfig: "openai-prod", BaseURL: model.URL, LogLevel: "info"})
	env.startMaintenance(t, ctx)
	project.createInput(t, ctx, agentID, "Show me the usage page.\n\nWhat the user sees:\n"+usageTarget)
	waitForServiceE2ECondition(t, ctx, func() (bool, string) {
		return requests.Load() == 2, fmt.Sprintf("requests=%d: %s", requests.Load(), worker.logExcerpt())
	})
	interactions := env.requestJSON(t, ctx, "GET", project.projectPath+"/agents/"+agentID+"/interactions",
		nil, "", project.adminToken, 200)
	require.Empty(t, testutil.RequireType[[]any](t, interactions["data"]), "no tool asks for approval")
	var machines int
	require.NoError(t, env.db.QueryRow(ctx, `SELECT count(*) FROM machines`).Scan(&machines))
	require.Zero(t, machines)
}
