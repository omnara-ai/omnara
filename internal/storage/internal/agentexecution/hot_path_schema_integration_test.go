//go:build integration

package agentexecution_test

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCaptureExecutionOpeningBoundaries(t *testing.T) {
	t.Parallel()
	f, agent, _ := commandFixture(t)
	u, h := f.handle(t, agent)
	initial := receiveCommand(t, h, "queued", "initial")
	_, err := h.AdmitInputs(t.Context())
	require.NoError(t, err)
	first := receiveCommand(t, h, "steering", "first")
	second := receiveCommand(t, h, "steering", "second")
	turn, err := h.AdmitInputs(t.Context())
	require.NoError(t, err)
	require.Len(t, turn.Inputs, 2)
	require.NoError(t, u.Commit(t.Context(), "admit steering inputs"))

	check := func(project uuid.UUID, stop, watermark int64, want ...uuid.UUID) {
		t.Helper()
		var rows []executiondb.CaptureExecutionOpeningRow
		batch := executiondb.New().CaptureExecutionOpening(t.Context(), f.pool, []executiondb.CaptureExecutionOpeningParams{{
			ProjectID: project, AgentID: agent, TurnID: turn.TurnID, StopSequence: stop, Watermark: &watermark,
		}})
		batch.Query(func(_ int, got []executiondb.CaptureExecutionOpeningRow, err error) {
			require.NoError(t, err)
			rows = got
		})
		require.NoError(t, batch.Close())
		require.Len(t, rows, len(want))
		for i, id := range want {
			require.Equal(t, id, rows[i].ID)
		}
	}
	start, end := turn.Inputs[0].Event.Sequence, turn.Inputs[1].Event.Sequence
	check(f.project, 0, start, initial.ID, first.ID)
	check(f.project, start, end, second.ID)
	check(f.project, end, end, first.ID, second.ID)
	check(f.project, start, start, first.ID)
	check(uuid.New(), 0, end)

	checkFacts := func(stop, covered int64, want []uuid.UUID) {
		t.Helper()
		facts := executiondb.New().LoadExecutionFacts(t.Context(), f.pool, []executiondb.LoadExecutionFactsParams{{
			ProjectID: f.project, AgentID: agent, TurnID: &turn.TurnID,
			StopSequence: stop, MaxContextInputSequence: covered,
		}})
		facts.QueryRow(func(_ int, row executiondb.LoadExecutionFactsRow, err error) {
			require.NoError(t, err)
			require.Equal(t, want, row.OpeningIds)
		})
		require.NoError(t, facts.Close())
	}
	checkFacts(0, 0, []uuid.UUID{initial.ID, first.ID, second.ID})
	checkFacts(start, 0, []uuid.UUID{second.ID})
	checkFacts(0, start, []uuid.UUID{})
	checkFacts(end, 0, []uuid.UUID{})
}

func TestOpeningAndCompactionHistoryCost(t *testing.T) {
	f := migratedExecutionFixture(t)
	agent := f.create(t, uuid.New(), uuid.Nil)
	turn := uuid.New()
	ctx := t.Context()
	tx := integrationdb.BeginTx(t, ctx, f.pool)
	const watermark = 5000
	const batchEnd = 2 * watermark
	_, err := tx.Exec(ctx, `
WITH inputs AS (
  INSERT INTO agent_inputs(project_id, agent_id, state, input_kind, delivery_mode, queued_at)
  SELECT $1, $2, 'received', 'content', 'steering', now() FROM generate_series(1, $5::int)
  RETURNING id
), openings AS (
  INSERT INTO agent_events(agent_id, turn_id, sequence, event_kind, agent_input_id,
                           is_opening_event, idempotency_key, created_at)
  SELECT $2, CASE WHEN seq > $4 THEN $6 WHEN seq >= $4-1 THEN $3 ELSE uuidv7() END, seq, 'agent_input', id, true,
         'agent_input:' || id, now()
  FROM (SELECT id, row_number() OVER () AS seq FROM inputs) numbered
  RETURNING id, agent_id, turn_id, sequence
)
INSERT INTO agent_turns(id, agent_id, turn_sequence, latest_event_id, latest_semantic_event_id)
SELECT turn_id, agent_id, row_number() OVER (ORDER BY sequence), id, id
FROM openings WHERE sequence < $4-1 OR sequence IN ($4, $5)
`, f.project, agent, turn, watermark, batchEnd, uuid.New())
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
UPDATE agent_inputs i SET state='resolved', admitted_event_id=e.id, admitted_at=e.created_at, resolved_at=e.created_at
FROM agent_events e WHERE e.agent_id=$1 AND e.agent_input_id=i.id AND i.state='received'
`, agent)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, "UPDATE agents SET next_event_sequence=$2 WHERE id=$1", agent, batchEnd+1)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	_, err = f.pool.Exec(ctx, "VACUUM ANALYZE agent_events, agent_inputs, agent_turns")
	require.NoError(t, err)

	tx = integrationdb.BeginTx(t, ctx, f.pool)
	check := func(path, name string, rows, budget int, args ...any) {
		t.Helper()
		query := integrationdb.GeneratedQuery(t, path, name)
		if name == "LoadExecutionFacts" {
			var openings int
			err := tx.QueryRow(ctx, "SELECT cardinality(opening_ids) FROM ("+query+") facts", args...).Scan(&openings)
			require.NoError(t, err)
			require.Equal(t, 2, openings)
		}
		for mode, raw := range integrationdb.PreparedPlans(t, tx, query, args...) {
			plan := integrationdb.ReadPlan(t, raw)
			require.Equal(t, float64(rows), plan.Rows, "%s %s", name, mode)
			require.Less(t, plan.Hit+plan.Read, budget, "%s %s: %s", name, mode, raw)
			plan.Walk(func(node integrationdb.PlanNode) {
				require.Less(t, node.Loops, float64(100), "%s %s: %s", name, mode, raw)
				work := (node.Rows + node.Removed + node.JoinRemoved) * node.Loops
				require.Less(t, work, float64(budget), "%s %s: %s", name, mode, raw)
			})
		}
	}
	check("internal/executiondb/batch.go", "CaptureExecutionOpening", 1, 100,
		watermark, agent, watermark-1, f.project, turn)
	check("internal/executiondb/batch.go", "CaptureExecutionOpening", 2, 100,
		watermark, agent, watermark, f.project, turn)
	check("internal/executiondb/batch.go", "LoadExecutionFacts", 1, 100,
		agent, turn, nil, f.project, watermark-2, watermark-2)
	for _, cutoff := range []int{watermark / 2, watermark/2 + 1, watermark - 1} {
		check("../dbsqlc/events.sql.go", "ListCompactionAtomicGroups", 1, watermark-cutoff+100,
			watermark, f.project, agent, cutoff)
	}
	check("../dbsqlc/events.sql.go", "ListCompactionAtomicGroups", 1, 100,
		batchEnd, f.project, agent, batchEnd-1)
	groups, err := dbsqlc.New(tx).ListCompactionAtomicGroups(ctx, dbsqlc.ListCompactionAtomicGroupsParams{
		ProjectID: f.project, AgentID: agent, LastCheckpointEnd: batchEnd - 1, InputEventSequence: batchEnd,
	})
	require.NoError(t, err)
	require.Equal(t, []dbsqlc.ListCompactionAtomicGroupsRow{{
		GroupKind: "turn_opening", StartSequence: watermark + 1, EndSequence: batchEnd,
	}}, groups)
}

func TestExecutionLeaseDeleteHistoryBound(t *testing.T) {
	f, agent, lease := commandFixture(t)
	u, h := f.handle(t, agent)
	receiveCommand(t, h, "queued", "input")
	_, err := h.AdmitInputs(t.Context())
	require.NoError(t, err)
	prepared := prepareCommand(t, h, lease)
	require.NoError(t, u.Commit(t.Context(), "prepare fixture"))
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	output := uuid.New()
	_, err = tx.Exec(t.Context(), `
INSERT INTO model_outputs(id,agent_id,model_call_context_id,stop_reason,created_at) VALUES($1,$2,$3,
'tool_use',now())
`, output, agent, prepared.Context.ID)
	require.NoError(t, err)
	release := integrationdb.GeneratedQuery(t, "internal/executiondb/commands_runtime.sql.go", "DeleteExecutionRuntime")
	previous := 0
	for _, size := range []int{1000, 100000} {
		_, err = tx.Exec(t.Context(), `
INSERT INTO tool_calls(project_id,agent_id,model_output_id,provider_call_id,name,input,type,state,created_at)
SELECT $5,$1,$2,'history-'||n,'tool','{}','built_in','awaiting_authorization',now() FROM
generate_series($3::int,$4::int) n
`, agent, output, previous+1, size, f.project)
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), `
INSERT INTO content_blocks(agent_id,owner_kind,owner_model_output_id,ordinal,block_kind,tool_call_id,
created_at)
SELECT agent_id,'model_output',model_output_id,split_part(provider_call_id,'-',2)::int,'tool_call',id,
created_at FROM tool_calls WHERE agent_id=$1 AND state='awaiting_authorization'
`, agent)
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), `
UPDATE tool_calls SET state='completed' WHERE agent_id=$1 AND state='awaiting_authorization'
`, agent)
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), `
INSERT INTO tool_call_results(agent_id,tool_call_id,outcome,completed_at)
SELECT agent_id,id,'succeeded',now() FROM tool_calls WHERE agent_id=$1 AND NOT EXISTS(SELECT 1 FROM
tool_call_results r WHERE r.agent_id=$1 AND r.tool_call_id=tool_calls.id)
`, agent)
		require.NoError(t, err)
		previous = size
		_, err = tx.Exec(t.Context(), `ANALYZE tool_calls; SET LOCAL plan_cache_mode=force_generic_plan`)
		require.NoError(t, err)
		var raw []byte
		require.NoError(t, tx.QueryRow(t.Context(), `
EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) SELECT 1 FROM ONLY tool_calls x WHERE runtime_lock_id=$1 FOR KEY
SHARE OF x
`, lease).Scan(&raw))
		results, err := tx.Conn().PgConn().Exec(t.Context(), `
