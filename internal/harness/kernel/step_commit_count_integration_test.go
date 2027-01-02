//go:build integration

package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	webhookconfig "github.com/omnara-ai/omnara/internal/eventwebhook/config"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelprovider"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestModelAndListAgentsCommitCount(t *testing.T) {
	for _, name := range []string{"separate_transactions", "two_transaction_steps", "database_tool_claim"} {
		merged := name != "separate_transactions"
		inline := name == "database_tool_claim"
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newKernelFixture(t, ctx)
			profile := f.createConfigAndProfileBookmark(t, ctx, "Commit Count", "commit-count", `instruction: List agents.
model:
  provider_config: openai-prod
  name: commit-count
subagents:
  fork:
    type: self
`)
			launch, err := f.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
				ProjectID: kernelTestProjectID, ProfileID: profile.ID, AgentConfigID: profile.CurrentConfigID,
				LaunchedBy: kernelTestUserPrincipal(kernelTestUserID), IdempotencyKey: "count",
			})
			require.NoError(t, err)
			_, _, _, err = f.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{ProjectID: kernelTestProjectID, AgentID: launch.Agent.ID, Actor: kernelTestOmnaraActorParams(t, kernelTestUserID), ContentBlocks: json.RawMessage(`[{"type":"text","text":"list agents"}]`), IdempotencyKey: "count-input"})
			require.NoError(t, err)
			var fences, releases, clockReads atomic.Int64
			trace := &integrationdb.QueryTrace{OnQuery: func(sql string) {
				if strings.Contains(sql, "name: ExecutionDatabaseTime ") {
					clockReads.Add(1)
				}
				if strings.Contains(sql, "name: FenceModelPreparation ") {
					fences.Add(1)
				}
				if strings.Contains(sql, "name: QueueExecutionRelease ") {
					releases.Add(1)
				}
			}}
			config := f.Pool.Config()
			config.ConnConfig.Tracer = trace
			pool, err := pgxpool.NewWithConfig(ctx, config)
			require.NoError(t, err)
			defer pool.Close()
			counted := storage.NewStore(pool, storage.WithSecretKeyWrapper(kernelTestKeyWrapper(t)))
			client := &sequenceKernelModel{providerModelSlug: "commit-count", responses: []model.Response{
				{ID: "count-response", StopReason: model.StopReasonToolUse, Content: modeltest.ResponsePartsForToolCalls(
					[]model.ToolCall{{ID: "count-call", Name: toolcatalog.ToolNameListAgents, Input: json.RawMessage(`{}`)}},
				)},
				{ID: "count-answer", StopReason: model.StopReasonEndTurn,
					Content: []model.ResponsePart{{Type: "text", Text: "done"}}},
			}}
			executor := AgentExecutor{Store: counted, ModelResolver: liveTestModelResolver(counted, client)}
			if merged {
				var revision uuid.UUID
				require.NoError(t, f.Pool.QueryRow(ctx,
					`SELECT m.current_revision_id FROM agent_configs c JOIN agent_config_definitions d ON d.project_id=c.project_id AND d.id=c.definition_id JOIN configured_models m ON m.org_id=c.org_id AND m.id=d.configured_model_id WHERE c.id=$1`,
					profile.CurrentConfigID).Scan(&revision))
				resolver := &productionPolicyTestResolver{Resolver: modelprovider.Resolver{Models: counted.Models(),
					Secrets: counted.Secrets()}, Client: client}
				_, err = resolver.Resolve(ctx, model.Selection{OrgID: kernelTestOrgID.String(),
					ProjectID: kernelTestProjectID.String(), ConfiguredModelRevisionID: revision.String()})
				require.NoError(t, err)
				executor.ModelResolver = resolver
				trace.Statements.Store(0)
				trace.RoundTrips.Store(0)
			}

			var claim executionstore.ClaimedAgentWork
			var found bool
			if merged {
				claim, found, err = counted.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(f.Now))
			} else {
				claim, found, err = counted.Execution().IntegrationClaimUnprepared(ctx, kernelTestClaimInput(f.Now))
			}
			require.NoError(t, err)
			require.True(t, found)
			if merged {
				require.EqualValues(t, 1, fences.Load(), "claim preparation fence")
				require.EqualValues(t, 0, trace.ExecutionBase.Load(), "claim base loads")
				require.EqualValues(t, 1, trace.ExecutionFacts.Load(), "claim fact loads")
				require.Zero(t, trace.ExecutionContexts.Load(), "claim context loads")
			}
			work := modelWorkExecutionFromClaimForKernelTest(claim, f.Now)
			if merged {
				disposition, err := executor.ExecuteModelWorkStep(ctx, work)
				require.NoError(t, err)
				require.Equal(t, executionstore.StepFinished, disposition)
				require.EqualValues(t, 2, trace.Commits.Load())
			} else {
				require.NoError(t, executor.ExecuteModelWork(ctx, work))
				require.NoError(t, counted.Execution().ReleaseAgentRuntimeLock(
					ctx, claim.ProjectID, claim.AgentID, claim.RuntimeLock.ID,
				))
				require.EqualValues(t, 4, trace.Commits.Load())
			}
			t.Logf("%s: %d explicit commits for one model step", name, trace.Commits.Load())
			modelStatements := trace.Statements.Load()
			modelTrips := trace.RoundTrips.Load()
			if merged {
				require.LessOrEqual(t, modelTrips, int64(26))
				require.EqualValues(t, 0, trace.ExecutionBase.Load())
				require.EqualValues(t, 1, trace.ExecutionFacts.Load())
				require.Zero(t, trace.ExecutionContexts.Load())
			}
			t.Logf("model trips=%d base=%d facts=%d contexts=%d",
				trace.RoundTrips.Load(), trace.ExecutionBase.Load(), trace.ExecutionFacts.Load(), trace.ExecutionContexts.Load())
			if merged {
				require.LessOrEqual(t, modelStatements, int64(33), "merged model statement count")
			}
			t.Logf("%s: %d statements for one model step", name, modelStatements)
			toolClaimInput := kernelTestClaimInput(f.Now)
			if inline {
				toolClaimInput.DatabaseTools = tools.PlanDatabaseTool
			}
			claim, found, err = counted.Execution().ClaimNextAgentWork(ctx, toolClaimInput)
			require.NoError(t, err)
			require.True(t, found)
			if !inline {
				require.Equal(t, executionstore.AgentWorkTool, claim.Kind)
			}
			if merged {
				require.EqualValues(t, 0, trace.ExecutionBase.Load(), "tool claim base loads")
				require.EqualValues(t, 2, trace.ExecutionFacts.Load(), "tool claim fact loads")
				require.EqualValues(t, 1, trace.ExecutionContexts.Load(), "tool claim context loads")
			}
			tool := ToolWorkExecution{
				RootAgentID: claim.RootAgentID,
				Prepared:    claim.Tool.Prepared, ProjectID: claim.ProjectID, AgentID: claim.AgentID,
				TurnID: claim.Tool.TurnID, ModelCallContextID: claim.Tool.ModelCallContextID,
				ModelOutputID: claim.Tool.ModelOutputID,
				SourceEventID: claim.Tool.SourceEventID, RuntimeLockID: claim.RuntimeLock.ID,
			}
			if inline {
				requireToolContinuation(t, f, claim)
				require.EqualValues(t, 3, trace.Commits.Load())
			} else if merged {
				disposition, err := executor.ExecuteToolWorkStep(ctx, tool)
				require.NoError(t, err)
				require.Equal(t, executionstore.StepFinished, disposition)
				require.EqualValues(t, 4, trace.Commits.Load())
			} else {
				require.NoError(t, executor.ExecuteToolWork(ctx, tool))
				require.NoError(t, counted.Execution().ReleaseAgentRuntimeLock(
					ctx, claim.ProjectID, claim.AgentID, claim.RuntimeLock.ID,
				))
				require.EqualValues(t, 8, trace.Commits.Load())
			}
			t.Logf("%s: %d explicit commits for one model step plus list_agents", name, trace.Commits.Load())
			toolStatements := trace.Statements.Load() - modelStatements
			t.Logf("cycle trips=%d base=%d facts=%d contexts=%d",
				trace.RoundTrips.Load(), trace.ExecutionBase.Load(), trace.ExecutionFacts.Load(), trace.ExecutionContexts.Load())
			if merged && !inline {
				require.LessOrEqual(t, toolStatements, int64(36), "merged list_agents statement count")
			}
			if inline {
				require.Zero(t, clockReads.Load(), "a fresh tool result carries the database time")
				require.LessOrEqual(t, toolStatements, int64(17), "tools and next model preparation")
				require.LessOrEqual(t, trace.RoundTrips.Load()-modelTrips, int64(12))
				require.EqualValues(t, 0, trace.ExecutionBase.Load())
				require.EqualValues(t, 2, trace.ExecutionFacts.Load())
				require.EqualValues(t, 1, trace.ExecutionContexts.Load())
			} else if merged {
				require.LessOrEqual(t, trace.RoundTrips.Load()-modelTrips, int64(31))
				require.EqualValues(t, 1, trace.ExecutionBase.Load())
				require.EqualValues(t, 3, trace.ExecutionFacts.Load())
				require.EqualValues(t, 1, trace.ExecutionContexts.Load())
			}
			t.Logf("%s: %d statements for list_agents step", name, toolStatements)
			var results, wakes int
			require.NoError(t, f.Pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM tool_call_results WHERE agent_id=$1 AND outcome='succeeded'),
 (SELECT count(*) FROM agent_wakeups WHERE agent_id=$1)`, launch.Agent.ID).Scan(&results, &wakes))
			require.Equal(t, 1, results)
			if inline {
				require.Zero(t, wakes)
				// A root answer has no parent to notify. It should use the same
				// single-agent lock and batched release as the tool proposal.
				releases.Store(0)
				answer := modelWorkExecutionFromClaimForKernelTest(claim, f.Now)
				disposition, err := executor.ExecuteModelWorkStep(ctx, answer)
				require.NoError(t, err)
				require.Equal(t, executionstore.StepFinished, disposition)
				require.EqualValues(t, 4, trace.Commits.Load())
				require.Zero(t, trace.ExecutionBase.Load())
				require.EqualValues(t, 1, releases.Load())
				return
			}
			require.Equal(t, 1, wakes)
			if merged {
				newer, found, err := counted.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(f.Now))
				require.NoError(t, err)
				require.True(t, found)
				before := trace.Commits.Load()
				replayInput := executionstore.ExecuteToolCallInput{
					RootAgentID: claim.RootAgentID, ProjectID: claim.ProjectID, AgentID: claim.AgentID,
					ToolCallID: claim.Tool.Prepared.FirstCall.ID, RuntimeLockID: claim.RuntimeLock.ID,
					BatchOutputID: claim.Tool.ModelOutputID, Authorize: true,
				}
				replay := func(outcome executionstore.ToolResultOutcome) (executionstore.ExecuteToolCallResult, error) {
					return counted.Execution().ExecuteToolCall(ctx, replayInput,
						func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
							return executionstore.CompleteToolCallInExecution(executionstore.ToolCallCompletionInput{
								Outcome: outcome, ResultContentParts: json.RawMessage(`[{"type":"text","text":"replayed"}]`),
							}), nil
						})
				}
				resolved, err := replay(executionstore.ToolResultOutcomeSucceeded)
				require.NoError(t, err)
				require.False(t, resolved.Applied)
				require.Equal(t, executionstore.StepFinished, resolved.StepDisposition)
				require.Equal(t, before, trace.Commits.Load())
				_, err = replay(executionstore.ToolResultOutcomeFailed)
				require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict)
				var exists bool
				require.NoError(t, f.Pool.QueryRow(ctx,
					`SELECT EXISTS(SELECT 1 FROM agent_runtime_locks WHERE id=$1)`, newer.RuntimeLock.ID).Scan(&exists))
				require.True(t, exists)
			}
		})
	}
}

func requireToolContinuation(t *testing.T, f kernelFixture, claim executionstore.ClaimedAgentWork) {
	t.Helper()
	require.Equal(t, executionstore.AgentWorkModel, claim.Kind)
	require.Equal(t, executionstore.ModelWorkContinue, claim.Model.Kind)
	require.Equal(t, executionstore.StepRetained, claim.StepDisposition)
	require.Empty(t, claim.Tool)
	require.NotNil(t, claim.Model.Prepared)
	attempt := claim.Model.Prepared.Claim.Context
	var watermark int64
	require.NoError(t, f.Pool.QueryRow(t.Context(), `
