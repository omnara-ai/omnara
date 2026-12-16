//go:build integration

package dbmigrate_test

import (
	"bytes"
	"fmt"
	"sort"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/omnara-ai/omnara/internal/dbmigrate"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/require"
)

const (
	machineUsageBindingIndexMigration = 99
	machineUsageCaptureMigration      = 104
	machineUsageMigration             = 108
	dropMachineUsageTriggersMigration = 109
)

func TestMachineUsageMigration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := integrationdb.OpenUnmigratedPool(t, ctx)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, applyProductionPostgresMigrationsThrough(t, ctx, db, machineUsageBindingIndexMigration-1))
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
	modelID, revisionID, definitionID, configID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`WITH model AS (
		INSERT INTO configured_models(id,org_id,model_provider_config_id,name,current_revision_id,
			management_kind,created_at,updated_at) VALUES($1,$2,$3,'usage',$4,'tenant',now(),now()))
		INSERT INTO configured_model_revisions(id,org_id,configured_model_id,model_provider_config_id,
			provider_model_slug,context_window_tokens,max_output_tokens,created_at)
		VALUES($4,$2,$1,$3,'usage',10000,1000,now())`, modelID, ids.OrgID, ids.ProviderConfigID, revisionID)
	exec(`INSERT INTO agent_config_definitions(id,org_id,project_id,configured_model_id,compiled_definition,
		effective_definition_hash,created_at)
		VALUES($1,$2,$3,$4,jsonb_build_object('instruction','Work','model',
			jsonb_build_object('configured_model_id',$5::text)),'usage-hash',now())`,
		definitionID, ids.OrgID, ids.ProjectID, modelID, modelID.String())
	exec(`INSERT INTO agent_configs(id,org_id,project_id,definition_id,created_at) VALUES($1,$2,$3,$4,now())`,
		configID, ids.OrgID, ids.ProjectID, definitionID)
	profile, profileVersion, root, child := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`WITH profile AS (
		INSERT INTO agent_profiles(id,project_id,name,current_version_id,created_at,updated_at)
		VALUES($1,$2,'usage',$3,now(),now()))
		INSERT INTO agent_profile_versions(id,project_id,profile_id,generation,agent_config_id,created_at)
		VALUES($3,$2,$1,1,$4,now())`, profile, ids.ProjectID, profileVersion, configID)
	exec(`INSERT INTO agents(id,root_agent_id,org_id,project_id,state,current_config_id,agent_profile_id,
		created_at,updated_at) VALUES($1,$1,$2,$3,'active',$4,$5,now(),now())`,
		root, ids.OrgID, ids.ProjectID, configID, profile)
	exec(`INSERT INTO agents(id,root_agent_id,parent_agent_id,subagent_key,org_id,project_id,state,
		current_config_id,created_at,updated_at) VALUES($1,$2,$2,'fork',$3,$4,'active',$5,now(),now())`,
		child, root, ids.OrgID, ids.ProjectID, configID)
	machinePool := uuid.New()
	exec(`INSERT INTO machine_pools(id,org_id,name,management_kind,provider,provider_auth_env_var,
		max_total_machines,created_at,updated_at)
		VALUES($1,$2,'usage','cluster','test.provider','TEST_PROVIDER_TOKEN',10,now(),now())`,
		machinePool, ids.OrgID)

	base := time.Now().UTC().Truncate(time.Hour).Add(-12 * time.Hour)
	at := func(minutes int) time.Time { return base.Add(time.Duration(minutes) * time.Minute) }
	machine := func(source, state string, changed time.Time, asleep *time.Time, owner *uuid.UUID) uuid.UUID {
		t.Helper()
		id := uuid.New()
		var poolID *uuid.UUID
		provider := "byo"
		if source == "pool" {
			poolID, provider = &machinePool, "test.provider"
		}
		exec(`INSERT INTO machines(id,org_id,machine_pool_id,source_kind,display_name,provider,lifecycle_state,
			lifecycle_changed_at,provider_resource_id,provider_provision_attempted_at,cpu,memory_mb,cwd,env,
			secret_env,provider_options,asleep_since,next_reconcile_after,provision_attempts,deleted_at,
			delete_reason_code,metadata,created_at,updated_at)
			VALUES($1,$2,$3,$4,'usage',$5,$6,$7,
				CASE WHEN $4 = 'pool' AND $6 <> 'provisioning' THEN 'resource-'||$1::uuid::text END,
				CASE WHEN $4 = 'pool' AND $6 <> 'provisioning' THEN $7::timestamptz END,
				CASE WHEN $4 = 'pool' THEN 1 END, CASE WHEN $4 = 'pool' THEN 1024 END,'','{}','{}',
				CASE WHEN $4 = 'pool' THEN '{}'::jsonb END,$8,
				CASE WHEN $6 = 'provisioning' THEN $7::timestamptz END,
				CASE WHEN $6 = 'provisioning' THEN 1 ELSE 0 END,
				CASE WHEN $6 = 'deleted' THEN $7::timestamptz END,
				CASE WHEN $6 = 'deleted' THEN 'test' END,'{}',$7,$7)`,
			id, ids.OrgID, poolID, source, provider, state, changed, asleep)
		if owner != nil {
			exec(`INSERT INTO agent_machine_bindings(org_id,project_id,agent_id,machine_id,binding_kind,state,
				created_at,updated_at) VALUES($1,$2,$3,$4,'pool',CASE WHEN $5 THEN 'attached' ELSE 'released' END,$6,$6)`,
				ids.OrgID, ids.ProjectID, *owner, id, state != "deleted", changed)
		}
		return id
	}
	online := func(machineID uuid.UUID, intervals ...[3]any) {
		t.Helper()
		token, runtime := uuid.New(), uuid.New()
		exec(`INSERT INTO machine_daemon_tokens(id,org_id,machine_id,name,token_hash,created_at)
			VALUES($1,$2,$3,'daemon',$1::uuid::text,$4)`, token, ids.OrgID, machineID, base)
		exec(`INSERT INTO daemon_runtimes(id,org_id,machine_id,daemon_token_id,daemon_instance_id,daemon_version,
			state,created_at,last_seen_at,lease_expires_at,updated_at)
			VALUES($1,$2,$3,$4,$1,'1.0.0','active',$5,$5,$5::timestamptz+interval '1 minute',$5)`,
			runtime, ids.OrgID, machineID, token, base)
		for _, interval := range intervals {
			exec(`INSERT INTO machine_online_intervals(org_id,machine_id,daemon_runtime_id,started_at,ended_at,
				end_reason_code) VALUES($1,$2,$3,$4,$5,$6)`,
				ids.OrgID, machineID, runtime, interval[0], interval[1], interval[2])
		}
	}
	timePtr := func(value time.Time) *time.Time { return &value }

	napping := machine("pool", "active", at(0), timePtr(at(300)), &child)
	online(napping,
		[3]any{at(10), at(60), "machine_asleep"},
		[3]any{at(120), at(180), "daemon_lease_expired"},
		[3]any{at(210), at(300), "machine_asleep"},
	)
	sleptFirst := machine("pool", "active", at(120), timePtr(at(60)), &root)
	online(sleptFirst, [3]any{at(30), at(45), "machine_asleep"}, [3]any{at(50), at(60), "machine_asleep"})
	earlyWake := machine("pool", "active", at(180), timePtr(at(150)), &root)
	deleted := machine("pool", "deleted", at(90), nil, &root)
	online(deleted, [3]any{at(10), at(20), "machine_asleep"}, [3]any{at(30), at(40), "daemon_lease_expired"})
	byo := machine("byo", "active", at(0), nil, nil)
	provisioning := machine("pool", "provisioning", at(400), nil, &root)
	exec(`INSERT INTO machines(org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
		lifecycle_changed_at, provider_resource_id, provider_provision_attempted_at, provider_options, created_at, updated_at)
		SELECT $1, $2, 'pool', 'batch', 'test.provider', 'active', $3, 'batch-' || n, $3, '{}', $3, $3
		FROM generate_series(1, 2001) n`, ids.OrgID, machinePool, base)

	require.NoError(t, applyProductionPostgresMigrationsThrough(t, ctx, db, machineUsageCaptureMigration))

	name := map[uuid.UUID]string{
		napping: "napping", sleptFirst: "slept-first", earlyWake: "early-wake",
		deleted: "deleted", byo: "byo", provisioning: "provisioning",
		root: "root", child: "child", profile: "profile", machinePool: "pool",
	}
	minutes := func(value *time.Time) string {
		if value == nil {
			return "-"
		}
		return fmt.Sprint(int(value.Sub(base).Minutes()))
	}
	stamps := func() []string {
		t.Helper()
		result, err := db.QueryContext(ctx, `SELECT id, active_started_at, active_ended_at FROM machines
			WHERE org_id = $1 AND display_name = 'usage'`, ids.OrgID)
		require.NoError(t, err)
		defer func() { _ = result.Close() }()
		var out []string
		for result.Next() {
			var id uuid.UUID
			var started, ended *time.Time
			require.NoError(t, result.Scan(&id, &started, &ended))
			out = append(out, name[id]+" "+minutes(started)+" "+minutes(ended))
		}
		require.NoError(t, result.Err())
		sort.Strings(out)
		return out
	}
	queued := func() []string {
		t.Helper()
		result, err := db.QueryContext(ctx, `
			SELECT pending.machine_id, pending.asleep, pending.started_at, pending.ended_at, pending.project_id = $2,
			       pending.machine_pool_id, pending.agent_id, pending.agent_profile_id,
			       pending.ended_at = date_trunc('milliseconds', machine.updated_at)
			FROM pending_machine_usage pending
			JOIN machines machine ON machine.org_id = pending.org_id AND machine.id = pending.machine_id
			WHERE pending.org_id = $1`, ids.OrgID, ids.ProjectID)
		require.NoError(t, err)
		defer func() { _ = result.Close() }()
		var out []string
		for result.Next() {
			var machineID, poolID, agentID uuid.UUID
			var profileID *uuid.UUID
			var asleep, project, endedNow bool
			var started, ended time.Time
			require.NoError(t, result.Scan(&machineID, &asleep, &started, &ended, &project, &poolID, &agentID,
				&profileID, &endedNow))
			end := minutes(&ended)
			if endedNow {
				end = "now"
			}
			owner := "-"
			if profileID != nil {
				owner = name[*profileID]
			}
			out = append(out, fmt.Sprint(name[machineID], " ", map[bool]string{true: "asleep", false: "active"}[asleep],
				" ", minutes(&started), " ", end, " ", project, " ", name[poolID], " ", name[agentID], " ", owner))
		}
		require.NoError(t, result.Err())
		sort.Strings(out)
		return out
	}

	require.Equal(t, []string{
		"byo - -",
		"deleted - -",
		"early-wake - -",
		"napping - -",
		"provisioning - -",
		"slept-first - -",
	}, stamps(), "capture leaves existing machines for the batched backfill")
	require.Empty(t, queued(), "capture commits before historical sleeps are queued")

	exec(`UPDATE machines SET asleep_since = NULL, wake_attempt_expires_at = NULL, updated_at = statement_timestamp()
		WHERE org_id = $1 AND id IN ($2, $3)`, ids.OrgID, napping, earlyWake)
	exec(`UPDATE machines SET lifecycle_state = 'deleting', lifecycle_changed_at = now(), next_reconcile_after = now(),
		lifecycle_reason_code = 'test', updated_at = now() WHERE org_id = $1 AND id = $2`, ids.OrgID, sleptFirst)
	exec(`UPDATE machines SET lifecycle_state = 'deleted', lifecycle_changed_at = now(), deleted_at = now(),
		updated_at = now() WHERE org_id = $1 AND id = $2`, ids.OrgID, byo)
	exec(`UPDATE machines SET lifecycle_state = 'active', lifecycle_changed_at = $3, next_reconcile_after = NULL,
		provider_resource_id = 'resource', provider_provision_attempted_at = $3, updated_at = now()
		WHERE org_id = $1 AND id = $2`, ids.OrgID, provisioning, at(420))

	var exitedAt time.Time
	require.NoError(t, db.QueryRowContext(ctx, `SELECT date_trunc('milliseconds', lifecycle_changed_at)
		FROM machines WHERE org_id = $1 AND id = $2`, ids.OrgID, sleptFirst).Scan(&exitedAt))
	exited := minutes(&exitedAt)
	require.Equal(t, []string{
		"byo - -",
		"deleted - -",
		"early-wake 150 -",
		"napping 0 -",
		"provisioning 420 -",
		"slept-first 60 " + exited,
	}, stamps(), "old writers get their active period stamped")
	require.Equal(t, []string{
		"early-wake asleep 150 now true pool root profile",
		"napping asleep 300 now true pool child profile",
		"slept-first active 60 now true pool root profile",
		"slept-first asleep 60 now true pool root profile",
	}, queued(), "old writers' wakes and exits are queued")

	exec(`INSERT INTO machine_online_intervals(org_id, machine_id, daemon_runtime_id, started_at, ended_at,
		end_reason_code)
		SELECT org_id, machine_id, id, statement_timestamp(), statement_timestamp(), 'daemon_lease_expired'
		FROM daemon_runtimes WHERE machine_id = $1`, napping)
	exec(`UPDATE machines SET lifecycle_state = 'deleting', lifecycle_changed_at = now(), next_reconcile_after = now(),
		lifecycle_reason_code = 'test', updated_at = now() WHERE id = $1`, napping)
	exec(`UPDATE agent_machine_bindings SET state = 'released' WHERE machine_id = $1`, napping)
	merge := integrationdb.GeneratedQuery(t, "../storage/internal/dbsqlc/machine_usage.sql.go", "MergeHourlyMachineUsage")
	exec(merge, 1000)
	require.Empty(t, queued(), "live usage can drain before history is backfilled")
	const startsName = "000105_backfill_machine_active_starts.sql"
	starts := migrationFilesThrough(t, machineUsageMigration)[startsName]
	require.NotNil(t, starts)
	starts.Data = bytes.Replace(starts.Data, []byte("COMMIT;"), []byte("COMMIT; RAISE EXCEPTION 'stop after batch';"), 1)
	require.ErrorContains(t, dbmigrate.ApplyPostgres(ctx, db, fstest.MapFS{startsName: starts}), "stop after batch")
	var remaining int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM machines
		WHERE org_id = $1 AND display_name = 'batch' AND active_started_at IS NULL`, ids.OrgID).Scan(&remaining))
	require.Equal(t, 1, remaining)
	require.NoError(t, applyProductionPostgresMigrationsThrough(t, ctx, db, machineUsageCaptureMigration+1))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM machines WHERE org_id = $1
		AND display_name = 'batch' AND active_started_at IS DISTINCT FROM lifecycle_changed_at`, ids.OrgID).Scan(&remaining))
	require.Zero(t, remaining)

	const backfillName = "000106_backfill_machine_sleep.sql"
	backfill := migrationFilesThrough(t, machineUsageMigration)[backfillName]
	require.NotNil(t, backfill)
	backfill.Data = append(backfill.Data, "\nSELECT fail_machine_usage_backfill();\n"...)
	failing := fstest.MapFS{backfillName: backfill}
	require.ErrorContains(t, dbmigrate.ApplyPostgres(ctx, db, failing), "fail_machine_usage_backfill")
	require.Empty(t, queued(), "an interrupted fill rolls back its queue writes")

	require.NoError(t, applyProductionPostgresMigrationsThrough(t, ctx, db, machineUsageMigration))
	require.Equal(t, []string{"napping asleep 60 120 true pool child profile"}, queued(),
		"only the pre-capture sleep is queued even if the machine was released during backfill")
	var valid bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) = 2 AND bool_and(convalidated)
		FROM pg_constraint WHERE conname IN ('pending_machine_usage_machine_fkey', 'machines_active_period_check')`,
	).Scan(&valid))
	require.True(t, valid)
	exec(merge, 1000)
	require.Empty(t, queued())
	var activeMs, asleepMs int64
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT active_ms, asleep_ms FROM hourly_machine_usage
		WHERE agent_id = $1 AND hour = $2`, child, at(60)).Scan(&activeMs, &asleepMs))
	require.Equal(t, time.Hour.Milliseconds(), activeMs, "late history preserves the merged lifetime")
	require.Equal(t, activeMs, asleepMs, "the backfill adds exactly one hour of sleep")

	require.NoError(t, applyProductionPostgresMigrationsThrough(t, ctx, db, dropMachineUsageTriggersMigration))
	var triggersDropped bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT to_regproc('machines_queue_usage') IS NULL
		AND to_regproc('machines_stamp_active_period') IS NULL`).Scan(&triggersDropped))
	require.True(t, triggersDropped)
	_, err := db.ExecContext(ctx, `UPDATE machines SET lifecycle_state = 'deleting', lifecycle_changed_at = now(),
		next_reconcile_after = now(), lifecycle_reason_code = 'test', updated_at = now()
		WHERE org_id = $1 AND id = $2`, ids.OrgID, provisioning)
	require.ErrorContains(t, err, "machines_active_period_check",
		"an old exit fails once the triggers are gone instead of dropping its usage")
}