EXPLAIN (GENERIC_PLAN,FORMAT JSON)
 SELECT 1 FROM ONLY tool_calls x WHERE runtime_lock_id=$1 FOR KEY SHARE OF x
`).ReadAll()
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Contains(t, string(results[0].Rows[0][0]), "tool_calls_runtime_reference_idx")
		t.Logf("history=%d RI probe: %s", size, raw)
		assert.NotContains(t, string(raw), `"Node Type": "Seq Scan"`)
		assert.LessOrEqual(t, integrationdb.PlanBuffers(t, raw), 10)
		for mode, raw := range integrationdb.PreparedPlans(t, tx, release, agent, lease) {
			plan := integrationdb.ReadPlan(t, raw)
			require.Len(t, plan.Plans, 1, "%s history=%d: %s", mode, size, raw)
			input := plan.Plans[0]
			require.Equal(t, float64(1), input.Rows*input.Loops, "%s history=%d: %s", mode, size, raw)
			assert.LessOrEqual(t, plan.Hit+plan.Read, 20, "%s history=%d: %s", mode, size, raw)
		}
	}
	_, err = tx.Exec(t.Context(), `
WITH call AS (INSERT INTO tool_calls(project_id,agent_id,model_output_id,provider_call_id,name,input,type,state,
created_at)
 VALUES($3,$1,$2,'live','tool','{}','built_in','awaiting_authorization',now()) RETURNING id,created_at)
INSERT INTO content_blocks(agent_id,owner_kind,owner_model_output_id,ordinal,block_kind,tool_call_id,
created_at)
 SELECT $1,'model_output',$2,100001,'tool_call',id,created_at FROM call
`, agent, output, f.project)
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `
UPDATE tool_calls SET state='ready' WHERE agent_id=$1 AND provider_call_id='live'
`, agent)
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `
UPDATE tool_calls SET state='running',runtime_lock_id=$2 WHERE agent_id=$1 AND provider_call_id='live'
`, agent, lease)
	require.NoError(t, err)
	var raw []byte
	query := integrationdb.GeneratedQuery(t, "internal/executiondb/commands_runtime.sql.go",
		"ListExecutionUnfinishedTools")
	require.NoError(t, tx.QueryRow(t.Context(), "EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) "+query, agent,
		nil, lease).Scan(&raw))
	t.Logf("running tools plan=%s", raw)
	require.LessOrEqual(t, integrationdb.PlanBuffers(t, raw), 20)
	require.NotContains(t, string(raw), `"Node Type": "Seq Scan"`)
	_, err = tx.Exec(t.Context(), `DELETE FROM agent_runtime_locks WHERE agent_id=$1 AND id=$2`, agent, lease)
	require.ErrorContains(t, err, "tool_calls_runtime_lock_id_fkey")
}

func TestContextInsertAvoidsSharedScopeLocks(t *testing.T) {
	t.Parallel()
	f := migratedExecutionFixture(t)
	_, err := f.pool.Exec(t.Context(), `CREATE EXTENSION pageinspect`)
	require.NoError(t, err)
	query := `
INSERT INTO model_call_contexts(id,org_id,project_id,agent_id,turn_id,operation_kind,attempt_number,
agent_config_id,configured_model_revision_id,input_event_sequence,runtime_lock_id,created_at,
opening_input_ids,opening_event_sequence)
 VALUES($1,$2,$3,$4,$5,'normal',1,$6,$7,1,$8,now(),ARRAY[$9::uuid],1)