SELECT max(e.sequence)
FROM agent_events e
JOIN agent_runtime_locks r ON r.agent_id=e.agent_id
JOIN model_call_contexts c ON c.agent_id=r.agent_id AND c.runtime_lock_id=r.id
WHERE e.agent_id=$1 AND e.event_kind='tool_result' AND r.id=$2 AND c.id=$3 AND c.state='started'`,
		claim.AgentID, claim.RuntimeLock.ID, attempt.ID).Scan(&watermark))
	require.Equal(t, watermark, attempt.InputEventSequence)
	require.Equal(t, watermark, claim.Model.Prepared.Snapshot.InputEventSequence)
	require.False(t, claim.Model.Prepared.Snapshot.NoToolResults(claim.AgentID),
		"the completed batch must be visible at the preparation boundary")
}

func databaseToolClaimFixture(t *testing.T, calls []model.ToolCall, extra string) (kernelFixture, uuid.UUID) {
	return databaseToolClaimFixtureWithWebhook(t, calls, extra, true)
}

func databaseToolClaimFixtureWithWebhook(t *testing.T, calls []model.ToolCall, extra string,
	webhook bool) (kernelFixture, uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	f := newKernelFixture(t, ctx)
	profile := f.createConfigAndProfileBookmark(t, ctx, "Database tools", "database-tools", `instruction: Use tools.
