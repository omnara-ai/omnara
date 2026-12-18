//go:build integration && servicee2e && upgrade

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/bearertoken"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
)

const (
	historyTurn = iota + 1
	pendingTurn
	inFlightTurn
	toolRequest
	toolResult
	overlapTurn
	candidateTurn
	handoffTurn
	rollbackTurn
)

var upgradeInputs = [...]string{
	historyTurn:   "remember this before the upgrade",
	pendingTurn:   "leave a charge pending during the upgrade",
	inFlightTurn:  "begin the upgrade",
	toolRequest:   "list the artifacts",
	overlapTurn:   "process once while both releases are live",
	candidateTurn: "continue on the candidate",
	handoffTurn:   "record a cost for the previous release",
	rollbackTurn:  "continue after rollback",
}

func TestRollingUpgradeServices(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	t.Setenv("OMNARA_MODEL_PRICES_REFRESH_ENABLED", "false")
	for _, key := range []string{"OPENAI_API_KEY", "OPENROUTER_API_KEY", "ANTHROPIC_API_KEY"} {
		t.Setenv(key, "")
	}
	base := os.Getenv("OMNARA_UPGRADE_BASE")
	require.True(t, filepath.IsAbs(base), "expected an absolute release source path")
	pool := integrationdb.OpenUnmigratedPool(t, ctx)
	next := newServiceE2EEnvironmentWithOptions(t, ctx, "rolling-upgrade", false, pool)
	old := *next
	old.repoRoot = base
	old.releaseLabel = "released"
	next.releaseLabel = "candidate"
	require.NotEqual(t, next.repoRoot, old.repoRoot)
	for _, name := range []string{"api", "worker", "maintenance", "migrate"} {
		pkg := "./cmd/" + name
		require.NotEqual(t, serviceE2EBinary(t, ctx, base, name, pkg),
			serviceE2EBinary(t, ctx, next.repoRoot, name, pkg))
	}

	t.Log("Carry merged spend, a pending charge and an in-flight call across the upgrade")
	old.migrateForUpgrade(t, ctx)
	api := old.startAPI(t, ctx)
	ports := freePorts(t, 3)
	next.apiListenAddr = "127.0.0.1:" + ports[0]
	next.apiURL = "http://" + next.apiListenAddr
	next.apiMetricsListenAddr = "127.0.0.1:" + ports[1]
	next.apiMetricsURL = "http://" + next.apiMetricsListenAddr
	next.maintenanceListenAddr = "127.0.0.1:" + ports[2]
	next.maintenanceURL = "http://" + next.maintenanceListenAddr

	started, resume := make(chan struct{}), make(chan struct{})
	provider := upgradeModel(t, started, resume)
	t.Cleanup(provider.Close)
	project := old.upgradeProject(t, ctx, provider.URL)
	agentID := project.createAgent(t, ctx)
	projectID := mustDecodeServiceE2EPublicID(t, publicid.KindProject, project.projectID)
	profile := mustDecodeServiceE2EPublicID(t, publicid.KindAgentProfile, project.agentID)
	agent := mustDecodeServiceE2EPublicID(t, publicid.KindAgent, agentID)
	org := mustDecodeServiceE2EPublicID(t, publicid.KindOrganization, project.orgID)
	oldMaintenance := old.startMaintenanceWithInterval(t, ctx, "500ms")
	oldWorker := old.startWorker(t, ctx, project.projectID, serviceWorkerOptions{})
	checkSpend := func(attempts, calls int, pending ...int) {
		t.Helper()
		next.checkUpgradeSpend(t, ctx, org, projectID, profile, agent, attempts, calls, pending...)
	}
	waitForTurn := func(worker serviceProcess, calls int) {
		t.Helper()
		waitForServiceE2ETextOutput(t, ctx, next, projectID, agent, upgradeAnswer(calls), nil, worker)
		waitForServiceE2EAgentIdle(t, ctx, next, projectID, agent)
	}
	check := func(worker serviceProcess, calls int, active ...*serviceE2EEnvironment) {
		t.Helper()
		waitForTurn(worker, calls)
		for _, env := range active {
			env.waitForCostMerge(t, ctx, org)
			env.checkUpgradeHealth(t, ctx)
		}
		checkSpend(calls, calls)
	}
	project.createInput(t, ctx, agentID, upgradeInputs[historyTurn])
	check(oldWorker, historyTurn, &old)

	holdMerge, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = holdMerge.Rollback(ctx) }()
	_, err = holdMerge.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('hourly_model_costs', 0))")
	require.NoError(t, err)
	project.createInput(t, ctx, agentID, upgradeInputs[pendingTurn])
	waitForTurn(oldWorker, pendingTurn)
	old.checkUpgradeHealth(t, ctx)
	checkSpend(pendingTurn, pendingTurn, pendingTurn)
	project.createInput(t, ctx, agentID, upgradeInputs[inFlightTurn])
	select {
	case <-started:
	case <-time.After(45 * time.Second):
		t.Fatalf("old worker never reached the mock provider: %s", oldWorker.logExcerpt())
	}
	var locks int
	require.NoError(t, pool.QueryRow(ctx, scopedAgentRuntimeLockCountSQL, projectID, agent).Scan(&locks))
	require.Equal(t, 1, locks)

	t.Log("Hosted deployments start the candidate API before migration while the released API still serves traffic")
	candidateAPI := next.startAPI(t, ctx)
	waitForServiceE2ECondition(t, ctx, func() (bool, string) {
		polls := successfulUpgradeQueries(t, ctx, next.apiMetricsURL, "ListProgramToolRunnable")
		return polls > 0, "candidate API has not polled for program tools"
	})
	readAgent := func() {
		t.Helper()
		old.requestJSON(t, ctx, http.MethodGet, project.projectPath+"/agents/"+agentID,
			nil, "", project.adminToken, http.StatusOK)
	}
	readAgent()

	t.Log("Upgrade the database while the released worker is running")
	checkSpend(inFlightTurn, pendingTurn, pendingTurn)
	next.migrateForUpgrade(t, ctx)
	checkSpend(inFlightTurn, pendingTurn, pendingTurn)
	require.NoError(t, holdMerge.Rollback(ctx))
	readAgent()
	waitForServiceE2ETextOutput(t, ctx, next, projectID, agent, upgradeAnswer(pendingTurn), nil, oldWorker)
	old.waitForCostMerge(t, ctx, org)
	checkSpend(inFlightTurn, pendingTurn)
	close(resume)
	check(oldWorker, inFlightTurn, &old)

	t.Log("Route a tool turn from the candidate API to the released worker")
	oldMaintenance.stopForUpgrade(t, ctx)
	nextProject := project
	nextProject.env = next
	nextProject.createInput(t, ctx, agentID, upgradeInputs[toolRequest])
	waitForTurn(oldWorker, toolResult)
	old.checkUpgradeHealth(t, ctx)
	checkSpend(toolResult, toolResult, toolRequest, toolResult)
	var tools int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*) FROM tool_calls c JOIN tool_call_results r ON r.agent_id=c.agent_id AND r.tool_call_id=c.id
