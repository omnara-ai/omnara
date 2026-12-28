//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestProjectAgentsMessageEachOtherConcurrently(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f := newProcessDaemonFixture(t, ctx, "project-agent-peer-locks")
	ids := []uuid.UUID{
		uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		uuid.MustParse("ffffffff-ffff-ffff-ffff-ffffffffffff"),
	}
	inputs := make([]executionstore.ExecuteToolCallInput, 2)
	for i, id := range ids {
		targetID, err := publicid.Encode(publicid.KindAgent, ids[1-i])
		require.NoError(t, err)
		source := "instruction: Coordinate agents.\nmodel: {provider_config: openai-prod, name: gpt-test}\n" +
			fmt.Sprintf("agents: {agent_ids: [%s]}\ntools: {send_agent_message: {}}\n", targetID)
		config := mustCreateAgentConfigFromYAML(t, ctx, f.Store, source)
		unit, err := f.Store.Execution().IntegrationBeginUnit(ctx)
		require.NoError(t, err)
		_, err = unit.CreateAgent(ctx, agentexecution.CreateAgentInput{
			ID: id, ProjectID: testProjectID, ConfigID: config.ID, Name: fmt.Sprintf("Peer %d", i),
		})
		require.NoError(t, err)
		require.NoError(t, unit.Commit(ctx, "create peer"))
		lock, err := f.Store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, id, testWorkerProcessID, time.Minute)
		require.NoError(t, err)
		calls := createReadyToolCallsForTest(t, ctx, f.Store, id, f.UserID, config.ID, lock, fmt.Sprint(i),
			[]toolCallSpecForTest{{Label: "send", Name: "send_agent_message",
				Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Hello"}`, targetID))}})
		inputs[i] = executionstore.ExecuteToolCallInput{
			ProjectID: testProjectID, AgentID: id, ToolCallID: calls["send"], RuntimeLockID: lock.ID,
		}
	}
	blocker := integrationdb.BeginTx(t, ctx, f.Store.pool)
	_, err := blocker.Exec(ctx, `SELECT id FROM agents WHERE id=$1 FOR UPDATE`, ids[0])
	require.NoError(t, err)
	run := func(i int) error {
		_, err := f.Store.Execution().IntegrationExecuteToolCallOnce(ctx, inputs[i],
			executionstore.SendAgentMessageForToolCall(
				executionstore.SendAgentMessageInput{TargetAgentID: ids[1-i], Message: "Hello"},
				sentMessageCompletion))
		return err
	}
	first := integrationdb.RunAsyncError(func() error { return run(0) })
	second := integrationdb.RunAsyncError(func() error { return run(1) })
	integrationdb.WaitForNamedLockWaiters(t, ctx, f.Store.pool, "LockAgentInProject", 2)
	_, err = blocker.Exec(ctx, `SELECT id FROM agents WHERE id=$1 FOR UPDATE NOWAIT`, ids[1])
	require.NoError(t, err)
	require.NoError(t, blocker.Commit(ctx))
	require.NoError(t, integrationdb.Await(t, first, "first peer message"))
	require.NoError(t, integrationdb.Await(t, second, "second peer message"))
	require.NoError(t, run(0))
	var count int
	require.NoError(t,
		f.Store.pool.QueryRow(ctx, `SELECT count(*) FROM agent_inputs WHERE source_link_kind='message_from'`).Scan(&count),
	)
	require.Equal(t, 2, count)
}

func TestProjectAgentPeerTraceLinks(t *testing.T) {
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, "peer-trace")
	targetID := uuid.New()
	targetPublicID, err := publicid.Encode(publicid.KindAgent, targetID)
	require.NoError(t, err)
	config := mustCreateAgentConfigFromYAML(t, ctx, f.Store,
		"instruction: Coordinate agents.\nmodel: {provider_config: openai-prod, name: gpt-test}\n"+
			"agents: {agent_ids: ["+targetPublicID+"]}\ntools: {send_agent_message: {}}")
	senderID := uuid.New()
	unit, err := f.Store.Execution().IntegrationBeginUnit(ctx)
	require.NoError(t, err)
	for _, id := range []uuid.UUID{senderID, targetID} {
		_, err = unit.CreateAgent(ctx, agentexecution.CreateAgentInput{
			ID: id, ProjectID: testProjectID, ConfigID: config.ID, Name: "Peer",
		})
		require.NoError(t, err)
	}
	require.NoError(t, unit.Commit(ctx, "create peers"))
	senderLock, err := f.Store.Execution().AcquireAgentRuntimeLock(
		ctx, testProjectID, senderID, testWorkerProcessID, time.Minute,
	)
	require.NoError(t, err)
	callID := createReadyToolCallsForTest(t, ctx, f.Store, senderID, f.UserID, config.ID, senderLock, "trace",
		[]toolCallSpecForTest{{Label: "send", Name: "send_agent_message",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Hello"}`, targetPublicID)),
		}})["send"]
	_, err = f.Store.Execution().IntegrationExecuteToolCallOnce(ctx, executionstore.ExecuteToolCallInput{
		ProjectID: testProjectID, AgentID: senderID, RuntimeLockID: senderLock.ID, ToolCallID: callID,
	},
		executionstore.SendAgentMessageForToolCall(
			executionstore.SendAgentMessageInput{TargetAgentID: targetID, Message: "Hello"},
			sentMessageCompletion))
	require.NoError(t, err)
	targetLock, err := f.Store.Execution().AcquireAgentRuntimeLock(
		ctx, testProjectID, targetID, testWorkerProcessID, time.Minute,
	)
	require.NoError(t, err)
	admitted, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, f.Store, testProjectID, targetID, targetLock.ID)
	require.True(t, found)
	record, err := f.Store.Execution().GetToolCall(ctx, testProjectID, senderID, callID)
	require.NoError(t, err)
	sender, err := f.Store.Execution().LoadTurnTrace(ctx, testProjectID, senderID, record.TurnID)
	require.NoError(t, err)
	require.Len(t, sender.ToolCalls, 1)
	require.Len(t, sender.ToolCalls[0].Links, 1)
	require.Equal(t, "message_to", sender.ToolCalls[0].Links[0].Kind)
	require.Equal(t, admitted.Turn.ID, sender.ToolCalls[0].Links[0].TurnID)
	recipient, err := f.Store.Execution().LoadTurnTrace(ctx, testProjectID, targetID, admitted.Turn.ID)
	require.NoError(t, err)
	require.Len(t, recipient.Links, 1)
	require.Equal(t, "message_from", recipient.Links[0].Kind)
	require.Equal(t, callID, recipient.Links[0].ToolCallID)
}