model:
  provider_config: openai-prod
  name: database-tools
subagents:
  fork:
    type: self
`+extra)
	launch, err := f.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: kernelTestProjectID, ProfileID: profile.ID, AgentConfigID: profile.CurrentConfigID,
		LaunchedBy: kernelTestUserPrincipal(kernelTestUserID), IdempotencyKey: "database-tools",
	})
	require.NoError(t, err)
	if webhook {
		_, err = f.Store.Execution().CreateEventWebhook(t.Context(), executionstore.CreateEventWebhookInput{
			ProjectID: kernelTestProjectID,
			Scope:     executionstore.EventWebhookScope{Type: executionstore.EventWebhookScopeAgent, ID: launch.Agent.ID},
			Settings: webhookconfig.Settings{URL: "https://example.com/events",
				EventTypes: []string{"model_output", "tool_call_update", "tool_result"}},
		})
		require.NoError(t, err)
	}
	_, _, _, err = f.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID: kernelTestProjectID, AgentID: launch.Agent.ID, Actor: kernelTestOmnaraActorParams(t, kernelTestUserID),
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"use tools"}]`), IdempotencyKey: "database-tools",
	})
	require.NoError(t, err)
	client := &sequenceKernelModel{providerModelSlug: "database-tools", responses: []model.Response{{
		ID: "database-tools", StopReason: model.StopReasonToolUse, Content: modeltest.ResponsePartsForToolCalls(calls),
	}}}
	executor := AgentExecutor{Store: f.Store, ModelResolver: liveTestModelResolver(f.Store, client)}
	claim, found, err := f.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(f.Now))
	require.NoError(t, err)
	require.True(t, found)
	disposition, err := executor.ExecuteModelWorkStep(ctx, modelWorkExecutionFromClaimForKernelTest(claim, f.Now))
	require.NoError(t, err)
	require.Equal(t, executionstore.StepFinished, disposition)
	return f, launch.Agent.ID
}