`
	type opening struct{ agent, turn, input uuid.UUID }
	var openings []opening
	for range 2 {
		agent := f.create(t, uuid.New(), uuid.Nil)
		turn, input := f.opening(t, agent, 1, uuid.Nil, "content")
		openings = append(openings, opening{agent, turn, input})
	}
	for _, o := range openings {
		agent, turn, input := o.agent, o.turn, o.input
		tx, err := f.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(t.Context()) })
		_, err = tx.Exec(t.Context(), `SELECT id FROM agents WHERE id=$1 FOR UPDATE`, agent)
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), query, uuid.New(), f.org, f.project, agent, turn, f.config,
			f.revision, uuid.New(), input)
		require.NoError(t, err)
	}
	for _, table := range []string{"orgs", "projects", "agent_configs"} {
		n := integrationdb.MultiXacts(t, f.pool, table)
		t.Logf("%s MultiXact tuples=%d", table, n)
		if table == "agent_configs" {
			require.Positive(t, n, table)
		} else {
			require.Zero(t, n, table)
		}
	}
}

func TestCreateExecutionAttemptDistinguishesMissingRevisionAndLostLease(t *testing.T) {
	t.Parallel()
	f := migratedExecutionFixture(t)
	agent := f.create(t, uuid.New(), uuid.Nil)
	tx := integrationdb.BeginTx(t, t.Context(), f.pool)
	q := executiondb.New()
	params := executiondb.CreateExecutionAttemptParams{
		RootAgentID: agent, AgentID: agent, ProjectID: f.project, ConfigID: f.config,
		ID: uuid.New(), TurnID: uuid.New(), Operation: "normal", Attempt: 1,
		Watermark: 1, OpeningSequence: 1, RuntimeID: uuid.New(),
	}
	revision, err := q.CreateExecutionAttempt(t.Context(), tx, params)
	require.NoError(t, err)
	require.Equal(t, f.revision, revision.CurrentRevisionID)
	require.Nil(t, revision.AttemptCreatedAt)
	params.ConfigID = uuid.New()
	_, err = q.CreateExecutionAttempt(t.Context(), tx, params)
	require.ErrorIs(t, err, pgx.ErrNoRows)
}

func TestExecutionBudgetReachedPlan(t *testing.T) {
	f := migratedExecutionFixture(t)
	ctx := t.Context()
	root := f.create(t, uuid.New(), uuid.Nil)
	family := []uuid.UUID{root, f.create(t, uuid.New(), root), f.create(t, uuid.New(), root)}
	seed, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = seed.Rollback(ctx) }()
	_, err = seed.Exec(ctx, `SET LOCAL synchronous_commit = on`)
	require.NoError(t, err)
	_, err = seed.Exec(ctx, `
INSERT INTO projects(org_id,name,created_at,updated_at)
SELECT $1,'budget-plan-'||n,now(),now() FROM generate_series(1,20) n`, f.org)
	require.NoError(t, err)
	_, err = seed.Exec(ctx, `
INSERT INTO hourly_model_costs(org_id,project_id,hour,effective_cost_usd)
SELECT $1,scope.id,hour,1
FROM generate_series(date_trunc('hour', now()) - interval '1 year',date_trunc('hour', now()),interval '1 hour') hour
CROSS JOIN (SELECT id FROM projects WHERE org_id=$1 UNION ALL SELECT NULL::uuid) scope`, f.org)
	require.NoError(t, err)
	_, err = seed.Exec(ctx, `
INSERT INTO hourly_model_costs(org_id,project_id,agent_id,configured_model_revision_id,hour,effective_cost_usd)
SELECT $1,$2,agent,$4,hour,1
FROM generate_series(date_trunc('hour', now()) - interval '30 days',date_trunc('hour', now()),interval '1 hour') hour
CROSS JOIN unnest($3::uuid[]) agent`, f.org, f.project, family, f.revision)
	require.NoError(t, err)
	require.NoError(t, seed.Commit(ctx))
	_, err = f.pool.Exec(ctx, `VACUUM ANALYZE hourly_model_costs`)
	require.NoError(t, err)
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `
WITH ids AS (SELECT gen_random_uuid() AS id FROM generate_series(1,2000)),
other AS (INSERT INTO agents(id,root_agent_id,org_id,project_id,state,current_config_id,created_at,updated_at)
 SELECT id,id,$1,$2,'active',$3,now(),now() FROM ids RETURNING id)
INSERT INTO budgets(org_id,project_id,agent_id,interval,amount_usd) SELECT $1,$2,id,'month',1 FROM other`,
		f.org, f.project, f.config)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
INSERT INTO budgets(org_id,project_id,agent_id,interval,amount_usd) VALUES
($1,NULL,NULL,'month',1000000),($1,NULL,NULL,'lifetime',1000000),($1,$2,NULL,'day',1000000),
($1,$2,$3,'month',1000000)`,
		f.org, f.project, root)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `ANALYZE projects; ANALYZE agents; ANALYZE budgets;
SET LOCAL plan_cache_mode=force_generic_plan`)
	require.NoError(t, err)
	plan := func(path, name string, args ...any) []byte {
		var raw []byte
		require.NoError(t, tx.QueryRow(ctx, "EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) "+
			integrationdb.GeneratedQuery(t, path, name), args...).Scan(&raw))
		usesBudgetIndex := false
		integrationdb.ReadPlan(t, raw).Walk(func(node integrationdb.PlanNode) {
			if node.Relation == "budgets" || node.Relation == "hourly_model_costs" {
				require.NotEqual(t, "Seq Scan", node.Type, "%s %s", name, raw)
			}
			if node.Relation == "budgets" {
				require.LessOrEqual(t, node.Removed, float64(16), "%s %s", name, raw)
			}
			usesBudgetIndex = usesBudgetIndex || node.Index == "budgets_scope_interval_idx"
		})
		require.True(t, usesBudgetIndex, "%s %s", name, raw)
		return raw
	}
	raw := plan("internal/executiondb/commands_models.sql.go", "ExecutionBudgetReached", f.org, f.project, nil, root)
	t.Logf("budget check plan=%s", raw)
	usesScopeIndex := false
	integrationdb.ReadPlan(t, raw).Walk(func(node integrationdb.PlanNode) {
		usesScopeIndex = usesScopeIndex || node.Index == "hourly_model_costs_scope_hour_idx"
	})
	require.True(t, usesScopeIndex, "%s", raw)
	require.LessOrEqual(t, integrationdb.PlanBuffers(t, raw), 200, "a year of hourly spend sums from the index alone")
	plan("../dbsqlc/budgets.sql.go", "ListScopedBudgets", f.org, f.project, nil, root, nil, nil, 51)
	plan("internal/executiondb/commands_models.sql.go", "CreateExecutionAttempt",
		root, f.project, f.config, uuid.New(), uuid.New(), "normal", 1, 1, nil, uuid.New(), []uuid.UUID{}, 1, root)
}

func (f executionFixture) usageProfile(t *testing.T, name string) uuid.UUID {
	t.Helper()
	id, version := uuid.New(), uuid.New()
	_, err := f.pool.Exec(t.Context(), `WITH profile AS (
INSERT INTO agent_profiles(id,project_id,name,current_version_id,created_at,updated_at) VALUES($1,$2,$3,$4,now(),now()))
INSERT INTO agent_profile_versions(id,project_id,profile_id,generation,agent_config_id,created_at)
VALUES($4,$2,$1,1,$5,now())`, id, f.project, name, version, f.config)
	require.NoError(t, err)
	return id
}

