//go:build integration

package dbmigrate_test

import (
	"database/sql"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/require"
)

const (
	queueModelCallCostsMigration = 85
	hourlyModelCostsMigration    = 86
	dropDailyModelCostsMigration = 88
	validateQueueFieldsMigration = 93
	dropQueueTriggerMigration    = 95
)

const dailyModelCostsUpsert = `
INSERT INTO daily_model_costs(org_id, project_id, agent_profile_id, agent_id, day, effective_cost_usd)
VALUES ($1, NULL, NULL, NULL, current_date, 1)
ON CONFLICT (org_id, project_id, agent_profile_id, agent_id, day) DO UPDATE
SET effective_cost_usd = daily_model_costs.effective_cost_usd + EXCLUDED.effective_cost_usd`

func TestHourlyModelCostsMigration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := integrationdb.OpenUnmigratedPool(t, ctx)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, applyProductionPostgresMigrationsThrough(t, ctx, db, queueModelCallCostsMigration-1))
	ids := storagefixture.ProjectIDs{
		OrgID: uuid.New(), ProjectID: uuid.New(), ProviderAdminUserID: uuid.New(),
		ProviderSecretID: uuid.New(), ProviderSecretVersionID: uuid.New(), ProviderConfigID: uuid.New(),
	}
	storagefixture.SeedProject(t, ctx, pool, ids, time.Now())
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(ctx, statement, args...)
		require.NoError(t, err)
	}
	modelID, first, second, definitionID, configID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`WITH model AS (
		INSERT INTO configured_models(id,org_id,model_provider_config_id,name,current_revision_id,
			management_kind,created_at,updated_at) VALUES($1,$2,$3,'usage',$5,'tenant',now(),now()))
		INSERT INTO configured_model_revisions(id,org_id,configured_model_id,model_provider_config_id,
			provider_model_slug,context_window_tokens,max_output_tokens,created_at)
		VALUES($4,$2,$1,$3,'usage-a',10000,1000,now()),($5,$2,$1,$3,'usage-b',10000,1000,now())`,
		modelID, ids.OrgID, ids.ProviderConfigID, first, second)
	exec(`INSERT INTO agent_config_definitions(id,org_id,project_id,configured_model_id,compiled_definition,
		effective_definition_hash,created_at)
		VALUES($1,$2,$3,$4,jsonb_build_object('instruction','Work','model',
			jsonb_build_object('configured_model_id',$5::text)),'usage-hash',now())`,
		definitionID, ids.OrgID, ids.ProjectID, modelID, modelID.String())
	exec(`INSERT INTO agent_configs(id,org_id,project_id,definition_id,created_at) VALUES($1,$2,$3,$4,now())`,
		configID, ids.OrgID, ids.ProjectID, definitionID)
	profile := func(name string) uuid.UUID {
		id, version := uuid.New(), uuid.New()
		exec(`WITH profile AS (
			INSERT INTO agent_profiles(id,project_id,name,current_version_id,created_at,updated_at)
			VALUES($1,$2,$3,$4,now(),now()))
			INSERT INTO agent_profile_versions(id,project_id,profile_id,generation,agent_config_id,created_at)
			VALUES($4,$2,$1,1,$5,now())`, id, ids.ProjectID, name, version, configID)
		return id
	}
	rootProfile, childProfile := profile("usage-root"), profile("usage-child")
	root, child := uuid.New(), uuid.New()
	exec(`INSERT INTO agents(id,root_agent_id,org_id,project_id,state,current_config_id,agent_profile_id,
		created_at,updated_at) VALUES($1,$1,$2,$3,'active',$4,$5,now(),now())`,
		root, ids.OrgID, ids.ProjectID, configID, rootProfile)
	exec(`INSERT INTO agents(id,root_agent_id,parent_agent_id,subagent_key,org_id,project_id,state,
		current_config_id,agent_profile_id,created_at,updated_at)
		VALUES($1,$2,$2,'fork',$3,$4,'active',$5,$6,now(),now())`,
		child, root, ids.OrgID, ids.ProjectID, configID, childProfile)
	openings := map[uuid.UUID][2]uuid.UUID{}
	for _, agent := range []uuid.UUID{root, child} {
		input, event, turn := uuid.New(), uuid.New(), uuid.New()
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		for _, statement := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO agent_inputs(id,project_id,agent_id,state,input_kind,delivery_mode,queued_at)
				VALUES($1,$2,$3,'received','content','queued',now())`, []any{input, ids.ProjectID, agent}},
			{`INSERT INTO agent_events(id,agent_id,turn_id,sequence,event_kind,idempotency_key,agent_input_id,
				is_opening_event,created_at)
				VALUES($1,$2,$3,1,'agent_input','agent_input:'||$4::text,$4::uuid,true,now())`,
				[]any{event, agent, turn, input}},
			{`INSERT INTO agent_turns(id,agent_id,turn_sequence,latest_event_id,latest_semantic_event_id)
				VALUES($1,$2,1,$3,$3)`, []any{turn, agent, event}},
			{`UPDATE agent_inputs SET state='resolved',admitted_event_id=$2,admitted_at=now(),resolved_at=now()
				WHERE id=$1`, []any{input, event}},
		} {
			_, err = tx.ExecContext(ctx, statement.sql, statement.args...)
			require.NoError(t, err)
		}
		require.NoError(t, tx.Commit())
		openings[agent] = [2]uuid.UUID{turn, input}
	}
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -10)
	at := func(hours, minutes int) time.Time {
		return day.Add(time.Duration(hours)*time.Hour + time.Duration(minutes)*time.Minute)
	}
	type call struct {
		agent, revision                        uuid.UUID
		at                                     time.Time
		input, output, cacheRead, reasoningOut any
		reported, cost, kind                   any
		splitUnknown                           bool
	}
	sequence := 0
	start := func(c call) uuid.UUID {
		sequence++
		id := uuid.New()
		exec(`INSERT INTO model_call_contexts(id,org_id,project_id,agent_id,operation_kind,attempt_number,
			agent_config_id,configured_model_revision_id,input_event_sequence,runtime_lock_id,state,created_at,
			turn_id,opening_input_ids,opening_event_sequence)
			VALUES($1,$2,$3,$4,'normal',1,$5,$6,$7,$8,'started',$9,$10,ARRAY[$11::uuid],1)`,
			id, ids.OrgID, ids.ProjectID, c.agent, configID, c.revision, sequence, uuid.New(), c.at,
			openings[c.agent][0], openings[c.agent][1])
		return id
	}
	record := func(c call) uuid.UUID {
		id := start(c)
		exec(`UPDATE model_call_contexts SET state='failed',recovery_kind='retry',retry_at=now(),
			error_kind='provider',error_message='cut off',
			api_format='openai-chat-completions',api_variant='openai',input_tokens_total=$2,
			uncached_input_tokens=CASE WHEN $9 THEN NULL ELSE $2::integer-$3::integer END,
			cache_read_input_tokens=$3,output_tokens_total=$4,reasoning_output_tokens=$5,
			provider_reported_cost_usd=$6::numeric,effective_cost_usd=$7::numeric,effective_cost_kind=$8,
			completed_at=created_at+interval '1 second' WHERE id=$1`,
			id, c.input, c.cacheRead, c.output, c.reasoningOut, c.reported, c.cost, c.kind, c.splitUnknown)
		return id
	}
	record(call{agent: root, revision: first, at: at(10, 0), input: 100, output: 20, cacheRead: 40,
		reasoningOut: 0, cost: "0.5", kind: "estimated"})
	record(call{agent: root, revision: first, at: at(23, 30), input: 10, output: 5, cacheRead: 0,
		reasoningOut: 0, cost: "0", kind: "custom"})
	record(call{agent: root, revision: first, at: at(25, 0), input: 7, output: 3, cacheRead: 0, reasoningOut: 0})
	unpriced := record(call{agent: root, revision: first, at: at(25, 10), cacheRead: 5, reasoningOut: 7})
	record(call{agent: root, revision: second, at: at(36, 0), input: 50, output: 10, cacheRead: 0,
		reasoningOut: 4, reported: "0.25", cost: "0.25", kind: "provider_reported"})
	record(call{agent: child, revision: first, at: at(53, 0), input: 5, output: 5, cacheRead: 0, reasoningOut: 0,
		reported: "0.1"})
	pending := record(call{agent: child, revision: first, at: at(66, 0), input: 8, output: 2, cacheRead: 0,
		reasoningOut: 0, cost: "0.3", kind: "estimated"})
	record(call{agent: child, revision: second, at: at(81, 0)})
	exec(`INSERT INTO pending_model_costs(model_call_context_id,org_id,project_id,agent_profile_id,agent_id,day,
		effective_cost_usd) VALUES($1,$2,$3,$4,$5,$6,0.3)`,
		pending, ids.OrgID, ids.ProjectID, rootProfile, child, at(48, 0))
	exec(`INSERT INTO daily_model_costs(org_id,day,effective_cost_usd) VALUES($1,$2,99)`, ids.OrgID, day)

	require.NoError(t, applyProductionPostgresMigrationsThrough(t, ctx, db, queueModelCallCostsMigration))
	merged := record(call{agent: root, revision: first, at: at(82, 0), input: 100, output: 10, cacheRead: 30,
		reasoningOut: 0, reported: "0.2", cost: "0.2", kind: "provider_reported", splitUnknown: true})
	exec(`DELETE FROM pending_model_costs WHERE model_call_context_id = $1`, merged)
	record(call{agent: root, revision: first, at: at(83, 0), input: 1, output: 1, cacheRead: 0, reasoningOut: 0,
		cost: "0.05", kind: "estimated"})
	exec(`WITH finished AS (
UPDATE model_call_contexts SET state='failed',recovery_kind='retry',retry_at=now(),error_kind='provider',
  error_message='cut off',api_format='openai-chat-completions',api_variant='openai',input_tokens_total=4,
  uncached_input_tokens=4,output_tokens_total=2,provider_reported_cost_usd=0.1,effective_cost_usd=0.1,
  effective_cost_kind='provider_reported',completed_at=created_at+interval '1 second'
WHERE id=$1 RETURNING id,org_id,project_id,agent_id,created_at,effective_cost_usd
), pending AS (
INSERT INTO pending_model_costs(model_call_context_id,org_id,project_id,agent_profile_id,agent_id,day,
  effective_cost_usd)
SELECT id,org_id,project_id,$2,agent_id,(created_at AT TIME ZONE 'UTC')::date,effective_cost_usd FROM finished
)
SELECT count(*) FROM finished`, start(call{agent: root, revision: second, at: at(84, 0)}), rootProfile)

	require.NoError(t, applyProductionPostgresMigrationsThrough(t, ctx, db, hourlyModelCostsMigration))

	name := map[uuid.UUID]string{root: "root", child: "child", first: "a", second: "b",
		rootProfile: "root-profile", childProfile: "child-profile"}
	rows := func(query string, args ...any) []string {
		t.Helper()
		result, err := db.QueryContext(ctx, query, args...)
		require.NoError(t, err)
		defer func() { _ = result.Close() }()
		columns, err := result.Columns()
		require.NoError(t, err)
		var out []string
		for result.Next() {
			values := make([]sql.NullString, len(columns))
			pointers := make([]any, len(values))
			for i := range values {
				pointers[i] = &values[i]
			}
			require.NoError(t, result.Scan(pointers...))
			fields := make([]string, len(values))
			for i, value := range values {
				fields[i] = value.String
				if id, err := uuid.Parse(value.String); err == nil {
					fields[i] = name[id]
				}
			}
			out = append(out, strings.Join(fields, " "))
		}
		require.NoError(t, result.Err())
		return out
	}
	agents := rows(`
SELECT agent_id, configured_model_revision_id, extract(epoch FROM hour - $2::timestamptz)::int / 3600,
       model_calls, model_calls_with_effective_cost, input_tokens_total, uncached_input_tokens,
       cache_read_input_tokens, cache_write_input_tokens, output_tokens_total, reasoning_output_tokens,
       trim_scale(effective_cost_usd), model_calls_with_reported_cost, trim_scale(provider_reported_cost_usd)
FROM hourly_model_costs WHERE org_id = $1 AND agent_id IS NOT NULL`, ids.OrgID, day)
	sort.Strings(agents)
	require.Equal(t, []string{
		"child a 53 1 1 5 5 0 0 5 0 0.1 1 0.1",
		"root a 10 1 1 100 60 40 0 20 0 0.5 0 0",
		"root a 23 1 1 10 10 0 0 5 0 0 0 0",
		"root a 25 2 0 12 7 5 0 10 7 0 0 0",
		"root a 82 1 1 100 0 30 0 10 0 0.2 1 0.2",
		"root b 36 1 1 50 50 0 0 10 4 0.25 1 0.25",
	}, agents, "the rebuild puts each call in the UTC hour it started, counts calls without a cost, keeps a "+
		"partial receipt's input total, and leaves pending calls and calls without usage out")
	require.Equal(t, []string{"0 0 0"}, rows(`
WITH agent_hours AS (
    SELECT hour, sum(model_calls) AS calls, sum(input_tokens_total) AS input, sum(effective_cost_usd) AS cost
    FROM hourly_model_costs WHERE org_id = $1 AND agent_id IS NOT NULL GROUP BY hour
), scope_hours AS (
    SELECT CASE WHEN agent_profile_id IS NOT NULL THEN 'profile' WHEN project_id IS NOT NULL THEN 'project'
                ELSE 'org' END AS scope, agent_profile_id, hour, model_calls, input_tokens_total, effective_cost_usd
    FROM hourly_model_costs WHERE org_id = $1 AND agent_id IS NULL
)
SELECT count(*) FILTER (WHERE scope = 'org' AND (agent_hours.calls, agent_hours.input, agent_hours.cost)
           IS DISTINCT FROM (model_calls, input_tokens_total, effective_cost_usd)),
       count(*) FILTER (WHERE scope = 'project' AND (agent_hours.calls, agent_hours.input, agent_hours.cost)
           IS DISTINCT FROM (model_calls, input_tokens_total, effective_cost_usd)),
       count(*) FILTER (WHERE scope = 'profile' AND (agent_profile_id <> $2 OR (agent_hours.calls,
           agent_hours.input, agent_hours.cost) IS DISTINCT FROM (model_calls, input_tokens_total,
           effective_cost_usd)))
FROM scope_hours FULL JOIN agent_hours USING (hour)`, ids.OrgID, rootProfile),
		"org, project and root-profile rows hold the same hours and totals as the agent rows")
	require.Equal(t, []string{"24"}, rows(`SELECT count(*) FROM hourly_model_costs WHERE org_id = $1`, ids.OrgID))

	_, updateErr := db.ExecContext(ctx, `UPDATE model_call_contexts SET provider_reported_cost_usd = 1 WHERE id = $1`,
		unpriced)
	require.ErrorContains(t, updateErr, "terminal model_call_contexts are immutable",
		"adding a cost after usage was aggregated would leave the hourly totals out of sync")

	queued := rows(`
SELECT agent_id, configured_model_revision_id, extract(epoch FROM hour - $2::timestamptz)::int / 3600,
       day IS NOT NULL, trim_scale(effective_cost_usd), coalesce(trim_scale(provider_reported_cost_usd)::text, '-'),
       input_tokens_total, uncached_input_tokens, coalesce(cache_read_input_tokens::text, '-'),
       coalesce(cache_write_input_tokens::text, '-'), output_tokens_total,
       coalesce(reasoning_output_tokens::text, '-')
FROM pending_model_costs WHERE org_id = $1`, ids.OrgID, day)
	sort.Strings(queued)
	require.Equal(t, []string{
		"child a 66 true 0.3 - 8 8 0 - 2 0",
		"root a 83 false 0.05 - 1 1 0 - 1 0",
		"root b 84 true 0.1 0.1 4 4 - - 2 -",
	}, queued, "the migration fills calls queued before it, the trigger queues calls, and it completes the "+
		"partial rows old workers still write")
	const budgetUsage = `
SELECT trim_scale(effective_cost_usd), (SELECT count(*) FROM pending_model_costs WHERE org_id = $1)
FROM budget_interval_cost($1, NULL, NULL, NULL, 'lifetime')`
	beforeCleanup := rows(budgetUsage, ids.OrgID)
	require.Equal(t, []string{"1.5 3"}, beforeCleanup, "budgets read the rebuilt hours plus the pending calls")

	_, err := db.ExecContext(ctx, dailyModelCostsUpsert, ids.OrgID)
	require.ErrorContains(t, err, "no unique or exclusion constraint matching the ON CONFLICT specification",
		"an old merge fails after the cutover, so its calls stay pending")

	require.NoError(t, applyProductionPostgresMigrationsThrough(t, ctx, db, dropDailyModelCostsMigration))
	require.Equal(t, []string{"true true"}, rows(`SELECT to_regclass('daily_model_costs') IS NULL,
       to_regclass('model_call_contexts_org_usage_created_idx') IS NOT NULL`))

	require.NoError(t, applyProductionPostgresMigrationsThrough(t, ctx, db, validateQueueFieldsMigration))
	require.Equal(t, []string{"2 true"}, rows(`SELECT count(*) FILTER (WHERE convalidated),
       to_regclass('model_call_contexts_org_usage_created_idx') IS NULL FROM pg_constraint
WHERE conrelid = 'pending_model_costs'::regclass
  AND conname IN ('pending_model_costs_hour_and_revision', 'pending_model_costs_hour_check')`))

	require.NoError(t, applyProductionPostgresMigrationsThrough(t, ctx, db, dropQueueTriggerMigration))
	require.Equal(t, beforeCleanup, rows(budgetUsage, ids.OrgID), "cleanup preserves budget spend and pending calls")
	_, updateErr = db.ExecContext(ctx, `UPDATE pending_model_costs SET hour = hour + interval '1 minute'
WHERE model_call_context_id = $1`, pending)
	require.ErrorContains(t, updateErr, "pending_model_costs_hour_check")
	require.Equal(t, []string{"true"}, rows(`SELECT to_regprocedure('queue_model_call_cost()') IS NULL`))
	require.Empty(t, rows(`SELECT tgname FROM pg_trigger
WHERE tgrelid = 'model_call_contexts'::regclass AND tgname = 'model_call_contexts_queue_cost'`))
	require.Equal(t, []string{"configured_model_revision_id true", "hour true"}, rows(`
SELECT attname, attnotnull FROM pg_attribute
WHERE attrelid = 'pending_model_costs'::regclass AND attname IN ('day', 'hour', 'configured_model_revision_id')
ORDER BY attname`))
	require.Equal(t, []string{"5 true"}, rows(`SELECT
       count(*) FILTER (WHERE conrelid = 'hourly_model_costs'::regclass AND contype = 'f' AND convalidated),
       bool_or(conname = 'model_call_contexts_input_split' AND convalidated)
FROM pg_constraint`))
}