func TestDatabaseToolClaimBatchAndFallback(t *testing.T) {
	for _, test := range []struct {
		name     string
		second   string
		input    string
		extra    string
		finished bool
	}{
		{name: "multiple database tools", second: "list_agents", input: `{}`, finished: true},
		{name: "process observation", second: "list_processes", input: `{}`,
			extra: `tools:
  list_processes:
    type: built_in
    permission: {mode: always_allow}
`, finished: true},
		{name: "interaction discovery", second: "list_interaction_handlers", input: `{}`,
			extra: `tools:
  list_interaction_handlers:
    type: built_in
    permission: {mode: always_allow}
`},
		{name: "tool discovery", second: "tool_search", input: `{"pattern":".*"}`,
			extra: `tools:
  tool_search:
    type: built_in
    permission: {mode: always_allow}
`, finished: true},
		{name: "deferred phase", second: "tool_search", input: `{"pattern":"*"}`,
			extra: `tools:
  tool_search:
    type: built_in
    permission: {mode: always_allow}
`},
		{name: "permission", second: "list_interaction_handlers", input: `{}`,
			extra: `tools:
  list_interaction_handlers:
    type: built_in
    permission: {mode: always_ask}
`},
		{name: "async", second: "web_search", input: `{"query":"test"}`,
			extra: `tools:
  web_search:
    type: built_in
    permission: {mode: always_allow}
`},
		{name: "background", second: "spawn_agent", input: `{"agent":"fork","message":"work"}`},
		{name: "family locks", second: "send_agent_message", input: `{"agent_id":"agent_test","message":"work"}`},
		{name: "resource locks", second: "set_interaction_handler", input: `{"handler":null,"args":{}}`,
			extra: `tools:
  set_interaction_handler:
    type: built_in
    permission: {mode: always_allow}
`},
		{name: "custom", second: "custom_echo", input: `{}`,
			extra: `tools:
  custom_echo:
    type: custom
    permission: {mode: always_allow}
    description: Echo
    input_schema: {type: object}
`},
		{name: "malformed", second: "list_agents", input: `{"unexpected":true}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, agentID := databaseToolClaimFixture(t, []model.ToolCall{
				{ID: "first", Name: "list_agents", Input: json.RawMessage(`{}`)},
				{ID: "second", Name: test.second, Input: json.RawMessage(test.input)},
			}, test.extra)
			input := kernelTestClaimInput(f.Now)
			input.DatabaseTools = tools.PlanDatabaseTool
			var advances, toolReads, contextReads atomic.Int64
			trace := &integrationdb.QueryTrace{OnQuery: func(sql string) {
				if strings.Contains(sql, "name: AdvanceExecutionTurn ") {
					advances.Add(1)
				}
				if strings.Contains(sql, "name: ReadExecutionTool ") {
					toolReads.Add(1)
				}
				if strings.Contains(sql, "name: GetModelCallContext ") {
					contextReads.Add(1)
				}
			}}
			config := f.Pool.Config()
			config.ConnConfig.Tracer = trace
			pool, err := pgxpool.NewWithConfig(t.Context(), config)
			require.NoError(t, err)
			defer pool.Close()
			counted := storage.NewStore(pool)
			claim, found, err := counted.Execution().ClaimNextAgentWork(t.Context(), input)
			require.NoError(t, err)
			require.True(t, found)
			var results, leases, wakes, attempts int
			require.NoError(t, f.Pool.QueryRow(t.Context(), `SELECT
    (SELECT count(*) FROM tool_call_results WHERE agent_id=$1),
    (SELECT count(*) FROM agent_runtime_locks WHERE agent_id=$1),
    (SELECT count(*) FROM agent_wakeups WHERE agent_id=$1),
    (SELECT count(*) FROM model_call_contexts WHERE agent_id=$1)`, agentID).Scan(&results, &leases, &wakes, &attempts))
			if test.finished {
				requireToolContinuation(t, f, claim)
				require.Equal(t, 2, attempts)
				require.EqualValues(t, 1, advances.Load())
				require.Zero(t, toolReads.Load())
				require.Zero(t, contextReads.Load())
				require.Equal(t, 2, results)
				require.Equal(t, 1, leases)
				require.Zero(t, wakes)
				for _, state := range []string{"awaiting_authorization", "ready", "completed"} {
					var count int
					require.NoError(t, f.Pool.QueryRow(t.Context(),
						`SELECT count(*) FROM event_webhook_deliveries WHERE agent_id=$1 AND tool_state=$2`,
						agentID, state).Scan(&count))
					require.Equal(t, 2, count, state)
				}
			} else {
				require.Equal(t, executionstore.AgentWorkTool, claim.Kind)
				require.NotNil(t, claim.Tool.Prepared)
				first := claim.Tool.Prepared.FirstCall
				require.NotNil(t, first)
				stored, err := counted.Execution().GetToolCall(t.Context(), claim.ProjectID, agentID, first.ID)
				require.NoError(t, err)
				require.Equal(t, stored.SourceEventID, first.SourceEventID)
				require.Equal(t, stored.TurnID, first.TurnID)
				require.Equal(t, stored.ModelCallContextID, first.ModelCallContextID)
				require.Equal(t, 1, attempts)
				require.Equal(t, executionstore.StepRetained, claim.StepDisposition)
				require.Zero(t, results, fmt.Sprintf("%s must not partially execute", test.name))
				require.Equal(t, 1, leases)
				require.Zero(t, wakes)
			}
		})
	}
}

func TestDatabaseToolClaimExpiresBetweenResults(t *testing.T) {
	ctx := t.Context()
	f, agentID := databaseToolClaimFixture(t, []model.ToolCall{
		{ID: "first", Name: "list_agents", Input: json.RawMessage(`{}`)},
		{ID: "second", Name: "list_agents", Input: json.RawMessage(`{}`)},
	}, "")
	// Move the lease into the past after the first write. The second tool
	// must reject it and roll back the entire batch, including that write.
	_, err := f.Pool.Exec(ctx, `
CREATE FUNCTION expire_claim_for_test() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE agent_runtime_locks
       SET started_at = statement_timestamp() - interval '3 minutes',
           renewed_at = statement_timestamp() - interval '2 minutes',
           lease_expires_at = statement_timestamp() - interval '1 minute'
     WHERE agent_id = NEW.agent_id;
    RETURN NEW;
END $$;
CREATE TRIGGER expire_claim_for_test AFTER INSERT ON tool_call_results
FOR EACH ROW EXECUTE FUNCTION expire_claim_for_test();`)
	require.NoError(t, err)
	input := kernelTestClaimInput(f.Now)
	input.DatabaseTools = tools.PlanDatabaseTool
	_, _, err = f.Store.Execution().ClaimNextAgentWork(ctx, input)
	require.ErrorIs(t, err, storeerr.ErrRuntimeLockInactive)
	var results, events, leases, attempts int
	require.NoError(t, f.Pool.QueryRow(ctx, `
SELECT (SELECT count(*) FROM tool_call_results WHERE agent_id=$1),
       (SELECT count(*) FROM agent_events WHERE agent_id=$1 AND tool_call_result_id IS NOT NULL),
       (SELECT count(*) FROM agent_runtime_locks WHERE agent_id=$1),
       (SELECT count(*) FROM model_call_contexts WHERE agent_id=$1)`, agentID).
		Scan(&results, &events, &leases, &attempts))
	require.Zero(t, results)
	require.Zero(t, events)
	require.Zero(t, leases)
	require.Equal(t, 1, attempts)
}

func TestDatabaseToolClaimOverlappingReplay(t *testing.T) {
	f, agentID := databaseToolClaimFixture(t, []model.ToolCall{{ID: "list", Name: "list_agents", Input: json.RawMessage(`{}`)}}, "")
	ctx := t.Context()
	selected := make(chan executionstore.ClaimedAgentWork, 1)
	planned := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	input := kernelTestClaimInput(f.Now)
	input.DatabaseTools = func(
		claim executionstore.ClaimedAgentWork, call executionstore.ToolCallRecord,
	) (executionstore.DatabaseToolPlan, bool, error) {
		plan, eligible, err := tools.PlanDatabaseTool(claim, call)
		if err != nil || !eligible {
			return nil, false, err
		}
		return func(
			ctx context.Context, reader *executionstore.ToolCallReader,
		) (executionstore.ToolCallCompletionInput, bool, error) {
			selected <- claim
			select {
			case <-release:
			case <-ctx.Done():
				return executionstore.ToolCallCompletionInput{}, false, ctx.Err()
			}
			return plan(ctx, reader)
		}, true, nil
	}
	claimed := integrationdb.RunAsync(func() (executionstore.ClaimedAgentWork, error) {
		claim, _, err := f.Store.Execution().ClaimNextAgentWork(ctx, input)
		return claim, err
	})
	var claim executionstore.ClaimedAgentWork
	select {
	case claim = <-selected:
	case <-time.After(3 * time.Second):
		t.Fatal("claim did not reach database tool execution")
	}
	replayed := integrationdb.RunAsync(func() (executionstore.ExecuteToolCallResult, error) {
		return f.Store.Execution().ExecuteToolCall(ctx, executionstore.ExecuteToolCallInput{
			RootAgentID: claim.RootAgentID, ProjectID: claim.ProjectID, AgentID: claim.AgentID,
			ToolCallID: claim.Tool.Prepared.FirstCall.ID, RuntimeLockID: claim.RuntimeLock.ID,
			BatchOutputID: claim.Tool.ModelOutputID, Authorize: true, ResolveRecorded: true,
		}, func(reader *executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			call, err := reader.GetToolCall(ctx)
			if err != nil {
				return nil, err
			}
			if call.State != executionstore.ToolCallStateAwaitingAuthorization {
				return nil, fmt.Errorf("unexpected initial state %s", call.State)
			}
			close(planned)
			return executionstore.CompleteToolCallInExecution(executionstore.ToolCallCompletionInput{
				Outcome: executionstore.ToolResultOutcomeSucceeded, ResultContentParts: json.RawMessage(`[{"type":"text","text":"replay"}]`),
			}), nil
		})
	})
	select {
	case <-planned:
	case <-time.After(3 * time.Second):
		t.Fatal("replay did not observe the uncommitted tool")
	}
	close(release)
	original := integrationdb.Await(t, claimed, "database claim")
	require.NoError(t, original.Err)
	requireToolContinuation(t, f, original.Value)
	replay := integrationdb.Await(t, replayed, "overlapping tool replay")
	require.NoError(t, replay.Err)
	require.False(t, replay.Value.Applied)
	require.Equal(t, executionstore.StepFinished, replay.Value.StepDisposition)
	var results, deliveries int
	require.NoError(t, f.Pool.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM tool_call_results WHERE agent_id=$1),
  (SELECT count(*) FROM event_webhook_deliveries WHERE agent_id=$1 AND tool_state IS NOT NULL)`,
		agentID).Scan(&results, &deliveries))
	require.Equal(t, 1, results)
	require.Equal(t, 3, deliveries)
}