func TestBudgetSpendFollowsTheTopLevelAgent(t *testing.T) {
	t.Parallel()
	f := migratedExecutionFixture(t)
	ctx := t.Context()
	rootProfile := f.usageProfile(t, "budget-root")
	childProfile := f.usageProfile(t, "budget-child")
	grandchildProfile := f.usageProfile(t, "budget-grandchild")
	root := f.createWithProfile(t, uuid.New(), uuid.Nil, rootProfile)
	child := f.createWithProfile(t, uuid.New(), root, childProfile)
	grandchild := f.createWithProfile(t, uuid.New(), child, grandchildProfile)
	loner := f.create(t, uuid.New(), uuid.Nil)
	openings := map[uuid.UUID][2]uuid.UUID{}
	for _, agent := range []uuid.UUID{root, child, grandchild, loner} {
		turn, input := f.opening(t, agent, 1, uuid.Nil, "content")
		openings[agent] = [2]uuid.UUID{turn, input}
	}
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	for agent, cost := range map[uuid.UUID]string{root: "1", child: "2", grandchild: "8", loner: "4"} {
		finishPricedCall(t, tx, f, agent, openings[agent], cost)
	}
	pending := map[[2]string]int{}
	rows, err := tx.Query(ctx, `
SELECT coalesce(agent_profile_id::text,''),agent_id::text FROM pending_model_costs WHERE org_id=$1 AND project_id=$2`,
		f.org, f.project)
	require.NoError(t, err)
	for rows.Next() {
		var call [2]string
		require.NoError(t, rows.Scan(&call[0], &call[1]))
		pending[call]++
	}
	require.NoError(t, rows.Err())
	require.Equal(t, map[[2]string]int{
		{rootProfile.String(), root.String()}:       1,
		{rootProfile.String(), child.String()}:      1,
		{rootProfile.String(), grandchild.String()}: 1,
		{"", loner.String()}:                        1,
	}, pending, "each call keeps its own agent and counts toward its top-level agent's profile")
	spent := func(projectID, profileID, agentID any) string {
		var cost string
		require.NoError(t, tx.QueryRow(ctx,
			`SELECT effective_cost_usd::text FROM budget_interval_cost($1,$2,$3,$4,'lifetime')`,
			f.org, projectID, profileID, agentID).Scan(&cost))
		return cost
	}
	expectSpend := func(message string) {
		require.Equal(t, "15.000000000000000", spent(nil, nil, nil), message)
		require.Equal(t, "15.000000000000000", spent(f.project, nil, nil), message)
		require.Equal(t, "11.000000000000000", spent(f.project, rootProfile, nil), message)
		require.Equal(t, "0", spent(f.project, childProfile, nil), message)
		require.Equal(t, "0", spent(f.project, grandchildProfile, nil), message)
		require.Equal(t, "11.000000000000000", spent(f.project, nil, root), message)
		require.Equal(t, "0", spent(f.project, nil, child), message)
		require.Equal(t, "4.000000000000000", spent(f.project, nil, loner), message)
	}
	expectSpend("pending calls count before they merge")
	merged, err := dbsqlc.New(tx).MergeHourlyModelCosts(ctx, dbsqlc.MergeHourlyModelCostsParams{LimitCount: 100})
	require.NoError(t, err)
	require.Equal(t, int64(4), merged)
	expectSpend("merging moves spend into scope totals without changing it")
	agentBuckets := map[string]string{}
	rows, err = tx.Query(ctx, `
SELECT agent_id::text, effective_cost_usd::text FROM hourly_model_costs
WHERE org_id=$1 AND project_id=$2 AND agent_profile_id IS NULL AND agent_id IS NOT NULL`, f.org, f.project)
	require.NoError(t, err)
	for rows.Next() {
		var agent, cost string
		require.NoError(t, rows.Scan(&agent, &cost))
		agentBuckets[agent] = cost
	}
	require.NoError(t, rows.Err())
	require.Equal(t, map[string]string{
		root.String(): "1.000000000000000", child.String(): "2.000000000000000",
		grandchild.String(): "8.000000000000000", loner.String(): "4.000000000000000",
	}, agentBuckets, "every agent's bucket holds only its own spend")
}

func TestMergeKeepsDrainingOtherOrgsWhenOneOrgsTotalsOutgrowACallsCost(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	large := migratedExecutionFixture(t)
	other := seedExecutionFixture(t, large.pool, seedExecutionFixtureConfig(t))
	maxCost := "999999999999999.999999999999999"
	type call struct {
		f     executionFixture
		agent uuid.UUID
		cost  string
	}
	calls := []call{
		{large, large.create(t, uuid.New(), uuid.Nil), maxCost},
		{large, large.create(t, uuid.New(), uuid.Nil), maxCost},
		{other, other.create(t, uuid.New(), uuid.Nil), "1"},
	}
	openings := make([][2]uuid.UUID, len(calls))
	for i, c := range calls {
		turn, input := c.f.opening(t, c.agent, 1, uuid.Nil, "content")
		openings[i] = [2]uuid.UUID{turn, input}
	}
	tx, err := large.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	for i, c := range calls {
		finishPricedCall(t, tx, c.f, c.agent, openings[i], c.cost)
	}

	merged, err := dbsqlc.New(tx).MergeHourlyModelCosts(ctx, dbsqlc.MergeHourlyModelCostsParams{LimitCount: 100})
	require.NoError(t, err)
	require.Equal(t, int64(3), merged)
	for org, want := range map[uuid.UUID]string{
		large.org: "1999999999999999.999999999999998",
		other.org: "1.000000000000000",
	} {
		var spent, pending string
		require.NoError(t, tx.QueryRow(ctx, `
SELECT (SELECT effective_cost_usd::text FROM budget_interval_cost($1,NULL,NULL,NULL,'lifetime')),
       (SELECT count(*)::text FROM pending_model_costs WHERE org_id=$1)`, org).Scan(&spent, &pending))
		require.Equal(t, want, spent)
		require.Equal(t, "0", pending, "every org's pending costs merge")
	}
}