func sentMessageCompletion(executionstore.AgentRecord) (executionstore.ToolCallCompletionInput, error) {
	return executionstore.ToolCallCompletionInput{Outcome: executionstore.ToolResultOutcomeSucceeded, ResultContentParts: json.RawMessage(`[{"type":"text","text":"sent"}]`)}, nil
}

func TestListAgentsRelationPagePlans(t *testing.T) {
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, t.Name())
	profile := func(name string) uuid.UUID {
		return mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, f.Store, name, name, testAgentConfigYAML()).ID
	}
	common, rare := profile("common"), profile("rare")
	tx := integrationdb.BeginTx(t, ctx, f.Store.pool)
	_, err := tx.Exec(ctx, `INSERT INTO agents(id,org_id,project_id,root_agent_id,parent_agent_id,
		subagent_key,agent_profile_id,state,archived_at,current_config_id,created_at,updated_at)
		SELECT sample.id,parent.org_id,parent.project_id,CASE WHEN n > 4996 THEN parent.id ELSE sample.id END,
			CASE WHEN n > 4996 THEN parent.id END,CASE WHEN n > 4996 THEN 'fork' ELSE '' END,
			CASE WHEN n > 4992 THEN $3::uuid ELSE $2::uuid END,
			CASE WHEN n = 4999 THEN 'archived' ELSE 'active' END,CASE WHEN n = 4999 THEN now() END,
			parent.current_config_id,CASE WHEN n = 5500 THEN now()-interval '1 hour' ELSE now() END,now()
		FROM agents parent CROSS JOIN (
			SELECT ('00000000-0000-4000-8000-' || lpad(to_hex(n),12,'0'))::uuid AS id,n FROM generate_series(1,5500) n
		) sample WHERE parent.id=$1`, f.AgentID, common, rare)
	require.NoError(t, err)
	// Archived siblings and roots sharing a profile must not crowd live pages.
	_, err = tx.Exec(ctx, `INSERT INTO agents(id, org_id, project_id, root_agent_id, parent_agent_id,
		subagent_key, agent_profile_id, state, archived_at, current_config_id, created_at, updated_at)
		SELECT sample.id, parent.org_id, parent.project_id,
			CASE WHEN child THEN parent.id ELSE sample.id END,
			CASE WHEN child THEN parent.id END, CASE WHEN child THEN 'fork' ELSE '' END,
			$2, 'archived', now(), parent.current_config_id, now()-interval '1 day', now()
		FROM agents parent CROSS JOIN (
			SELECT gen_random_uuid() AS id, n % 2 = 0 AS child FROM generate_series(1,1000) n
		) sample WHERE parent.id=$1`, f.AgentID, rare)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, "ANALYZE agents")
	require.NoError(t, err)
	ids := func(numbers ...int) []uuid.UUID {
		var result []uuid.UUID
		for _, n := range numbers {
			result = append(result, uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012x", n)))
		}
		return result
	}
	array := func(values []uuid.UUID) string {
		names := make([]string, len(values))
		for i, id := range values {
			names[i] = id.String()
		}
		return "{" + strings.Join(names, ",") + "}"
	}
	type grant struct {
		all           bool
		ids, profiles []uuid.UUID
	}
	all := grant{all: true}
	exact := grant{ids: ids(4994, 4995, 4996)}
	profiles := grant{profiles: []uuid.UUID{rare}}
	bothProfiles := grant{profiles: []uuid.UUID{common, rare}}
	mixed := grant{ids: ids(4992, 4994), profiles: []uuid.UUID{rare}}
	query := integrationdb.GeneratedQuery(t, "../internal/dbsqlc/agent_tools.sql.go", "ListConfiguredToolAgents")
	_, err = tx.Exec(ctx, "PREPARE list_allowed AS "+query)
	require.NoError(t, err)
	children := integrationdb.GeneratedQuery(t, "../internal/dbsqlc/agent_tools.sql.go", "ListToolSubagents")
	_, err = tx.Exec(ctx, "PREPARE list_children AS "+children)
	require.NoError(t, err)
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		_, err := tx.Exec(ctx, "SET LOCAL plan_cache_mode="+mode)
		require.NoError(t, err)
		for _, test := range []struct {
			name, relation    string
			original, current grant
			after             int
			want              []uuid.UUID
		}{
			{"children", "subagent", all, all, 0, ids(5500, 4997, 4998)},
			{"children continuation", "subagent", all, all, 4998, ids(5000, 5001, 5002)},
			{"last children", "subagent", all, all, 5498, ids(5499)},
			{"all peers", "peer", all, all, 0, ids(1, 2, 3)},
			{"all relations", "all", all, all, 4995, ids(4996, 4997, 4998)},
			{"sparse IDs", "peer", exact, exact, 0, ids(4994, 4995, 4996)},
			{"sparse profile", "peer", profiles, profiles, 0, ids(4993, 4994, 4995)},
			{"multiple profile ranges", "peer", all, bothProfiles, 0, ids(1, 2, 3)},
			{"profile intersection", "peer", bothProfiles, profiles, 0, ids(4993, 4994, 4995)},
			{"profile to IDs", "peer", profiles, exact, 0, ids(4994, 4995, 4996)},
			{"IDs to profile", "peer", exact, profiles, 0, ids(4994, 4995, 4996)},
			{"disjoint profiles with cross-granted IDs", "peer",
				grant{ids: ids(4991, 4994), profiles: []uuid.UUID{rare}},
				grant{ids: ids(4993, 4995), profiles: []uuid.UUID{common}}, 0, ids(4991, 4993, 4995)},
			{"overlapping ID and profile", "peer", mixed, mixed, 0, ids(4992, 4993, 4994)},
			{"continuation with overlap", "peer", mixed, mixed, 4994, ids(4995, 4996)},
			{"project to selectors", "peer", all, mixed, 0, ids(4992, 4993, 4994)},
			{"selectors to project", "peer", mixed, all, 0, ids(4992, 4993, 4994)},
		} {
			t.Run(mode+"/"+test.name, func(t *testing.T) {
				var cursorAt *time.Time
				var cursorID *uuid.UUID
				if test.after != 0 {
					cursorID = &ids(test.after)[0]
					require.NoError(t, tx.QueryRow(ctx, "SELECT created_at FROM agents WHERE id=$1", cursorID).Scan(&cursorAt))
				}
				execute := "EXECUTE list_children($1,$2,$3,$4,3)"
				args := []any{pgx.QueryExecModeSimpleProtocol, testProjectID, f.AgentID, cursorAt, cursorID}
				if test.relation != "subagent" {
					execute = "EXECUTE list_allowed($1,$2,$3,$4,3,$5,$6,$7,$8,$9,$10,$11)"
					args = append(args, test.relation != "peer", test.original.all, test.current.all,
						array(test.original.ids), array(test.current.ids),
						array(test.original.profiles), array(test.current.profiles))
				}
				rows, err := tx.Query(ctx, execute, args...)
				require.NoError(t, err)
				got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (uuid.UUID, error) {
					var id uuid.UUID
					err := row.Scan(&id, nil, nil, nil, nil, nil, nil, nil, nil, nil)
					return id, err
				})
				require.NoError(t, err)
				require.Equal(t, test.want, got)
				var raw json.RawMessage
				err = tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+execute, args...).Scan(&raw)
				require.NoError(t, err)
				plan := integrationdb.ReadPlan(t, raw)
				var examined float64
				plan.Walk(func(node integrationdb.PlanNode) {
					if node.Type == "Bitmap Index Scan" {
						require.LessOrEqual(t, node.Rows*node.Loops, 40.0, "%s", raw)
					}
					if node.Relation == "agents" {
						examined += (node.Rows + node.Removed) * node.Loops
					}
				})
				t.Logf("returned %d agents, examined %g agent rows", len(got), examined)
				require.LessOrEqual(t, examined, 40.0, "%s", raw)
			})
		}
	}
}