func TestDatabaseToolClaimInvalidLaterMemberFallsBack(t *testing.T) {
	for _, mode := range []string{"ordinary", "inline", "planner error", "handler error"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f, agentID := databaseToolClaimFixture(t, []model.ToolCall{
				{ID: "first", Name: "list_agents", Input: json.RawMessage(`{}`)},
				{ID: "second", Name: "list_interaction_handlers", Input: json.RawMessage(`{"cursor":"%"}`)},
			}, `tools:
  list_interaction_handlers:
    type: built_in
    permission: {mode: always_allow}
`)
			input := kernelTestClaimInput(f.Now)
			var planned, executed int
			if mode != "ordinary" {
				input.DatabaseTools = func(
					claim executionstore.ClaimedAgentWork, call executionstore.ToolCallRecord,
				) (executionstore.DatabaseToolPlan, bool, error) {
					planned++
					if call.ProviderCallID == "second" {
						if mode == "planner error" {
							return nil, false, fmt.Errorf("invalid cursor: %w", storeerr.ErrInvalidRequest)
						}
						if mode == "handler error" {
							return func(
								context.Context, *executionstore.ToolCallReader,
							) (executionstore.ToolCallCompletionInput, bool, error) {
								executed++
								return executionstore.ToolCallCompletionInput{}, false, storeerr.ErrInvalidRequest
							}, true, nil
						}
					}
					return tools.PlanDatabaseTool(claim, call)
				}
			}
			claim, found, err := f.Store.Execution().ClaimNextAgentWork(ctx, input)
			var deferred *executionstore.ClaimDeferredError
			require.False(t, errors.As(err, &deferred))
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, executionstore.StepRetained, claim.StepDisposition)
			if mode != "ordinary" {
				require.Equal(t, 2, planned)
			}
			if mode == "handler error" {
				require.Equal(t, 1, executed)
			}
			var results int
			require.NoError(t, f.Pool.QueryRow(ctx,
				`SELECT count(*) FROM tool_call_results WHERE agent_id=$1`, agentID).Scan(&results))
			require.Zero(t, results)
			executor := AgentExecutor{Store: f.Store}
			disposition, err := executor.ExecuteToolWorkStep(ctx, ToolWorkExecution{
				RootAgentID: claim.RootAgentID, Prepared: claim.Tool.Prepared,
				ProjectID: claim.ProjectID, AgentID: claim.AgentID, TurnID: claim.Tool.TurnID,
				ModelCallContextID: claim.Tool.ModelCallContextID, ModelOutputID: claim.Tool.ModelOutputID,
				SourceEventID: claim.Tool.SourceEventID, RuntimeLockID: claim.RuntimeLock.ID,
			})
			// The current handler takes an offset. A cursor is malformed, so
			// ordinary dispatch records a failed tool result for the model.
			require.NoError(t, err)
			require.Equal(t, executionstore.StepRetained, disposition)
			first, err := f.Store.Execution().GetToolCall(ctx, claim.ProjectID, agentID, claim.Tool.Prepared.FirstCall.ID)
			require.NoError(t, err)
			require.Equal(t, executionstore.ToolCallStateCompleted, first.State)
			require.Equal(t, executionstore.ToolResultOutcomeSucceeded, first.Outcome)
			require.NotEmpty(t, first.ResultContentParts)
			require.NoError(t, f.Pool.QueryRow(ctx,
				`SELECT count(*) FROM tool_call_results WHERE agent_id=$1`, agentID).Scan(&results))
			require.Equal(t, 2, results)
			var secondOutcome string
			require.NoError(t, f.Pool.QueryRow(ctx, `SELECT r.outcome
 FROM tool_call_results r JOIN tool_calls c ON c.agent_id=r.agent_id AND c.id=r.tool_call_id
 WHERE c.agent_id=$1 AND c.provider_call_id='second'`, agentID).Scan(&secondOutcome))
			require.Equal(t, string(executionstore.ToolResultOutcomeFailed), secondOutcome)
		})
	}
}