WHERE c.agent_id=$1 AND c.name='storage_list' AND c.state='completed' AND r.outcome='succeeded'`, agent).Scan(&tools))
	require.Equal(t, 1, tools)

	t.Log("Have candidate maintenance merge both costs left by the released worker")
	maintenance := next.startMaintenanceWithInterval(t, ctx, "500ms")
	next.waitForCostMerge(t, ctx, org)
	checkSpend(toolResult, toolResult)

	t.Log("Run both worker and maintenance versions against the same workload")
	oldMaintenance = old.startMaintenanceWithInterval(t, ctx, "500ms")
	worker := next.startWorker(t, ctx, project.projectID, serviceWorkerOptions{})
	polls := func(env *serviceE2EEnvironment) float64 {
		t.Helper()
		return successfulUpgradeQueries(t, ctx, env.workerURL, "ClaimNextAgentWakeup")
	}
	oldBefore, nextBefore := polls(&old), polls(next)
	waitForServiceE2ECondition(t, ctx, func() (bool, string) {
		oldDelta, nextDelta := polls(&old)-oldBefore, polls(next)-nextBefore
		return oldDelta > 0 && nextDelta > 0, fmt.Sprintf("claim polls: released=%g candidate=%g", oldDelta, nextDelta)
	})
	nextProject.createInput(t, ctx, agentID, upgradeInputs[overlapTurn])
	check(worker, overlapTurn, &old, next)

	t.Log("Route an input from the released API to the candidate worker")
	oldWorker.stopForUpgrade(t, ctx)
	oldMaintenance.stopForUpgrade(t, ctx)
	project.createInput(t, ctx, agentID, upgradeInputs[candidateTurn])
	scrapeAndCheckUpgradeMetrics(t, ctx, old.apiMetricsURL)
	api.stopForUpgrade(t, ctx)
	check(worker, candidateTurn, next)

	t.Log("Leave one candidate cost pending for released maintenance")
	maintenance.stopForUpgrade(t, ctx)
	nextProject.createInput(t, ctx, agentID, upgradeInputs[handoffTurn])
	waitForTurn(worker, handoffTurn)
	next.checkUpgradeHealth(t, ctx)
	worker.stopForUpgrade(t, ctx)
	candidateAPI.stopForUpgrade(t, ctx)
	checkSpend(handoffTurn, handoffTurn, handoffTurn)

	t.Log("Roll back maintenance first and verify it merges the candidate cost exactly once")
	old.startMaintenanceWithInterval(t, ctx, "500ms")
	old.waitForCostMerge(t, ctx, org)
	checkSpend(handoffTurn, handoffTurn)

	t.Log("Roll back the API and worker and continue the candidate's conversation")
	old.startAPI(t, ctx)
	readAgent()
	worker = old.startWorker(t, ctx, project.projectID, serviceWorkerOptions{})
	project.createInput(t, ctx, agentID, upgradeInputs[rollbackTurn])
	check(worker, rollbackTurn, &old)
}

func (p serviceProcess) stopForUpgrade(t *testing.T, ctx context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	require.NoError(t, signalServiceProcess(p.cmd, syscall.SIGTERM), "stop %s", p.cmd.Path)
	select {
	case <-p.exited():
		require.NoError(t, p.lifecycle.exitErr, "shutdown %s", p.cmd.Path)
	case <-ctx.Done():
		t.Fatalf("waiting for %s to exit: %v", p.cmd.Path, ctx.Err())
	}
}

func (e *serviceE2EEnvironment) migrateForUpgrade(t *testing.T, ctx context.Context) {
	t.Helper()
	dir := filepath.Join(e.repoRoot, "migrations")
	files := integrationdb.MigrationFiles(t, dir)
	cmd := exec.CommandContext(ctx, serviceE2EBinary(t, ctx, e.repoRoot, "migrate", "./cmd/migrate"))
	cmd.Dir = e.repoRoot
	cmd.Env = serviceProcessEnv("OMNARA_DATABASE_URL="+e.databaseURL, "OMNARA_MIGRATIONS_DIR="+dir)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s in %s: %s", e.processLabel("migrate", cmd), e.repoRoot, out)
	var version int
	require.NoError(t, e.db.QueryRow(ctx,
		"SELECT max(version_id) FROM goose_db_version WHERE is_applied").Scan(&version))
	require.Equal(t, len(files), version)
}

func (e *serviceE2EEnvironment) upgradeProject(t *testing.T, ctx context.Context, url string) deterministicProject {
	t.Helper()
	user, err := storagetest.CreateVerifiedUser(ctx, e.db, storagetest.CreateVerifiedUserInput{
		DisplayName: "Owner", Email: "upgrade@example.com",
	})
	require.NoError(t, err)
	token, err := bearertoken.Generate(bearertoken.KindPersonalAccess)
	require.NoError(t, err)
	_, err = e.db.Exec(ctx, `