func TestEveryCallWithUsageIsQueued(t *testing.T) {
	t.Parallel()
	f := migratedExecutionFixture(t)
	ctx := t.Context()
	agent, unpriced := f.create(t, uuid.New(), uuid.Nil), f.create(t, uuid.New(), uuid.Nil)
	turn, input := f.opening(t, agent, 1, uuid.Nil, "content")
	opening := [2]uuid.UUID{turn, input}
	turn, input = f.opening(t, unpriced, 1, uuid.Nil, "content")
	unpricedOpening := [2]uuid.UUID{turn, input}
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	priced, free, reported := "0.5", "0", "0.25"
	finishCall(t, tx, f, agent, opening, finishedCall{sequence: 1, cost: &priced, input: 10})
	finishCall(t, tx, f, agent, opening, finishedCall{sequence: 2, cost: &free, input: 10})
	finishCall(t, tx, f, agent, opening, finishedCall{sequence: 3})
	finishCall(t, tx, f, agent, opening, finishedCall{sequence: 4, reported: &reported, input: 10})
	finishCall(t, tx, f, unpriced, unpricedOpening, finishedCall{sequence: 1, input: 10, output: 5})
	var queued []string
	rows, err := tx.Query(ctx, `SELECT coalesce(effective_cost_usd::text, 'NULL') FROM pending_model_costs
ORDER BY effective_cost_usd NULLS LAST`)
	require.NoError(t, err)
	for rows.Next() {
		var cost string
		require.NoError(t, rows.Scan(&cost))
		queued = append(queued, cost)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"0.000000000000000", "0.250000000000000", "0.500000000000000", "NULL"}, queued,
		"every call with usage is queued with its cost, a free one at $0, one with only a reported cost at "+
			"that cost, and an unpriced one without; a call without usage isn't")
	spent := func(agent uuid.UUID) string {
		var cost string
		require.NoError(t, tx.QueryRow(ctx,
			`SELECT effective_cost_usd::text FROM budget_interval_cost($1,$2,NULL,$3,'lifetime')`,
			f.org, f.project, agent).Scan(&cost))
		return cost
	}
	require.Equal(t, "0.750000000000000", spent(agent))
	merged, err := dbsqlc.New(tx).MergeHourlyModelCosts(ctx, dbsqlc.MergeHourlyModelCostsParams{LimitCount: 100})
	require.NoError(t, err)
	require.Equal(t, int64(4), merged)
	require.Equal(t, "0.750000000000000", spent(agent))
	require.Equal(t, "0", spent(unpriced), "an agent with only unpriced calls merges as $0")
}

func TestMergeCountsEveryCallByModelAndHour(t *testing.T) {
	t.Parallel()
	f := migratedExecutionFixture(t)
	ctx := t.Context()
	agent := f.create(t, uuid.New(), uuid.Nil)
	turn, input := f.opening(t, agent, 1, uuid.Nil, "content")
	opening := [2]uuid.UUID{turn, input}
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	other := uuid.New()
	_, err = tx.Exec(ctx, `
INSERT INTO configured_model_revisions(id,org_id,configured_model_id,model_provider_config_id,provider_model_slug,
 context_window_tokens,max_output_tokens,default_max_output_tokens,created_at)
SELECT $1,org_id,configured_model_id,model_provider_config_id,'other',context_window_tokens,max_output_tokens,
 default_max_output_tokens,now() FROM configured_model_revisions WHERE id=$2`, other, f.revision)
	require.NoError(t, err)
	merge := func(want int64) {
		t.Helper()
		merged, err := dbsqlc.New(tx).MergeHourlyModelCosts(ctx, dbsqlc.MergeHourlyModelCostsParams{LimitCount: 100})
		require.NoError(t, err)
		require.Equal(t, want, merged)
	}
	first := time.Now().UTC().Truncate(time.Hour).Add(-2*time.Hour + 30*time.Minute)
	second := first.Add(time.Hour)
	priced, partial, free, reported := "0.5", "0.2", "0", "0.1"
	full := finishedCall{sequence: 1, at: &first, cost: &priced, reported: &priced, input: 100, cacheRead: 40,
		cacheWrite: 10, output: 20, reasoning: 5}
	finishCall(t, tx, f, agent, opening, full)
	merge(1)
	finishCall(t, tx, f, agent, opening, finishedCall{sequence: 2, at: &first, input: 10, output: 5})
	finishCall(t, tx, f, agent, opening, finishedCall{sequence: 3, at: &first, revision: other, cost: &free,
		input: 7, output: 3})
	finishCall(t, tx, f, agent, opening, finishedCall{sequence: 4, at: &first, cost: &partial, reported: &partial,
		input: 100, cacheRead: 30, output: 10, splitUnknown: true})
	finishCall(t, tx, f, agent, opening, finishedCall{sequence: 5, at: &first, reported: &reported, input: 4,
		output: 2})
	finishCall(t, tx, f, agent, opening, finishedCall{sequence: 6, at: &first, cacheRead: 5, cacheWrite: 3, reasoning: 7})
	full.sequence, full.at = 7, &second
	finishCall(t, tx, f, agent, opening, full)
	spent := func() string {
		var cost string
		require.NoError(t, tx.QueryRow(ctx,
			`SELECT effective_cost_usd::text FROM budget_interval_cost($1,$2,NULL,$3,'lifetime')`,
			f.org, f.project, agent).Scan(&cost))
		return cost
	}
	totals := func(relation string) map[string]string {
		t.Helper()
		byScope := map[string]string{}
		rows, err := tx.Query(ctx, `
SELECT CASE WHEN agent_id IS NULL THEN coalesce(project_id::text, 'org')
            WHEN configured_model_revision_id=$3 THEN 'agent' ELSE 'agent other' END
       || CASE WHEN hour=$4 THEN ' first' WHEN hour=$5 THEN ' second' ELSE ' ' || hour::text END,
       concat_ws(' ', sum(model_calls), sum(model_calls_with_effective_cost), sum(input_tokens_total),
                 sum(uncached_input_tokens), sum(cache_read_input_tokens), sum(cache_write_input_tokens),
                 sum(output_tokens_total), sum(reasoning_output_tokens), trim_scale(sum(effective_cost_usd)),
                 sum(model_calls_with_reported_cost), trim_scale(sum(provider_reported_cost_usd)))
FROM `+relation+` WHERE org_id=$1 AND (project_id IS NULL OR project_id=$2) GROUP BY 1`,
			f.org, f.project, f.revision, first.Truncate(time.Hour), second.Truncate(time.Hour))
		require.NoError(t, err)
		for rows.Next() {
			var scope, sums string
			require.NoError(t, rows.Scan(&scope, &sums))
			byScope[scope] = sums
		}
		require.NoError(t, rows.Err())
		return byScope
	}
	want := map[string]string{
		"org first":                    "6 4 229 71 75 13 47 12 0.8 3 0.8",
		f.project.String() + " first":  "6 4 229 71 75 13 47 12 0.8 3 0.8",
		"agent first":                  "5 3 222 64 75 13 44 12 0.8 3 0.8",
		"agent other first":            "1 1 7 7 0 0 3 0 0 0 0",
		"org second":                   "1 1 100 50 40 10 20 5 0.5 1 0.5",
		f.project.String() + " second": "1 1 100 50 40 10 20 5 0.5 1 0.5",
		"agent second":                 "1 1 100 50 40 10 20 5 0.5 1 0.5",
	}
	require.Equal(t, "1.300000000000000", spent())
	require.Equal(t, want, totals("hourly_model_costs_with_pending"), "pending calls read as if already merged")
	merge(6)
	require.Equal(t, "1.300000000000000", spent(), "merging doesn't change budget spend")
	require.Equal(t, want, totals("hourly_model_costs"), "each call lands in the UTC hour it started; an unpriced "+
		"call adds tokens and a call but not a priced call; a call with only a reported cost is priced at it; a "+
		"partial receipt adds its input total and reads; each model gets its own agent row; later merges add to "+
		"existing rows")
	require.Equal(t, want, totals("hourly_model_costs_with_pending"), "merged calls aren't counted twice")
}