func TestProductionContinueStepStatements(t *testing.T) {
	ctx := t.Context()
	f, agentID := databaseToolClaimFixtureWithWebhook(t, []model.ToolCall{{ID: "initial", Name: "list_agents", Input: json.RawMessage(`{}`)}}, "", false)
	toolInput := kernelTestClaimInput(f.Now)
	toolInput.DatabaseTools = tools.PlanDatabaseTool
	trace := &integrationdb.QueryTrace{}
	config := f.Pool.Config()
	config.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	defer pool.Close()
	counted := storage.NewStore(pool, storage.WithSecretKeyWrapper(kernelTestKeyWrapper(t)))
	client := &sequenceKernelModel{providerModelSlug: "database-tools", responses: []model.Response{{ID: "continued", StopReason: model.StopReasonToolUse, Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{{ID: "continued-tool", Name: "list_agents", Input: json.RawMessage(`{}`)}})}}}
	resolver := &productionPolicyTestResolver{Resolver: modelprovider.Resolver{Models: counted.Models(),
		Secrets: counted.Secrets()}, Client: client}
	claim, found, err := counted.Execution().ClaimNextAgentWork(ctx, toolInput)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, agentID, claim.AgentID)
	requireToolContinuation(t, f, claim)
	_, err = resolver.Resolve(ctx, model.Selection{OrgID: claim.OrgID.String(),
		ProjectID:                 claim.ProjectID.String(),
		ConfiguredModelRevisionID: claim.Model.Prepared.Claim.Context.ConfiguredModelRevisionID.String()})
	require.NoError(t, err)
	beforeStatements, beforeTrips, beforeCommits := trace.Statements.Load(), trace.RoundTrips.Load(), trace.Commits.Load()
	beforeFacts, beforeContexts := trace.ExecutionFacts.Load(), trace.ExecutionContexts.Load()
	executor := AgentExecutor{Store: counted, ModelResolver: resolver}
	disposition, err := executor.ExecuteModelWorkStep(ctx, modelWorkExecutionFromClaimForKernelTest(claim, f.Now))
	require.NoError(t, err)
	require.Equal(t, executionstore.StepFinished, disposition)
	statements, trips, commits := trace.Statements.Load()-beforeStatements,
		trace.RoundTrips.Load()-beforeTrips, trace.Commits.Load()-beforeCommits
	t.Logf("production continue: statements=%d round_trips=%d commits=%d", statements, trips, commits)
	require.Equal(t, beforeFacts, trace.ExecutionFacts.Load())
	require.Equal(t, beforeContexts, trace.ExecutionContexts.Load())
	require.LessOrEqual(t, statements, int64(18))
	require.LessOrEqual(t, trips, int64(12))
	require.EqualValues(t, 1, commits)

	// The second batch replaced a completed batch without reloading it.
	// Compare the committed head with an independent replay of the events.
	report, err := f.Store.Execution().SampleExecutionHeads(ctx, uuid.Nil, 1)
	require.NoError(t, err)
	require.Len(t, report.Samples, 1)
	sample := report.Samples[0]
	require.Equal(t, agentID, sample.AgentID)
	require.NoError(t, sample.Err)
	require.Empty(t, sample.Differences)
}