INSERT INTO personal_access_tokens (user_id, name, token_id, token_hash, created_at)
VALUES ($1, 'upgrade', $2, $3, transaction_timestamp())`, user.ID, rand.Text(), identitystore.HashBearerToken(token))
	require.NoError(t, err)
	const source = `instruction: Help the user make progress.
model:
  provider_config: openrouter-prod
  name: service-e2e-openrouter
tools:
  storage_list: {}
`
	project := e.createProjectViaAPI(t, ctx, "upgrade", source, token, nil)
	e.updateServiceE2EProviderBaseURL(t, ctx, project.projectID, "openrouter-prod", url)
	return project
}

func upgradeAnswer(call int) string {
	return fmt.Sprintf("answer-%d", call)
}

func upgradeResponseID(call int) string {
	return fmt.Sprintf("chatcmpl_upgrade_%d", call)
}

func validateUpgradeHistory(body io.Reader, turn int) error {
	var request struct {
		Messages []struct {
			Role       string `json:"role"`
			Content    string `json:"content"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(body).Decode(&request); err != nil {
		return fmt.Errorf("decode chat request: %w", err)
	}

	expected, role := historyTurn, "user"
	for _, msg := range request.Messages {
		if msg.Role == "system" || msg.Role == "developer" {
			continue
		}
		if expected > rollbackTurn || msg.Role != role {
			return fmt.Errorf("expected %s at call %d, got %s", role, expected, msg.Role)
		}
		switch msg.Role {
		case "user":
			if msg.Content != upgradeInputs[expected] {
				return fmt.Errorf("user input changed at call %d: %q", expected, msg.Content)
			}
			role = "assistant"
		case "assistant":
			role = "user"
			if expected == toolRequest {
				if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].ID != "call_upgrade" ||
					msg.ToolCalls[0].Function.Name != "storage_list" {
					return fmt.Errorf("expected storage_list call with ID call_upgrade")
				}
				role = "tool"
			} else if msg.Content != upgradeAnswer(expected) || len(msg.ToolCalls) != 0 {
				return fmt.Errorf("expected assistant answer %d", expected)
			}
			expected++
		case "tool":
			if msg.ToolCallID != "call_upgrade" || !strings.Contains(msg.Content, "/artifacts") {
				return fmt.Errorf("invalid tool result for %q", msg.ToolCallID)
			}
			role = "assistant"
		}
	}
	if role != "assistant" || expected != turn {
		return fmt.Errorf("history ends before %s at call %d, expected assistant at call %d", role, expected, turn)
	}
	return nil
}

