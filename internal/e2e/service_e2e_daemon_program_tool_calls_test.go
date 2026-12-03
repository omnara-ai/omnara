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

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/testutil"
)

func TestServiceE2EDaemonProgramToolCalls(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	const seed = "daemon-program-tool-calls"
	env := newServiceE2EEnvironment(t, ctx, seed)
	api := env.startAPI(t, ctx)
	project := env.bootstrapProjectViaAPIWithTools(
		t, ctx, seed, "openai-prod", "service-e2e-local", "run_command", "storage_list",
	)
	machine := project.bootstrapDockerMachine(t, ctx, seed+"-machine")
	project.updateAgentProfileConfigWithMachine(
		t, ctx, seed+"-config", "openai-prod", "service-e2e-local", machine.machineName, "/work",
		[]string{"code_mode:", "  enabled: true", "tools:", "  run_command: {}",
			"  storage_list: {deferred: true}", "  big_report:", "    type: custom",
			"    description: Build a large report.", "    input_schema: {type: object}"}, nil,
	)
	agentID := project.createAgent(t, ctx)
	daemon := env.startDaemonContainer(t, ctx, machine.daemonToken, machine.workdir)
	waitForDaemonRuntime(t, ctx, env, project.orgID, machine.machineID)
	waitForDockerMachineOnline(t, ctx, env, project.orgID, machine.machineID)

	nonce := strings.ToUpper(strings.ReplaceAll(env.seed, "-", "_"))
	script := `omnarad call storage_list '{"pattern":"/artifacts"}'; echo "list_exit=$?"; ` +
		`"$OMNARA_BIN" call tool_search '{"pattern":"storage_l"}'; echo "search_exit=$?"; ` +
		`omnarad call --idempotency-key big-report big_report '{}' > /tmp/big1.json; echo "big_exit=$?"; ` +
		`omnarad call --idempotency-key big-report big_report '{}' > /tmp/big2.json; echo "big_again=$?"; ` +
		`echo "big_bytes=$(wc -c < /tmp/big1.json | tr -d ' ')"; echo "big_head=$(head -c 9 /tmp/big1.json)"; ` +
		`cmp -s /tmp/big1.json /tmp/big2.json && echo big_same`
	bigRows := strings.Repeat("a", daemonprotocol.MaxMessageBytes-200)
	bigOutput := fmt.Sprintf("big_bytes=%d", len(`{"rows":""}`)+len(bigRows)+1)
	var requestCount atomic.Int64
	modelFailures := make(chan string, 1)
	failModelRequest := func(w http.ResponseWriter, status int, format string, args ...any) {
		message := fmt.Sprintf(format, args...)
		select {
		case modelFailures <- message:
		default:
		}
		http.Error(w, message, status)
	}
	openai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			failModelRequest(w, http.StatusBadRequest, "decode OpenAI request: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch step := requestCount.Add(1); step {
		case 1:
			writeOpenAIFunctionCall(w, failModelRequest, "resp_script", "call_script", "run_command", map[string]any{
				"command": script, "shell": "sh", "cwd": "/work", "wait_ms": 30000,
			})
		case 2:
			result, ok := fakeModelProcessResult(w, body, failModelRequest, "call_script")
			if !ok {
				return
			}
			if result.State != "exited" || !strings.Contains(result.Output, "list_exit=0") ||
				!strings.Contains(result.Output, `"entries"`) || !strings.Contains(result.Output, "search_exit=0") ||
				!strings.Contains(result.Output, `"name":"storage_list"`) ||
				!strings.Contains(result.Output, "big_exit=0") || !strings.Contains(result.Output, "big_again=0") ||
				!strings.Contains(result.Output, bigOutput) || !strings.Contains(result.Output, "big_same") ||
				!strings.Contains(result.Output, `big_head={"rows":"`) {
				failModelRequest(w, http.StatusBadRequest, "script result = %+v", result)
				return
			}
			writeOpenAIMessage(w, failModelRequest, "resp_done", "DONE_"+nonce)
		default:
			failModelRequest(w, http.StatusTeapot, "unexpected OpenAI request %d: %s", step, mustJSONString(body))
		}
	}))
	defer openai.Close()

	project.createInput(t, ctx, agentID, "list my files from a script")
	project.startPermissionAutoApprover(t, ctx, agentID)
	worker := env.startWorker(t, ctx, project.projectID, serviceWorkerOptions{
		ProviderConfig: "openai-prod",
		BaseURL:        openai.URL,
	})
	projectUUID := mustDecodeServiceE2EPublicID(t, publicid.KindProject, project.projectID)
	agentUUID := mustDecodeServiceE2EPublicID(t, publicid.KindAgent, agentID)
	agentPath := project.projectPath + "/agents/" + agentID
	var bigReportID string
	waitForServiceE2ECondition(t, ctx, func() (bool, string) {
		listed := env.requestJSON(t, ctx, http.MethodGet, agentPath+"/tool-calls?type=custom&state=ready", nil, "",
			project.adminToken, http.StatusOK)
		items := testutil.RequireType[[]any](t, listed["data"])
		if len(items) != 1 {
			return false, fmt.Sprintf("waiting for the custom call; api=%s worker=%s daemon=%s",
				api.logExcerpt(), worker.logExcerpt(), daemon.logExcerpt())
		}
		bigReportID = testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, items[0])["id"])
		return true, ""
	})
	env.requestJSON(t, ctx, http.MethodPost, agentPath+"/tool-calls/"+bigReportID+"/result", map[string]any{
		"outcome": "succeeded",
		"content_blocks": []any{
			map[string]any{"type": "structured_data", "value": map[string]any{"rows": bigRows}},
			map[string]any{"type": "media", "media_type": "text/plain", "data": "cmVwb3J0IGFwcGVuZGl4Cg=="},
		},
	}, "", project.adminToken, http.StatusCreated)
	waitForServiceE2ECondition(t, ctx, func() (bool, string) {
		select {
		case failure := <-modelFailures:
			t.Fatalf("fake model assertion failed: %s", failure)
		default:
		}
		var count int
		if err := env.db.QueryRow(ctx, `
SELECT count(*)
FROM agent_events event
JOIN content_blocks block ON block.agent_id = event.agent_id AND block.owner_model_output_id = event.model_output_id
WHERE event.agent_id = $1 AND event.event_kind = 'model_output'
  AND block.block_kind = 'text' AND block.text_content = $2`,
			agentUUID, "DONE_"+nonce,
		).Scan(&count); err != nil {
			return false, err.Error()
		}
		return count == 1, fmt.Sprintf("script did not finish; requests=%d api=%s worker=%s daemon=%s",
			requestCount.Load(), api.logExcerpt(), worker.logExcerpt(), daemon.logExcerpt())
	})
	var children, childEvents int
	var outcome string
	if err := env.db.QueryRow(ctx, `
SELECT count(*), coalesce(min(result.outcome), '')
FROM tool_calls child
JOIN tool_calls parent ON parent.agent_id = child.agent_id AND parent.id = child.parent_tool_call_id
JOIN agents agent ON agent.id = child.agent_id
LEFT JOIN tool_call_results result ON result.agent_id = child.agent_id AND result.tool_call_id = child.id
WHERE agent.project_id = $1 AND child.agent_id = $2 AND child.caller = 'program'
  AND parent.name = 'run_command' AND child.name = 'storage_list'`,
		projectUUID, agentUUID).Scan(&children, &outcome); err != nil {
		t.Fatal(err)
	}
	if children != 1 || outcome != "succeeded" {
		t.Fatalf("program tool calls = %d outcome %q, want one succeeded storage_list child", children, outcome)
	}
	if err := env.db.QueryRow(ctx, `
SELECT count(*)
FROM agent_events event
JOIN tool_call_results result ON result.agent_id = event.agent_id AND result.id = event.tool_call_result_id
JOIN tool_calls call ON call.agent_id = result.agent_id AND call.id = result.tool_call_id
WHERE event.agent_id = $1 AND call.caller = 'program'`, agentUUID).Scan(&childEvents); err != nil {
		t.Fatal(err)
	}
	if childEvents != 0 {
		t.Fatalf("program tool calls wrote %d agent events, want none", childEvents)
	}
	var reports int
	if err := env.db.QueryRow(ctx, `
SELECT count(*) FROM tool_calls call
JOIN tool_call_results result ON result.agent_id = call.agent_id AND result.tool_call_id = call.id
WHERE call.agent_id = $1 AND call.caller = 'program' AND call.name = 'big_report' AND result.outcome = 'succeeded'`,
		agentUUID).Scan(&reports); err != nil {
		t.Fatal(err)
	}
	if reports != 1 {
		t.Fatalf("big_report program calls = %d, want the rerun to reuse the one saved result", reports)
	}
	if got := requestCount.Load(); got != 2 {
		t.Fatalf("fake model saw %d requests, want 2", got)
	}
}