func TestFirstModelUsageAt(t *testing.T) {
	t.Parallel()
	f := migratedExecutionFixture(t)
	ctx := t.Context()
	store := storage.NewStore(f.pool).Execution()
	emptyProject := uuid.New()
	storagefixture.InsertProject(t, ctx, f.pool, f.org, emptyProject, "Empty", "empty", f.now)
	profile := f.usageProfile(t, "usage")
	f.createWithProfile(t, uuid.UUID{15: 2}, uuid.Nil, profile)
	root := f.createWithProfile(t, uuid.UUID{15: 1}, uuid.Nil, profile)
	child := f.create(t, uuid.New(), root)
	childOnly := f.usageProfile(t, "child-only")
	otherRoot := f.createWithProfile(t, uuid.New(), uuid.Nil, childOnly)
	otherChild := f.create(t, uuid.New(), otherRoot)
	parentHour := f.now.Truncate(time.Hour).Add(-time.Hour)
	childHour := parentHour.Add(-time.Hour)
	otherHour := childHour.Add(-time.Hour)
	until := parentHour.Add(time.Hour)
	record := func(agent uuid.UUID, at time.Time) {
		t.Helper()
		turn, input := f.opening(t, agent, 1, uuid.Nil, "content")
		tx, err := f.pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		call := finishCall(t, tx, f, agent, [2]uuid.UUID{turn, input}, finishedCall{sequence: 1, at: &at, input: 1})
		_, err = tx.Exec(ctx, `
WITH output AS (
    INSERT INTO model_outputs(agent_id,model_call_context_id,stop_reason,created_at)
    VALUES ($1,$2,'end_turn',now()) RETURNING id
)
INSERT INTO agent_events(agent_id,turn_id,sequence,event_kind,model_output_id,created_at)
SELECT $1,$3,2,'model_output',id,now() FROM output`, agent, call, turn)
		require.NoError(t, err)
		require.NoError(t, tx.Commit(ctx))
	}
	merge := func(want int64) {
		t.Helper()
		count, err := dbsqlc.New(f.pool).MergeHourlyModelCosts(ctx, dbsqlc.MergeHourlyModelCostsParams{LimitCount: 10})
		require.NoError(t, err)
		require.Equal(t, want, count)
	}
	first := func(projects, profiles []uuid.UUID, children bool, end, want time.Time) {
		t.Helper()
		got, ok, err := store.FirstModelUsageAt(ctx, executionstore.ModelUsageSeriesFilter{
			OrgID: f.org, AllProjects: projects == nil, ProjectIDs: projects, AgentProfileIDs: profiles,
			IncludeProfileSubagents: children, Until: end,
		})
		require.NoError(t, err)
		require.Equal(t, !want.IsZero(), ok)
		require.True(t, got.Equal(want), "first hour = %s, want %s", got, want)
	}
	projects := []uuid.UUID{f.project}
	profiles := []uuid.UUID{profile}
	record(root, parentHour)
	first(projects, nil, false, until, parentHour)
	merge(1)
	first(projects, profiles, false, until, parentHour)
	record(child, childHour)
	record(otherChild, otherHour)
	check := func() {
		t.Helper()
		first(nil, nil, false, until, otherHour)
		first(projects, nil, false, until, otherHour)
		first([]uuid.UUID{f.project, emptyProject}, nil, false, until, otherHour)
		first([]uuid.UUID{emptyProject}, profiles, false, until, time.Time{})
		first([]uuid.UUID{emptyProject}, profiles, true, until, time.Time{})
		for _, scope := range [][]uuid.UUID{nil, projects} {
			first(scope, []uuid.UUID{childOnly, profile}, false, until, parentHour)
			first(scope, []uuid.UUID{childOnly, profile}, true, until, otherHour)
			first(scope, profiles, true, until, childHour)
			first(scope, profiles, false, until, parentHour)
			first(scope, profiles, false, parentHour, time.Time{})
			first(scope, profiles, true, childHour, time.Time{})
		}
	}
	check()
	merge(2)
	check()
}

func TestScopedUsagePlans(t *testing.T) {
	f := migratedExecutionFixture(t)
	ctx := t.Context()
	emptyProject := uuid.UUID{15: 1}
	storagefixture.InsertProject(t, ctx, f.pool, f.org, emptyProject, "Empty", "empty", f.now)
	store := storage.NewStore(f.pool)
	agentInNewProject := func(project uuid.UUID, name string) uuid.UUID {
		t.Helper()
		storagefixture.InsertProject(t, ctx, f.pool, f.org, project, name, name, f.now)
		other := f
		other.project = project
		other.config = storagefixture.SeedAgentConfig(t, ctx, store.Models(), store.Execution(), f.org, project,
			executionFixtureSource).ID
		return other.create(t, uuid.New(), uuid.Nil)
	}
	sparseProject := uuid.Max
	sparseAgent := agentInNewProject(sparseProject, "Sparse")
	for i := range 75 {
		agentInNewProject(uuid.New(), fmt.Sprintf("idle-%d", i))
	}
	for range 12 {
		other := seedExecutionFixture(t, f.pool, seedExecutionFixtureConfig(t))
		other.createWithProfile(t, uuid.New(), uuid.Nil, other.usageProfile(t, "unrelated"))
	}
	childFirst := f.usageProfile(t, "child-first")
	laterRoot := f.createWithProfile(t, uuid.New(), uuid.Nil, childFirst)
	earlyChild := f.create(t, uuid.New(), laterRoot)
	idle := f.usageProfile(t, "idle")
	f.createWithProfile(t, uuid.New(), uuid.Nil, idle)
	profile := f.usageProfile(t, "usage")
	root := f.createWithProfile(t, uuid.New(), uuid.Nil, profile)
	family := []uuid.UUID{root, f.create(t, uuid.New(), root)}
	const queuedProfiles, hourlyProfiles = 50, 2000
	rows, err := f.pool.Query(ctx, `WITH profile AS (
INSERT INTO agent_profiles(id,project_id,name,current_version_id,created_at,updated_at)
SELECT gen_random_uuid(),$1,'bystander-'||n,gen_random_uuid(),now(),now() FROM generate_series(1,$3::int) n
RETURNING id,current_version_id)
INSERT INTO agent_profile_versions(id,project_id,profile_id,generation,agent_config_id,created_at)
SELECT current_version_id,$1,id,1,$2,now() FROM profile RETURNING profile_id`,
		f.project, f.config, queuedProfiles+hourlyProfiles)
	require.NoError(t, err)
	bystanderProfiles, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	bystanders := make([]uuid.UUID, queuedProfiles)
	for index, bystanderProfile := range bystanderProfiles[:queuedProfiles] {
		bystanders[index] = f.createWithProfile(t, uuid.New(), uuid.Nil, bystanderProfile)
	}
	openings := make(map[uuid.UUID][2]uuid.UUID)
	for _, agent := range slices.Concat(bystanders, family) {
		turn, input := f.opening(t, agent, 1, uuid.Nil, "content")
		openings[agent] = [2]uuid.UUID{turn, input}
	}
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, "SET LOCAL TIME ZONE 'UTC'")
	require.NoError(t, err)
	const burst = 1000
	busy := bystanders[0]
	for index := range burst {
		finishCall(t, tx, f, busy, openings[busy], finishedCall{sequence: int64(index + 1), input: 10})
	}
	_, err = tx.Exec(ctx, `
WITH ids AS (SELECT gen_random_uuid() AS id, profile_id FROM unnest($6::uuid[]) AS profiles(profile_id)),
other AS (INSERT INTO agents(id,root_agent_id,org_id,project_id,agent_profile_id,state,current_config_id,
 created_at,updated_at)
 SELECT id,id,$1,$2,profile_id,'active',$3,now(),now() FROM ids RETURNING id),
hours AS (SELECT hour FROM generate_series(date_trunc('hour', now()) - interval '23 hours',
 date_trunc('hour', now()), interval '1 hour') hour)
INSERT INTO hourly_model_costs(org_id,project_id,agent_id,configured_model_revision_id,hour,
 model_calls,effective_cost_usd)
SELECT $1,$2,agent,$5,hour,1,1 FROM hours
CROSS JOIN (SELECT id FROM other UNION ALL SELECT unnest($4::uuid[])) a(agent)`,
		f.org, f.project, f.config, family, f.revision, bystanderProfiles[queuedProfiles:])
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
INSERT INTO hourly_model_costs(org_id,project_id,agent_id,configured_model_revision_id,hour,
 model_calls,effective_cost_usd)