func upgradeModel(t *testing.T, started chan<- struct{}, resume <-chan struct{}) *httptest.Server {
	t.Helper()
	var calls atomic.Int32
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("unexpected model request %s", r.URL.Path)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		n := int(calls.Add(1))
		if err := validateUpgradeHistory(r.Body, n); err != nil {
			t.Errorf("model request %d: %v", n, err)
		}
		message := fmt.Sprintf(`"content":"%s"},"finish_reason":"stop"`, upgradeAnswer(n))
		switch n {
		case inFlightTurn:
			close(started)
			select {
			case <-resume:
			case <-r.Context().Done():
				return
			}
		case toolRequest:
			message = `"content":null,"tool_calls":[{"id":"call_upgrade","type":"function","function":{` +
				`"name":"storage_list","arguments":"{\"pattern\":\"/artifacts\"}"}}]},"finish_reason":"tool_calls"`
		default:
			if n > rollbackTurn {
				t.Errorf("unexpected model request %d", n)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":%q,"model":"service-e2e-openrouter",`+
			`"choices":[{"index":0,"message":{"role":"assistant",%s}],`+
			`"usage":{"prompt_tokens":8,"completion_tokens":6,"cost":%d}}`, upgradeResponseID(n), message, n)
	}))
}

func (e *serviceE2EEnvironment) waitForCostMerge(t *testing.T, ctx context.Context, org string) {
	t.Helper()
	runs := func() float64 {
		t.Helper()
		metrics := scrapeAndCheckUpgradeMetrics(t, ctx, e.maintenanceURL)
		var count float64
		for _, m := range metrics["omnara_maintenance_job_runs_total"].GetMetric() {
			require.NotEqual(t, "error", upgradeLabel(m, "result"), "maintenance job failed: %v", m)
			switch upgradeLabel(m, "job") {
			case "merge_daily_model_costs", "merge_hourly_model_costs":
				if upgradeLabel(m, "result") == "success" {
					count += m.GetCounter().GetValue()
				}
			}
		}
		return count
	}
	before := runs()
	waitForServiceE2ECondition(t, ctx, func() (bool, string) {
		if runs() <= before {
			return false, "waiting for a fresh cost merge at " + e.maintenanceURL
		}
		var pending int
		require.NoError(t, e.db.QueryRow(ctx,
			"SELECT count(*) FROM pending_model_costs WHERE org_id=$1", org).Scan(&pending))
		return pending == 0, fmt.Sprintf("waiting for %d pending costs to merge", pending)
	})
}