func TestDatabaseToolClaimKeepsEarlierResults(t *testing.T) {
	ctx := t.Context()
	f, agentID := databaseToolClaimFixture(t, []model.ToolCall{
		{ID: "first", Name: "list_agents", Input: json.RawMessage(`{}`)},
		{ID: "second", Name: "list_agents", Input: json.RawMessage(`{}`)},
	}, "")
	claim, found, err := f.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(f.Now))
	require.NoError(t, err)
	require.True(t, found)
	_, err = f.Store.Execution().ExecuteToolCall(ctx, executionstore.ExecuteToolCallInput{
		RootAgentID: claim.RootAgentID, ProjectID: claim.ProjectID, AgentID: claim.AgentID,
		ToolCallID: claim.Tool.Prepared.FirstCall.ID, RuntimeLockID: claim.RuntimeLock.ID, Authorize: true,
	}, func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
		return executionstore.CompleteToolCallInExecution(executionstore.ToolCallCompletionInput{
			Outcome: executionstore.ToolResultOutcomeSucceeded, ResultContentParts: json.RawMessage(`[{"type":"text","text":"first"}]`),
		}), nil
	})
	require.NoError(t, err)
	require.NoError(t, f.Store.Execution().ReleaseAgentRuntimeLockForStep(ctx, claim.ProjectID, agentID,
		claim.RootAgentID, claim.RuntimeLock.ID))
	input := kernelTestClaimInput(f.Now)
	input.DatabaseTools = tools.PlanDatabaseTool
	remaining, found, err := f.Store.Execution().ClaimNextAgentWork(ctx, input)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, executionstore.StepFinished, remaining.StepDisposition)
	for _, state := range []string{"awaiting_authorization", "ready", "completed"} {
		var count int
		require.NoError(t, f.Pool.QueryRow(ctx,
			`SELECT count(*) FROM event_webhook_deliveries WHERE agent_id=$1 AND tool_state=$2`, agentID, state).Scan(&count))
		require.Equal(t, 2, count)
	}
	next, found, err := f.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(f.Now))
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, executionstore.ModelWorkContinue, next.Model.Kind)
}