SELECT $1::uuid,$2::uuid,CASE WHEN n = 0 THEN $3::uuid ELSE $4::uuid END,$5::uuid,
       date_trunc('hour',now()) - interval '31 days' + n * interval '1 hour',1,1
FROM generate_series(0,720) n
UNION ALL
SELECT $1,$6,$7,$5,hour,1,1
FROM generate_series(date_trunc('hour',now()) - interval '30 days',
 date_trunc('hour',now()) - interval '23 hours',interval '1 hour') hour`,
		f.org, f.project, earlyChild, laterRoot, f.revision, sparseProject, sparseAgent)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
INSERT INTO hourly_model_costs(org_id,project_id,agent_profile_id,hour,model_calls,effective_cost_usd)
SELECT c.org_id,c.project_id,root.agent_profile_id,c.hour,sum(c.model_calls),sum(c.effective_cost_usd)
FROM hourly_model_costs c
JOIN agents agent ON agent.id=c.agent_id
JOIN agents root ON root.id=agent.root_agent_id
GROUP BY c.org_id,c.hour,GROUPING SETS ((),(c.project_id),(c.project_id,root.agent_profile_id))
HAVING grouping(root.agent_profile_id)=1 OR root.agent_profile_id IS NOT NULL`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `ANALYZE agents, hourly_model_costs, pending_model_costs, projects, agent_profiles,
configured_models, configured_model_revisions, model_provider_configs`)
	require.NoError(t, err)
	plan := func(name, args string, want, queued, maxScans int) integrationdb.PlanNode {
		t.Helper()
		_, err := tx.Exec(ctx, "PREPARE "+name+" AS "+integrationdb.GeneratedQuery(t, "../dbsqlc/model_usage.sql.go", name))
		require.NoError(t, err)
		defer func() { _, _ = tx.Exec(ctx, "DEALLOCATE "+name) }()
		var raw []byte
		require.NoError(t, tx.QueryRow(ctx, "EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) EXECUTE "+name+"("+args+")").Scan(&raw))
		read, examined, scans := 0, 0, 0
		tree := integrationdb.ReadPlan(t, raw)
		tree.Walk(func(node integrationdb.PlanNode) {
			if node.Loops == 0 {
				return
			}
			if name == "SumModelCallUsageByBucket" {
				require.LessOrEqual(t, node.JoinRemoved*node.Loops, float64(100*(want+queued)),
					"chart joins should not compare every bucket with every agent: %s", raw)
			}
			switch node.Relation {
			case "hourly_model_costs":
				scans += int(node.Loops)
				require.Zero(t, node.Removed, "%s %s", name, raw)
				read += int(node.Rows * node.Loops)
			case "pending_model_costs":
				require.Zero(t, node.Removed, "%s %s", name, raw)
				examined += int(node.Rows * node.Loops)
			case "configured_model_revisions", "configured_models", "model_provider_configs", "projects", "agent_profiles":
				if name == "SumModelCallUsageByBucket" {
					require.Equal(t, float64(1), node.Loops, "%s looks up %s once: %s", name, node.Relation, raw)
				}
			}
		})
		require.LessOrEqual(t, scans, maxScans, "%s hourly scans: %s", name, raw)
		require.Equal(t, want, read, "%s reads only the requested buckets: %s", name, raw)
		require.Equal(t, queued, examined, "%s examines only the requested agents' pending calls: %s", name, raw)
		return tree
	}
	sparsePlan := func(name, args string, want, maxScans int) {
		t.Helper()
		tree := plan(name, args, want, 0, maxScans)
		agentRows, agentBuffers := 0, 0
		tree.Walk(func(node integrationdb.PlanNode) {
			if node.Relation == "agents" {
				agentRows += int((node.Rows + node.Removed) * node.Loops)
				agentBuffers += node.Hit + node.Read
			}
		})
		require.LessOrEqual(t, agentRows, 4, "%s agent rows", name)
		require.LessOrEqual(t, agentBuffers, 32, "%s agent buffers", name)
		require.LessOrEqual(t, tree.Hit+tree.Read, 128, "%s shared buffers", name)
	}
	org, projects := fmt.Sprintf("'%s'", f.org), fmt.Sprintf("ARRAY['%s']::uuid[]", f.project)
	thisHour := "date_trunc('hour', now())"
	lastHours := "date_trunc('hour', now()) - interval '1 hour'"
	lastDay := "date_trunc('hour', now()) - interval '23 hours'"
	firstRootHour := "date_trunc('hour', now()) - interval '31 days' + interval '1 hour'"
	until := "date_trunc('hour', now()) + interval '1 hour'"
	modes := []string{"force_custom_plan", "force_generic_plan"}
	for _, mode := range modes {
		_, err = tx.Exec(ctx, "SET LOCAL plan_cache_mode="+mode)
		require.NoError(t, err)
		sparsePlan("FirstModelUsageAtForProfileRoots", fmt.Sprintf("%s,%s,ARRAY['%s','%s']::uuid[],NULL",
			org, until, idle, bystanderProfiles[1]), 0, 2)
		sparsePlan("FirstModelUsageAtForProfileRoots", fmt.Sprintf("%s,%s,ARRAY['%s']::uuid[],NULL",
			org, firstRootHour, childFirst), 1, 3)
		sparsePlan("FirstModelUsageAtForProfileRoots", fmt.Sprintf("%s,%s,ARRAY['%s']::uuid[],NULL",
			org, until, childFirst), 2, 3)
	}
	otherAgents := slices.Concat(bystanders[1:], family)
	for _, agent := range otherAgents {
		finishCall(t, tx, f, agent, openings[agent], finishedCall{sequence: 1, input: 10})
	}
	pending := burst + len(otherAgents)
	hourly := hourlyProfiles + len(family)
	_, err = tx.Exec(ctx, "SET LOCAL plan_cache_mode=auto; ANALYZE pending_model_costs")
	require.NoError(t, err)
	plan("SumModelCallUsageByModel", fmt.Sprintf("%s,NULL,NULL,'%s',NULL,NULL,'%s',true,NULL", org, f.project, profile),
		2*24, 2, 1)
	for _, mode := range modes {
		_, err = tx.Exec(ctx, "SET LOCAL plan_cache_mode="+mode)
		require.NoError(t, err)
		plan("SumModelCallUsageByAgentTree", fmt.Sprintf("%s,%s,ARRAY['%s']::uuid[]", org, projects, root), 2*24, 2, 1)
		plan("SumModelCallUsageByAgentProfile", fmt.Sprintf("%s,%s,ARRAY['%s']::uuid[],NULL", org, projects, profile),
			24, 2, 1)
		plan("SumModelCallUsageByBucket", fmt.Sprintf("%s,%s,%s,%s,NULL,false,ARRAY[%s]",
			org, thisHour, until, projects, thisHour), hourly, pending, 1)
		for _, scope := range []string{"NULL", projects} {
			plan("SumModelCallUsageByBucket", fmt.Sprintf("%s,%s,%s,%s,NULL,false,ARRAY[%s,%s]",
				org, lastHours, until, scope, lastHours, thisHour), 2*hourly, pending, 1)
			sparsePlan("SumModelCallUsageByBucket", fmt.Sprintf("%s,%s,%s,%s,ARRAY['%s']::uuid[],false,ARRAY[%s]",
				org, lastDay, until, scope, idle, lastDay), 0, 1)
			sparsePlan("FirstModelUsageAtForProfileRoots", fmt.Sprintf("%s,%s,ARRAY['%s']::uuid[],%s",
				org, until, childFirst, scope), 2, 3)
			idleArgs := fmt.Sprintf("%s,%s,ARRAY['%s']::uuid[],%s", org, until, idle, scope)
			sparsePlan("FirstModelUsageAtForProfileRoots", idleArgs, 0, 1)
			sparsePlan("FirstModelUsageAtForProfiles", idleArgs, 0, 1)
		}
		plan("SumModelCallUsageByBucket", fmt.Sprintf("%s,%s,%s,%s,ARRAY['%s']::uuid[],true,ARRAY[%s]",
			org, lastDay, until, projects, profile, lastDay), 2*24, 2, 2)
		plan("FirstModelUsageAtForOrg", fmt.Sprintf("%s,%s", org, until), 1, pending, 1)
		for _, tc := range []struct {
			projects string
			want     int
			scans    int
		}{
			{emptyProject.String(), 0, 1},
			{sparseProject.String(), 1, 1},
			{sparseProject.String() + "," + emptyProject.String(), 1, 2},
		} {
			scope := fmt.Sprintf("'{%s}'::uuid[]", tc.projects)
			sparsePlan("SumModelCallUsageByBucket", fmt.Sprintf("%s,%s,%s,%s,NULL,false,ARRAY[%s]",
				org, lastDay, until, scope, lastDay), tc.want, 1)
			sparsePlan("FirstModelUsageAtForProjects", fmt.Sprintf("%s,%s,%s", scope, org, until),
				tc.want, tc.scans)
		}
	}
}