func (e *serviceE2EEnvironment) checkUpgradeHealth(t *testing.T, ctx context.Context) {
	t.Helper()
	scrapeAndCheckUpgradeMetrics(t, ctx, e.apiMetricsURL)
	metrics := scrapeAndCheckUpgradeMetrics(t, ctx, e.workerURL)
	deferrals := metrics["omnara_worker_claim_deferrals_total"].GetMetric()
	require.Len(t, deferrals, 1, "worker claim deferrals at %s", e.workerURL)
	require.Zero(t, deferrals[0].GetCounter().GetValue(), "failed worker claim at %s", e.workerURL)
}

func (e *serviceE2EEnvironment) checkUpgradeSpend(
	t *testing.T, ctx context.Context, org, project, profile, agent string, attempts, calls int, pendingCalls ...int,
) {
	t.Helper()
	var total int
	var charges, pending, spend []string
	require.NoError(t, e.db.QueryRow(ctx, `
SELECT count(*),
       array_agg(provider_response_id || '=' || trim_scale(provider_reported_cost_usd))
           FILTER (WHERE state='succeeded'),
       ARRAY(SELECT c.provider_response_id FROM pending_model_costs p
             JOIN model_call_contexts c ON c.id = p.model_call_context_id
             WHERE p.org_id = $1),
       ARRAY(SELECT s.scope || '=' || trim_scale(b.effective_cost_usd)
             FROM (VALUES ('org', NULL::uuid, NULL::uuid, NULL::uuid),
                          ('project', $2::uuid, NULL, NULL),
                          ('profile', $2::uuid, $3::uuid, NULL),
                          ('agent', $2::uuid, NULL, $4::uuid))
               AS s(scope, project_id, profile_id, agent_id)
             CROSS JOIN LATERAL budget_interval_cost($1, s.project_id, s.profile_id, s.agent_id, 'lifetime') b)
FROM model_call_contexts WHERE org_id=$1`, org, project, profile, agent).Scan(&total, &charges, &pending, &spend))
	require.Equal(t, attempts, total, "model attempts")
	var wantCharges, wantPending []string
	var dollars int
	for call := 1; call <= calls; call++ {
		dollars += call
		wantCharges = append(wantCharges, fmt.Sprintf("%s=%d", upgradeResponseID(call), call))
	}
	for _, call := range pendingCalls {
		wantPending = append(wantPending, upgradeResponseID(call))
	}
	require.ElementsMatch(t, wantCharges, charges, "reported cost per response")
	require.ElementsMatch(t, wantPending, pending, "pending costs")
	for _, scope := range []string{"org", "project", "profile", "agent"} {
		require.Contains(t, spend, fmt.Sprintf("%s=%d", scope, dollars), "lifetime spend")
	}
}

func successfulUpgradeQueries(t *testing.T, ctx context.Context, addr, query string) float64 {
	t.Helper()
	metrics := scrapeAndCheckUpgradeMetrics(t, ctx, addr)
	var count float64
	for _, m := range metrics["omnara_db_queries_total"].GetMetric() {
		if upgradeLabel(m, "query_name") == query && upgradeLabel(m, "result") == "success" {
			count += m.GetCounter().GetValue()
		}
	}
	return count
}

func scrapeAndCheckUpgradeMetrics(t *testing.T, ctx context.Context, addr string) map[string]*dto.MetricFamily {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr+"/metrics", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(resp.Body)
	require.NoError(t, err)
	for _, m := range families["omnara_db_queries_total"].GetMetric() {
		if upgradeLabel(m, "result") != "error" {
			continue
		}
		switch kind := upgradeLabel(m, "error_kind"); kind {
		case "postgres_deadlock", "postgres_serialization_failure":
			t.Logf("retryable transaction conflict at %s: %v", addr, m)
		default:
			if strings.HasPrefix(kind, "postgres") || kind == "other" || kind == "driver_timeout" {
				t.Fatalf("database error at %s: %v", addr, m)
			}
		}
	}
	return families
}

func upgradeLabel(m *dto.Metric, name string) string {
	for _, pair := range m.GetLabel() {
		if pair.GetName() == name {
			return pair.GetValue()
		}
	}
	return ""
}