func TestBlockedDatabaseToolDoesNotBlockAnotherAgent(t *testing.T) {
	ctx := t.Context()
	f, slow := databaseToolClaimFixture(t, []model.ToolCall{
		{ID: "slow", Name: "list_agents", Input: json.RawMessage(`{}`)},
	}, "")
	profile := f.createConfigAndProfileBookmark(t, ctx, "Neighbor", "neighbor", `instruction: Answer.
model:
  provider_config: openai-prod
  name: neighbor
`)
	other, err := f.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: kernelTestProjectID, ProfileID: profile.ID, AgentConfigID: profile.CurrentConfigID,
		LaunchedBy: kernelTestUserPrincipal(kernelTestUserID), IdempotencyKey: "neighbor",
	})
	require.NoError(t, err)
	_, _, _, err = f.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID: kernelTestProjectID, AgentID: other.Agent.ID, Actor: kernelTestOmnaraActorParams(t, kernelTestUserID),
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"hello"}]`), IdempotencyKey: "neighbor",
	})
	require.NoError(t, err)

	blocked := make(chan struct{})
	release := make(chan struct{})
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	input := kernelTestClaimInput(f.Now)
	input.DatabaseTools = func(
		claim executionstore.ClaimedAgentWork, call executionstore.ToolCallRecord,
	) (executionstore.DatabaseToolPlan, bool, error) {
		plan, eligible, err := tools.PlanDatabaseTool(claim, call)
		if err != nil || !eligible {
			return nil, false, err
		}
		return func(
			ctx context.Context, r *executionstore.ToolCallReader,
		) (executionstore.ToolCallCompletionInput, bool, error) {
			close(blocked)
			select {
			case <-release:
				return plan(ctx, r)
			case <-ctx.Done():
				return executionstore.ToolCallCompletionInput{}, false, ctx.Err()
			}
		}, true, nil
	}
	pending := integrationdb.RunAsync(func() (executionstore.ClaimedAgentWork, error) {
		work, _, err := f.Store.Execution().ClaimNextAgentWork(waitCtx, input)
		return work, err
	})
	select {
	case <-blocked:
	case <-waitCtx.Done():
		t.Fatal("tool did not reach its plan")
	}
	work, found, err := f.Store.Execution().ClaimNextAgentWork(waitCtx, kernelTestClaimInput(f.Now))
	close(release)
	result := integrationdb.Await(t, pending, "slow tool")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, other.Agent.ID, work.AgentID)
	require.Equal(t, executionstore.AgentWorkModel, work.Kind)
	require.NoError(t, result.Err)
	require.Equal(t, slow, result.Value.AgentID)
	requireToolContinuation(t, f, result.Value)
}

func TestDatabaseToolClaimChecksCurrentCallerConfig(t *testing.T) {
	ctx := t.Context()
	f, agentID := databaseToolClaimFixture(t, []model.ToolCall{
		{ID: "list", Name: "list_agents", Input: json.RawMessage(`{}`)},
	}, "")
	// Keep the original call and its pinned config. The locked caller now
	// has a different config which no longer grants access to subagents.
	current := f.createConfigAndProfileBookmark(t, ctx, "No subagents", "no-subagents", `instruction: Work alone.
model:
  provider_config: openai-prod
  name: database-tools
`)
	_, err := f.Pool.Exec(ctx, "UPDATE agents SET current_config_id=$1 WHERE id=$2", current.CurrentConfigID, agentID)
	require.NoError(t, err)
	input := kernelTestClaimInput(f.Now)
	input.DatabaseTools = tools.PlanDatabaseTool
	claim, found, err := f.Store.Execution().ClaimNextAgentWork(ctx, input)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, executionstore.AgentWorkTool, claim.Kind)
	var completed bool
	require.NoError(t, f.Pool.QueryRow(ctx,
		"SELECT EXISTS (SELECT 1 FROM tool_call_results WHERE agent_id=$1)", agentID).Scan(&completed))
	require.False(t, completed)
}