func finishPricedCall(t *testing.T, tx pgx.Tx, f executionFixture, agent uuid.UUID, opening [2]uuid.UUID, cost string) {
	t.Helper()
	finishCall(t, tx, f, agent, opening, finishedCall{sequence: 1, cost: &cost, input: 10})
}

type finishedCall struct {
	sequence                                        int64
	revision                                        uuid.UUID
	at                                              *time.Time
	cost, reported                                  *string
	input, cacheRead, cacheWrite, output, reasoning int32
	splitUnknown                                    bool
}

func finishCall(
	t *testing.T, tx pgx.Tx, f executionFixture, agent uuid.UUID, opening [2]uuid.UUID, call finishedCall,
) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	id := uuid.New()
	var lock uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `
INSERT INTO agent_runtime_locks(id,agent_id,worker_process_id,started_at,renewed_at,lease_expires_at)
VALUES($1,$2,$3,now(),now(),now()+interval '1 hour')
ON CONFLICT (agent_id) DO UPDATE SET renewed_at=now() RETURNING id`, uuid.New(), agent, uuid.New()).Scan(&lock))
	_, err := tx.Exec(ctx, `
INSERT INTO model_call_contexts(id,org_id,project_id,agent_id,turn_id,operation_kind,attempt_number,
agent_config_id,configured_model_revision_id,input_event_sequence,runtime_lock_id,created_at,
opening_input_ids,opening_event_sequence)
VALUES($1,$2,$3,$4,$5,'normal',1,$6,$7,$8,$9,coalesce($11,now()),ARRAY[$10::uuid],1)`,
		id, f.org, f.project, agent, opening[0], f.config, cmp.Or(call.revision, f.revision), call.sequence, lock,
		opening[1], call.at)
	require.NoError(t, err)
	count := func(n int32) *int32 {
		if n <= 0 {
			return nil
		}
		return &n
	}
	uncached, cacheWrite := count(call.input-call.cacheRead-call.cacheWrite), count(call.cacheWrite)
	if call.splitUnknown {
		uncached, cacheWrite = nil, nil
	}
	var kind *string
	if call.cost != nil {
		value := "estimated"
		if call.reported != nil {
			value = "provider_reported"
		}
		kind = &value
	}
	results := executiondb.New().FinishExecutionAttempt(ctx, tx, []executiondb.FinishExecutionAttemptParams{{
		State: "succeeded", ApiFormat: "openai-chat-completions", ApiVariant: "default",
		ErrorDetails: json.RawMessage(`{}`), ProviderMetadata: json.RawMessage(`{}`),
		InputTokens: count(call.input), UncachedTokens: uncached, CacheReadTokens: count(call.cacheRead),
		CacheWriteTokens: cacheWrite, OutputTokens: count(call.output), ReasoningTokens: count(call.reasoning),
		Cost: call.reported, EffectiveCost: call.cost, EffectiveCostKind: kind,
		AgentID: agent, ID: id, RuntimeID: lock,
	}})
	var finished int64
	results.QueryRow(func(_ int, n int64, rowErr error) { finished, err = n, rowErr })
	require.NoError(t, err)
	require.NoError(t, results.Close())
	require.Equal(t, int64(1), finished)
	return id
}
