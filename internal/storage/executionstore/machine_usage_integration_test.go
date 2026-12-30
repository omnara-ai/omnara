//go:build integration

package executionstore_test

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/require"
)

type machineUsagePeriod struct {
	Kind           string
	StartedAt      time.Time
	EndedAt        time.Time
	MergedUntil    time.Time
	ProjectID      uuid.UUID
	AgentID        uuid.UUID
	AgentProfileID *uuid.UUID
}

func machineUsagePeriodsForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	machineID uuid.UUID,
) []machineUsagePeriod {
	t.Helper()
	rows, err := store.pool.Query(ctx, `
SELECT period_kind, started_at, ended_at, merged_until, project_id, agent_id, agent_profile_id
FROM machine_usage_periods WHERE machine_id = $1 ORDER BY started_at, period_kind`, machineID)
	require.NoError(t, err)
	periods, err := pgx.CollectRows(rows, pgx.RowToStructByPos[machineUsagePeriod])
	require.NoError(t, err)
	for index := range periods {
		p := &periods[index]
		p.StartedAt, p.EndedAt, p.MergedUntil = p.StartedAt.UTC(), p.EndedAt.UTC(), p.MergedUntil.UTC()
	}
	return periods
}

func agentMachineUsageForTest(
	t *testing.T,
	ctx context.Context,
	fixture idlePoolMachineFixture,
	window executionstore.UsageWindow,
) executionstore.MachineUsageTotals {
	t.Helper()
	report, err := fixture.Store.Execution().SumMachineUsage(ctx, executionstore.UsageReportFilter{
		OrgID: fixture.OrgID, ProjectIDs: []uuid.UUID{testProjectID}, AgentIDs: []uuid.UUID{fixture.AgentID}, Window: window,
	}, true)
	require.NoError(t, err)
	if len(report.Pools) > 0 {
		require.Len(t, report.Pools, 1)
		require.Equal(t, fixture.PoolID, report.Pools[0].MachinePoolID)
		require.Equal(t, report.Totals, report.Pools[0].Totals)
	}
	return report.Totals
}

func machineProfileForTest(t *testing.T, ctx context.Context, fixture idlePoolMachineFixture) uuid.UUID {
	t.Helper()
	var profile uuid.UUID
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `SELECT agent_profile_id FROM agents WHERE id = $1`,
		fixture.AgentID).Scan(&profile))
	return profile
}

func markMachineDeletingForTest(t *testing.T, ctx context.Context, fixture idlePoolMachineFixture) {
	t.Helper()
	var version int64
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `SELECT lifecycle_version FROM machines WHERE id = $1`,
		fixture.MachineID).Scan(&version))
	_, marked, err := fixture.Store.Execution().MarkPoolMachineDeleting(ctx, executionstore.MachineDeletingInput{
		OrgID: fixture.OrgID, MachineID: fixture.MachineID, LifecycleReasonCode: "test",
		LifecycleReasonMessage: "machine usage test", ExpectedLifecycleVersion: version,
	})
	require.NoError(t, err)
	require.True(t, marked)
}

func TestMachineUsageQueuesEachFinishedPeriodOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIdlePoolMachineFixture(t, ctx, "machine_usage_live", idlePoolMachinePolicy{})
	store := fixture.Store
	profile := machineProfileForTest(t, ctx, fixture)
	setMachineSandboxURL(t, ctx, store, fixture.MachineID, "https://machine-usage.test/")
	machineTimes := func() (activeStartedAt time.Time, activeEndedAt, asleepSince *time.Time) {
		t.Helper()
		require.NoError(t, store.pool.QueryRow(ctx, `
SELECT date_trunc('milliseconds', active_started_at) AT TIME ZONE 'UTC',
       active_ended_at AT TIME ZONE 'UTC',
       date_trunc('milliseconds', asleep_since) AT TIME ZONE 'UTC'
FROM machines WHERE id = $1`, fixture.MachineID).Scan(&activeStartedAt, &activeEndedAt, &asleepSince))
		return activeStartedAt, activeEndedAt, asleepSince
	}
	var becameActive time.Time
	require.NoError(t, store.pool.QueryRow(ctx,
		`SELECT date_trunc('milliseconds', lifecycle_changed_at) AT TIME ZONE 'UTC' FROM machines WHERE id = $1`,
		fixture.MachineID,
	).Scan(&becameActive))
	start, end, _ := machineTimes()
	require.Equal(t, becameActive, start, "becoming active stamps the start")
	require.Nil(t, end)
	period := func(kind string, startedAt, endedAt time.Time) machineUsagePeriod {
		return machineUsagePeriod{Kind: kind, StartedAt: startedAt, EndedAt: endedAt, MergedUntil: startedAt,
			ProjectID: testProjectID, AgentID: fixture.AgentID, AgentProfileID: &profile}
	}
	waitPastMillisecond := func(at time.Time) {
		t.Helper()
		_, err := store.pool.Exec(ctx, `SELECT pg_sleep(GREATEST(0,
			EXTRACT(EPOCH FROM ($1::timestamptz + interval '1 millisecond' - clock_timestamp()))))`, at)
		require.NoError(t, err, "wait for PostgreSQL's clock to pass %v", at)
	}

	_, err := store.Execution().SleepDaemonRuntime(ctx, fixture.authority())
	require.NoError(t, err)
	_, _, firstSleep := machineTimes()
	require.NotNil(t, firstSleep)
	require.Empty(t, machineUsagePeriodsForTest(t, ctx, store, fixture.MachineID), "open periods aren't queued")
	waitPastMillisecond(*firstSleep)
	_, err = store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID: fixture.OrgID, MachineID: fixture.MachineID, DaemonTokenID: fixture.TokenID,
		DaemonInstanceID: fixture.DaemonID, DaemonVersion: "1.0.0", LeaseTimeout: testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "wake")
	queued := machineUsagePeriodsForTest(t, ctx, store, fixture.MachineID)
	require.Len(t, queued, 1, "waking queues the finished asleep period once")
	require.Equal(t, period("asleep", *firstSleep, queued[0].EndedAt), queued[0])

	_, err = store.Execution().SleepDaemonRuntime(ctx,
		fixture.authorityForRuntime(activeDaemonRuntimeID(t, ctx, store, fixture.OrgID, fixture.MachineID)))
	require.NoError(t, err)
	_, _, secondSleep := machineTimes()
	require.NotNil(t, secondSleep)
	waitPastMillisecond(*secondSleep)
	actor := userPrincipal(fixture.UserID)
	archived, _, err := store.Execution().ArchiveAgent(ctx, testProjectID, fixture.AgentID, actor)
	require.NoError(t, err)
	require.NotNil(t, archived.ArchivedAt)
	_, _, err = store.Execution().ArchiveAgent(ctx, testProjectID, fixture.AgentID, actor)
	require.NoError(t, err, "retry archive")
	_, end, stillAsleep := machineTimes()
	require.NotNil(t, end)
	require.Equal(t, archived.ArchivedAt.UTC(), *end)
	archivedAt := archived.ArchivedAt.UTC().Truncate(time.Millisecond)
	require.Equal(t, secondSleep, stillAsleep)
	want := []machineUsagePeriod{
		period("active", start, archivedAt),
		queued[0],
		period("asleep", *secondSleep, archivedAt),
	}
	require.Equal(t, want, machineUsagePeriodsForTest(t, ctx, store, fixture.MachineID),
		"archiving twice closes both periods once at the original archive time")

	window := executionstore.UsageWindow{Until: new(end.Truncate(time.Hour).Add(time.Hour))}
	usage := agentMachineUsageForTest(t, ctx, fixture, window)
	require.Equal(t, archivedAt.Sub(start).Milliseconds(), usage.ActiveMs)
	require.Equal(t, queued[0].EndedAt.Sub(queued[0].StartedAt).Milliseconds()+archivedAt.Sub(*secondSleep).Milliseconds(),
		usage.AsleepMs)
	merged, err := store.Execution().MergeHourlyMachineUsage(ctx, 10_000)
	require.NoError(t, err)
	require.Positive(t, merged)
	for i := range want {
		want[i].MergedUntil = want[i].EndedAt
	}
	require.Equal(t, want, machineUsagePeriodsForTest(t, ctx, store, fixture.MachineID))
	require.Equal(t, usage, agentMachineUsageForTest(t, ctx, fixture, window), "merging doesn't change usage")

	series, err := store.Execution().SumMachineUsageSeries(ctx, executionstore.UsageSeriesFilter{
		OrgID: fixture.OrgID, ProjectIDs: []uuid.UUID{testProjectID}, AgentProfileIDs: []uuid.UUID{profile},
		IncludeProfileSubagents: true, GroupBy: "profile", Since: window.Since, Until: *window.Until,
	}, []time.Time{start.Truncate(time.Hour)})
	require.NoError(t, err)
	require.Equal(t, usage, series.Totals, "profile rows match agent rows")
}

func TestMachineUsageCountsSharedPoolMachineOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newIdlePoolMachineFixture(t, ctx, "shared_usage", idlePoolMachinePolicy{})
	store := fixture.Store
	parent, err := store.Execution().GetAgentInProject(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err)
	config := mustCreateAgentConfigFromYAML(t, ctx, store, subagentParentYAML)
	child, err := spawnSubagentForTest(t, ctx, store, parent, config.ID, "helper", "shared-usage-child", nil)
	require.NoError(t, err)
	require.Len(t, child.MachineBindings, 1)
	require.Equal(t, fixture.MachineID, child.MachineBindings[0].MachineID)

	familyUsage := func() executionstore.MachineUsageTotals {
		t.Helper()
		f := executionstore.UsageReportFilter{
			OrgID: fixture.OrgID, ProjectIDs: []uuid.UUID{testProjectID}, AgentIDs: []uuid.UUID{child.Agent.ID},
		}
		childReport, err := store.Execution().SumMachineUsage(ctx, f, false)
		require.NoError(t, err)
		require.Zero(t, childReport.Totals, "sharing a machine does not transfer ownership")
		f.AgentIDs = append(f.AgentIDs, parent.ID)
		family, err := store.Execution().SumMachineUsage(ctx, f, false)
		require.NoError(t, err)
		return family.Totals
	}
	require.Positive(t, familyUsage().ActiveMs)
	markMachineDeletingForTest(t, ctx, fixture)
	queued := machineUsagePeriodsForTest(t, ctx, store, fixture.MachineID)
	require.Len(t, queued, 1)
	require.Equal(t, parent.ID, queued[0].AgentID)
	want := executionstore.MachineUsageTotals{ActiveMs: queued[0].EndedAt.Sub(queued[0].StartedAt).Milliseconds()}
	require.Equal(t, want, familyUsage())
	_, err = store.Execution().MergeHourlyMachineUsage(ctx, 1000)
	require.NoError(t, err)
	queued[0].MergedUntil = queued[0].EndedAt
	require.Equal(t, queued, machineUsagePeriodsForTest(t, ctx, store, fixture.MachineID))
	require.Equal(t, want, familyUsage())

	require.NoError(t, dbsqlc.New(store.pool).ReleaseAgentMachineBindingsForMachine(ctx,
		dbsqlc.ReleaseAgentMachineBindingsForMachineParams{OrgID: fixture.OrgID, MachineID: fixture.MachineID}))
	_, err = store.pool.Exec(ctx, `
INSERT INTO agent_machine_bindings(org_id, project_id, agent_id, machine_id, binding_kind, created_at, updated_at)
VALUES ($1, $2, $3, $4, 'pool', now(), now())`, fixture.OrgID, testProjectID, child.Agent.ID, fixture.MachineID)
	assertPgConstraint(t, err, "23505", "agent_machine_bindings_pool_machine_idx")
}

func TestMachineUsageMergeSplitsPeriodsIntoHours(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIdlePoolMachineFixture(t, ctx, "machine_usage_merge", idlePoolMachinePolicy{})
	store := fixture.Store
	profile := machineProfileForTest(t, ctx, fixture)
	at := func(clock string) time.Time {
		parsed, err := time.Parse(time.RFC3339, "2026-03-01T"+clock+":00Z")
		require.NoError(t, err)
		return parsed
	}
	record := func() {
		t.Helper()
		_, err := store.pool.Exec(ctx, `
INSERT INTO machine_usage_periods(
    machine_id, period_kind, started_at, ended_at, org_id, project_id,
    machine_pool_id, agent_id, agent_profile_id, merged_until
)
SELECT * FROM machine_usage_rows($1, $2, $3, $4, $5, $6, $7)
UNION ALL
SELECT * FROM machine_usage_rows($1, $2, $3, NULL, NULL, $8, $5)
ON CONFLICT DO NOTHING`, fixture.OrgID, fixture.MachineID, fixture.PoolID,
			at("10:20"), at("14:15"), at("10:40"), at("11:10"), at("13:00"))
		require.NoError(t, err)
	}
	record()
	original := machineUsagePeriodsForTest(t, ctx, store, fixture.MachineID)
	require.Len(t, original, 3)
	window := executionstore.UsageWindow{Since: new(at("11:00")), Until: new(at("13:00"))}
	clipped := executionstore.MachineUsageTotals{
		ActiveMs: 2 * time.Hour.Milliseconds(), AsleepMs: 10 * time.Minute.Milliseconds(),
	}
	require.Equal(t, clipped, agentMachineUsageForTest(t, ctx, fixture, window), "queued periods clip to the window")

	tx, err := store.pool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('hourly_machine_usage', 0))`)
	require.NoError(t, err)
	merged, err := store.Execution().MergeHourlyMachineUsage(ctx, 10_000)
	require.NoError(t, err)
	require.Zero(t, merged, "a merge that can't take the lock skips")
	require.NoError(t, tx.Rollback(ctx))
	require.Equal(t, original, machineUsagePeriodsForTest(t, ctx, store, fixture.MachineID))

	_, err = store.pool.Exec(ctx, `ALTER TABLE hourly_machine_usage ADD CONSTRAINT reject_merge CHECK (false)`)
	require.NoError(t, err)
	_, err = store.Execution().MergeHourlyMachineUsage(ctx, 1)
	assertPgConstraint(t, err, "23514", "reject_merge")
	require.Equal(t, original, machineUsagePeriodsForTest(t, ctx, store, fixture.MachineID),
		"a failed hourly write must not advance any period")
	_, err = store.pool.Exec(ctx, `ALTER TABLE hourly_machine_usage DROP CONSTRAINT reject_merge`)
	require.NoError(t, err)

	for piece, wantPending := range []int64{3, 3, 3, 3, 2, 2, 1, 1, 0} {
		merged, err = store.Execution().MergeHourlyMachineUsage(ctx, 1)
		require.NoError(t, err)
		require.Equal(t, int64(1), merged, "piece %d", piece+1)
		if piece == 0 {
			record()
			got := machineUsagePeriodsForTest(t, ctx, store, fixture.MachineID)
			require.Len(t, got, 3)
			require.Equal(t, at("11:00"), got[0].MergedUntil)
		}
		pending, err := store.Execution().CountPendingMachineUsage(ctx, 100)
		require.NoError(t, err)
		require.Equal(t, wantPending, pending, "piece %d", piece+1)
		require.Equal(t, clipped, agentMachineUsageForTest(t, ctx, fixture, window), "piece %d", piece+1)
	}
	record()
	for i := range original {
		original[i].MergedUntil = original[i].EndedAt
	}
	require.Equal(t, original, machineUsagePeriodsForTest(t, ctx, store, fixture.MachineID))
	merged, err = store.Execution().MergeHourlyMachineUsage(ctx, 1)
	require.NoError(t, err)
	require.Zero(t, merged, "replaying finished periods cannot count them again")

	rows, err := store.pool.Query(ctx, `
SELECT agent_id IS NULL, hour, active_ms, asleep_ms FROM hourly_machine_usage
WHERE org_id = $1 AND (agent_id = $2 OR agent_profile_id = $3)`, fixture.OrgID, fixture.AgentID, profile)
	require.NoError(t, err)
	hours := map[bool]map[time.Time][2]int64{false: {}, true: {}}
	for rows.Next() {
		var profileRow bool
		var hour time.Time
		var active, asleep int64
		require.NoError(t, rows.Scan(&profileRow, &hour, &active, &asleep))
		hours[profileRow][hour.UTC()] = [2]int64{active, asleep}
	}
	require.NoError(t, rows.Err())
	minutes := func(active, asleep int64) [2]int64 {
		return [2]int64{active * time.Minute.Milliseconds(), asleep * time.Minute.Milliseconds()}
	}
	want := map[time.Time][2]int64{
		at("10:00"): minutes(40, 20),
		at("11:00"): minutes(60, 10),
		at("12:00"): minutes(60, 0),
		at("13:00"): minutes(60, 60),
		at("14:00"): minutes(15, 15),
	}
	require.Equal(t, map[bool]map[time.Time][2]int64{false: want, true: want}, hours,
		"each period splits across the UTC hours it spans, into agent and profile rows")
}

func TestMachineUsagePeriodGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newIdlePoolMachineFixture(t, ctx, "usage_period_guards", idlePoolMachinePolicy{})
	start := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	f.MachineID = addUsageMachine(t, ctx, f, start, nil)
	markMachineDeletingForTest(t, ctx, f)
	pool := f.Store.pool
	_, err := pool.Exec(ctx, `
INSERT INTO machine_usage_periods(machine_id, period_kind, started_at, ended_at, org_id, project_id,
                                  machine_pool_id, agent_id, agent_profile_id, merged_until)
SELECT machine_id, 'asleep', started_at, ended_at, org_id, project_id, machine_pool_id, agent_id,
       agent_profile_id, ended_at FROM machine_usage_periods WHERE machine_id = $1`, f.MachineID)
	assertPgErrorMessage(t, err, "23514", "machine usage periods must start unmerged")
	merged, err := f.Store.Execution().MergeHourlyMachineUsage(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), merged)
	for _, change := range []string{
		"merged_until = started_at",
		"merged_until = ended_at, ended_at = ended_at + interval '1 hour'",
		"merged_until = ended_at, agent_profile_id = NULL",
		"merged_until = ended_at, period_kind = 'asleep'",
	} {
		_, err = pool.Exec(ctx, "UPDATE machine_usage_periods SET "+change+" WHERE machine_id = $1", f.MachineID)
		require.True(t, isPgReadOnlySQLTransaction(err), "%s: %v", change, err)
	}
	for _, progress := range []time.Time{start.Add(90 * time.Minute), start.Add(5 * time.Hour)} {
		_, err = pool.Exec(ctx, "UPDATE machine_usage_periods SET merged_until = $2 WHERE machine_id = $1",
			f.MachineID, progress)
		require.True(t, isPgCheckViolation(err), "%v: %v", progress, err)
	}
	_, err = pool.Exec(ctx, "DELETE FROM machine_usage_periods WHERE machine_id = $1", f.MachineID)
	require.True(t, isPgReadOnlySQLTransaction(err), "%v", err)
}

func TestMachineUsageMergeSkipsStaleProgress(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	f := newIdlePoolMachineFixture(t, ctx, "stale_usage", idlePoolMachinePolicy{})
	start := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	f.MachineID = addUsageMachine(t, ctx, f, start, nil)
	markMachineDeletingForTest(t, ctx, f)
	tx, err := f.Store.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `UPDATE machine_usage_periods SET merged_until = $2 WHERE machine_id = $1`,
		f.MachineID, start.Add(time.Hour))
	require.NoError(t, err)
	type result struct {
		pieces int64
		err    error
	}
	done := make(chan result, 1)
	go func() {
		pieces, err := f.Store.Execution().MergeHourlyMachineUsage(ctx, 2)
		done <- result{pieces, err}
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, f.Store.pool, "MergeHourlyMachineUsage", 1)
	require.NoError(t, tx.Commit(ctx))
	got := <-done
	require.NoError(t, got.err)
	require.Zero(t, got.pieces, "a worker that selected the original start must skip the advanced period")
}

func addUsageMachine(
	t *testing.T, ctx context.Context, fixture idlePoolMachineFixture,
	activeStartedAt time.Time, activeEndedAt *time.Time,
) uuid.UUID {
	t.Helper()
	id, state := uuid.New(), "active"
	if activeEndedAt != nil {
		state = "deleting"
	}
	_, err := fixture.Store.pool.Exec(ctx, `
WITH machine AS (
  INSERT INTO machines(id, org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
                       lifecycle_changed_at, provider_resource_id, provider_options, active_started_at,
                       active_ended_at, next_reconcile_after, delete_reason_code, created_at, updated_at)
  SELECT $1::uuid, $2, pool.id, 'pool', 'series', pool.provider, $4::text,
         coalesce($6::timestamptz, $5::timestamptz), 'series-' || $1::uuid, '{}', $5, $6,
         CASE WHEN $4 = 'deleting' THEN now() END, CASE WHEN $4 = 'deleting' THEN 'test' END, $5, now()
  FROM machine_pools pool WHERE pool.id = $3
  RETURNING org_id, id
)
INSERT INTO agent_machine_bindings(org_id, project_id, agent_id, machine_id, binding_kind, created_at, updated_at)
SELECT org_id, $7, $8, id, 'pool', $5, now() FROM machine`,
		id, fixture.OrgID, fixture.PoolID, state, activeStartedAt, activeEndedAt, testProjectID, fixture.AgentID)
	require.NoError(t, err)
	return id
}

func TestMachineUsageProfileChartIncludesUnprofiledAgentsOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newIdlePoolMachineFixture(t, ctx, "unprofiled_usage", idlePoolMachinePolicy{})
	profile := machineProfileForTest(t, ctx, f)
	until := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	since := until.Add(-time.Hour)
	addUsageMachine(t, ctx, f, since, nil)
	unprofiled := uuid.New()
	_, err := f.Store.pool.Exec(ctx, `
INSERT INTO agents(id,root_agent_id,org_id,project_id,state,current_config_id,created_at,updated_at)
SELECT $1,$1,org_id,project_id,'active',current_config_id,now(),now() FROM agents WHERE id=$2`, unprofiled, f.AgentID)
	require.NoError(t, err)
	f.AgentID = unprofiled
	f.MachineID = addUsageMachine(t, ctx, f, since.Add(15*time.Minute), nil)
	_, err = f.Store.pool.Exec(ctx, `UPDATE machines SET asleep_since = $2 WHERE id = $1`,
		f.MachineID, since.Add(45*time.Minute))
	require.NoError(t, err)
	check := func() {
		t.Helper()
		got, err := f.Store.Execution().SumMachineUsageSeries(ctx, executionstore.UsageSeriesFilter{
			OrgID: f.OrgID, ProjectIDs: []uuid.UUID{testProjectID}, GroupBy: "profile", Since: &since, Until: until,
		}, []time.Time{since})
		require.NoError(t, err)
		require.Len(t, got.Rows, 2)
		byProfile := map[uuid.UUID]int64{}
		for _, row := range got.Rows {
			byProfile[row.ProfileID] = row.Totals.ActiveMs
		}
		require.Equal(t, time.Hour.Milliseconds(), byProfile[profile])
		require.Equal(t, (45 * time.Minute).Milliseconds(), byProfile[uuid.Nil])
		require.Equal(t, (15 * time.Minute).Milliseconds(), got.Totals.AsleepMs)
		totals, err := f.Store.Execution().SumMachineUsage(ctx, executionstore.UsageReportFilter{
			OrgID: f.OrgID, ProjectIDs: []uuid.UUID{testProjectID},
			Window: executionstore.UsageWindow{Since: &since, Until: &until},
		}, false)
		require.NoError(t, err)
		require.Equal(t, got.Totals, totals.Totals)
	}
	check()
	markMachineDeletingForTest(t, ctx, f)
	check()
	merged, err := f.Store.Execution().MergeHourlyMachineUsage(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), merged)
	check()
	_, err = f.Store.Execution().MergeHourlyMachineUsage(ctx, 1000)
	require.NoError(t, err)
	check()
	var active, asleep int64
	require.NoError(t, f.Store.pool.QueryRow(ctx, `
SELECT active_ms, asleep_ms FROM hourly_machine_usage
WHERE org_id = $1 AND project_id = $2 AND hour = $3
  AND agent_id IS NULL AND agent_profile_id IS NULL AND machine_pool_id IS NULL`,
		f.OrgID, testProjectID, since).Scan(&active, &asleep))
	require.Equal(t, (45 * time.Minute).Milliseconds(), active)
	require.Equal(t, (15 * time.Minute).Milliseconds(), asleep)
}

func TestFirstMachineUsageAt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newIdlePoolMachineFixture(t, ctx, "first_usage", idlePoolMachinePolicy{})
	store := fixture.Store
	parent, err := store.Execution().GetAgentInProject(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err)
	config := mustCreateAgentConfigFromYAML(t, ctx, store, subagentParentYAML)
	child, err := spawnSubagentForTest(t, ctx, store, parent, config.ID, "helper", "first-usage-child", nil)
	require.NoError(t, err)

	until := time.Now().UTC().Truncate(time.Hour)
	parentHour := until.Add(-time.Hour)
	childHour := until.Add(-3 * time.Hour)
	fixture.MachineID = addUsageMachine(t, ctx, fixture, parentHour, nil)
	markMachineDeletingForTest(t, ctx, fixture)
	_, err = store.Execution().MergeHourlyMachineUsage(ctx, 1000)
	require.NoError(t, err)
	fixture.AgentID = child.Agent.ID
	fixture.MachineID = addUsageMachine(t, ctx, fixture, childHour.Add(15*time.Minute), nil)

	profiles := []uuid.UUID{parent.AgentProfileID}
	other := uuid.New()
	first := func(projects, profiles []uuid.UUID, subagents bool, end, want time.Time) {
		t.Helper()
		got, found, err := store.Execution().FirstMachineUsageAt(ctx, executionstore.UsageSeriesFilter{
			OrgID: fixture.OrgID, AllProjects: projects == nil, ProjectIDs: projects, AgentProfileIDs: profiles,
			IncludeProfileSubagents: subagents, Until: end,
		})
		require.NoError(t, err)
		require.Equal(t, !want.IsZero(), found)
		require.True(t, got.Equal(want), "first usage = %s, want %s", got, want)
	}
	check := func() {
		t.Helper()
		first(nil, nil, false, until, childHour)
		first([]uuid.UUID{other, testProjectID}, nil, false, until, childHour)
		first([]uuid.UUID{other}, profiles, true, until, time.Time{})
		first(nil, profiles, true, until, childHour)
		first([]uuid.UUID{testProjectID}, profiles, false, until, parentHour)
		first(nil, profiles, false, parentHour, time.Time{})
		first(nil, profiles, true, childHour, time.Time{})
		for _, group := range []string{"", "machine_pool", "profile"} {
			for _, include := range []bool{false, true} {
				series, err := store.Execution().SumMachineUsageSeries(ctx, executionstore.UsageSeriesFilter{
					OrgID: fixture.OrgID, AllProjects: true, AgentProfileIDs: profiles,
					IncludeProfileSubagents: include, GroupBy: group, Until: until,
				}, []time.Time{childHour})
				require.NoError(t, err)
				want := time.Hour
				if include {
					want += until.Sub(childHour.Add(15 * time.Minute))
				}
				require.Equal(t, want.Milliseconds(), series.Totals.ActiveMs, "group %q, subagents %t", group, include)
			}
		}
	}
	check()
	markMachineDeletingForTest(t, ctx, fixture)
	check()
	for _, limit := range []int32{1, 1000} {
		merged, err := store.Execution().MergeHourlyMachineUsage(ctx, limit)
		require.NoError(t, err)
		require.Positive(t, merged)
		check()
	}
}

func TestMachineUsageMergesSleepWhileActive(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newIdlePoolMachineFixture(t, ctx, "machine_usage_sleep", idlePoolMachinePolicy{})
	store := fixture.Store
	until := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	since := until.Add(-time.Hour)
	window := executionstore.UsageWindow{Since: &since, Until: &until}
	fixture.MachineID = addUsageMachine(t, ctx, fixture, since, nil)
	_, err := store.pool.Exec(ctx, `UPDATE machines SET asleep_since = $2 WHERE id = $1`,
		fixture.MachineID, since.Add(20*time.Minute))
	require.NoError(t, err)
	want := executionstore.MachineUsageTotals{
		ActiveMs: time.Hour.Milliseconds(), AsleepMs: (40 * time.Minute).Milliseconds(),
	}
	check := func(stage string) {
		t.Helper()
		require.Equal(t, want, agentMachineUsageForTest(t, ctx, fixture, window), stage)
		series, err := store.Execution().SumMachineUsageSeries(ctx, executionstore.UsageSeriesFilter{
			OrgID: fixture.OrgID, ProjectIDs: []uuid.UUID{testProjectID},
			Since: &since, Until: until,
		}, []time.Time{since})
		require.NoError(t, err)
		require.Len(t, series.Rows, 1, stage)
		require.Equal(t, want, series.Rows[0].Totals, stage)
	}
	merge := func() {
		t.Helper()
		merged, err := store.Execution().MergeHourlyMachineUsage(ctx, 1000)
		require.NoError(t, err)
		require.Positive(t, merged)
	}
	check("open sleep")
	queries := dbsqlc.New(store.pool)
	wake := dbsqlc.ClearMachineSleepParams{OrgID: fixture.OrgID, ID: fixture.MachineID}
	require.NoError(t, queries.ClearMachineSleep(ctx, wake))
	var wokeAt time.Time
	require.NoError(t, store.pool.QueryRow(ctx, `SELECT updated_at FROM machines WHERE id = $1`,
		fixture.MachineID).Scan(&wokeAt))
	require.NoError(t, queries.ClearMachineSleep(ctx, wake), "retry wake")
	queued := machineUsagePeriodsForTest(t, ctx, store, fixture.MachineID)
	require.Len(t, queued, 1)
	require.Equal(t, wokeAt.UTC().Truncate(time.Millisecond), queued[0].EndedAt)
	check("queued sleep")
	merge()
	check("merged sleep with an open lifetime")
	markMachineDeletingForTest(t, ctx, fixture)
	check("merged sleep with a queued lifetime")
	merge()
	check("both merged")
}

func TestMachineUsageSeriesSumsMachinesSharingAnHour(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIdlePoolMachineFixture(t, ctx, "machine_usage_series", idlePoolMachinePolicy{})
	store := fixture.Store
	hour := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	end := hour.Add(time.Hour)
	for _, asleepFrom := range []*time.Time{nil, new(hour.Add(30 * time.Minute))} {
		machine := addUsageMachine(t, ctx, fixture, hour, &end)
		_, err := store.pool.Exec(ctx, `
INSERT INTO machine_usage_periods(
    machine_id, period_kind, started_at, ended_at, org_id, project_id,
    machine_pool_id, agent_id, agent_profile_id, merged_until
)
SELECT * FROM machine_usage_rows($1, $2, $3, $4, $5, $6, $5)`,
			fixture.OrgID, machine, fixture.PoolID, hour, end, asleepFrom)
		require.NoError(t, err)
	}
	sharedHour := executionstore.MachineUsageTotals{
		ActiveMs: 2 * time.Hour.Milliseconds(), AsleepMs: 30 * time.Minute.Milliseconds(),
	}
	series := func(bucketStarts []time.Time, until time.Time) executionstore.MachineUsageSeries {
		t.Helper()
		series, err := store.Execution().SumMachineUsageSeries(ctx, executionstore.UsageSeriesFilter{
			OrgID: fixture.OrgID, ProjectIDs: []uuid.UUID{testProjectID},
			GroupBy: "machine_pool", Until: until,
		}, bucketStarts)
		require.NoError(t, err)
		return series
	}
	requireSharedHour := func(message string) {
		t.Helper()
		for bucket, bucketStarts := range map[int][]time.Time{
			1: {hour.Add(-time.Hour), hour, hour.Add(time.Hour)},
			0: {hour.Truncate(24 * time.Hour)},
		} {
			got := series(bucketStarts, hour.Add(2*time.Hour))
			require.Len(t, got.Rows, 1, message)
			row := got.Rows[0]
			require.Equal(t, []any{bucket, fixture.PoolID, uuid.Nil, sharedHour},
				[]any{row.Bucket, row.MachinePoolID, row.ProfileID, row.Totals}, message)
			require.Equal(t, sharedHour, got.Totals, message)

		}
	}
	requireSharedHour("machines sharing an agent hour add up")
	merged, err := store.Execution().MergeHourlyMachineUsage(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), merged)
	requireSharedHour("a partial merge doesn't change the chart")
	_, err = store.Execution().MergeHourlyMachineUsage(ctx, 10_000)
	require.NoError(t, err)
	queued, err := store.Execution().CountPendingMachineUsage(ctx, 100)
	require.NoError(t, err)
	require.Zero(t, queued)
	requireSharedHour("merged hours keep every machine's time")

	since := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	addUsageMachine(t, ctx, fixture, since, nil)
	until := time.Now().UTC().Truncate(time.Hour).Add(time.Hour)
	var months []time.Time
	for month := since; month.Before(until); month = month.AddDate(0, 1, 0) {
		months = append(months, month)
	}
	active := make([]int64, len(months))
	for _, row := range series(months, until).Rows {
		active[row.Bucket] += row.Totals.ActiveMs
	}
	for bucket, month := range months[:len(months)-1] {
		want := month.AddDate(0, 1, 0).Sub(month).Milliseconds()
		if month.Equal(hour.Truncate(24 * time.Hour)) {
			want += sharedHour.ActiveMs
		}
		require.Equal(t, want, active[bucket], "a machine awake for months fills each month: %s", month)
	}
}

func TestMachineActivePeriodIsRecordedOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIdlePoolMachineFixture(t, ctx, "machine_usage_guards", idlePoolMachinePolicy{})
	store := fixture.Store
	for change, message := range map[string]string{
		`UPDATE machines SET active_started_at = active_started_at - interval '1 minute' WHERE id = $1`: "machine authority and provisioning columns are immutable",
		`UPDATE machines SET active_ended_at = statement_timestamp() WHERE id = $1`:                     "machines_active_period_check",
	} {
		_, err := store.pool.Exec(ctx, change, fixture.MachineID)
		require.ErrorContains(t, err, message, change)
	}
	markMachineDeletingForTest(t, ctx, fixture)
	for change, message := range map[string]string{
		`UPDATE machines SET active_ended_at = active_ended_at + interval '1 minute' WHERE id = $1`: "machine authority and provisioning columns are immutable",
		`UPDATE machines SET lifecycle_state = 'active' WHERE id = $1`:                              "machines_active_period_check",
		`UPDATE machines SET lifecycle_state = 'provisioning' WHERE id = $1`:                        "machines_active_period_check",
		`UPDATE machines SET lifecycle_state = 'provision_failed' WHERE id = $1`:                    "machines_active_period_check",
	} {
		_, err := store.pool.Exec(ctx, change, fixture.MachineID)
		require.ErrorContains(t, err, message, change)
	}
}

func TestMachineUsageReportsPlanPerRequest(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := openIntegrationDB(t, ctx)
	for _, capacity := range []int{32, 0} {
		config := source.Config()
		config.MaxConns = 1
		config.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheStatement
		config.ConnConfig.DescriptionCacheCapacity = capacity
		pool, err := pgxpool.NewWithConfig(ctx, config)
		require.NoError(t, err)
		t.Cleanup(pool.Close)
		store := newIntegrationStore(pool).Execution()
		until := time.Now().UTC().Truncate(time.Hour)
		filter := executionstore.UsageSeriesFilter{
			OrgID: testOrgID, ProjectIDs: []uuid.UUID{testProjectID}, Until: until,
		}
		_, err = store.SumMachineUsage(ctx, executionstore.UsageReportFilter{
			OrgID: testOrgID, ProjectIDs: filter.ProjectIDs,
		}, true)
		require.NoError(t, err)
		_, _, err = store.FirstMachineUsageAt(ctx, filter)
		require.NoError(t, err)
		buckets := []time.Time{until.Add(-time.Hour)}
		_, err = store.SumModelUsageSeries(ctx, filter, buckets)
		require.NoError(t, err)
		for _, group := range []string{"machine_pool", "profile"} {
			filter.GroupBy = group
			_, err = store.SumMachineUsageSeries(ctx, filter, buckets)
			require.NoError(t, err)
		}
		var prepared []string
		require.NoError(t, pool.QueryRow(ctx, `
SELECT ARRAY(SELECT split_part(statement, ' ', 3) FROM pg_prepared_statements WHERE statement LIKE '-- name: %')`,
		).Scan(&prepared))
		require.Contains(t, prepared, "SumModelCallUsageByBucket")
		for _, name := range []string{
			"SumMachineUsageByBucket", "FirstMachineUsageAt", "SumMachineUsage", "SumMachineUsageByProfileBucket",
		} {
			if capacity == 0 {
				require.Contains(t, prepared, name)
			} else {
				require.NotContains(t, prepared, name)
			}
		}
	}
}

func TestScopedMachineUsagePlans(t *testing.T) {
	ctx := context.Background()
	fixture := newIdlePoolMachineFixture(t, ctx, "machine_usage_plans", idlePoolMachinePolicy{})
	store := fixture.Store
	profile := machineProfileForTest(t, ctx, fixture)
	otherProfile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "other", "Other", testAgentConfigYAML())
	root, child := fixture.AgentID, uuid.New()
	emptyProject := seedAdditionalProjectForTest(t, ctx, store.pool, "empty-usage")
	sparseProject := seedAdditionalProjectForTest(t, ctx, store.pool, "sparse-usage")
	sparseConfig := mustCreateAgentConfig(t, ctx, store, sparseProject)
	otherOrg, otherProject := uuid.New(), uuid.New()
	_, err := store.pool.Exec(ctx, `
INSERT INTO orgs(id, name, created_at, updated_at) VALUES ($1, 'Other org', now(), now())`, otherOrg)
	require.NoError(t, err)
	storagefixture.InsertProject(t, ctx, store.pool, otherOrg, otherProject, "Other project", "other-project", time.Now())
	_, err = store.pool.Exec(ctx, `
INSERT INTO agents(id, root_agent_id, parent_agent_id, subagent_key, org_id, project_id, state, current_config_id,
                   created_at, updated_at)
SELECT $1, id, id, 'fork', org_id, project_id, 'active', current_config_id, now(), now() FROM agents WHERE id = $2`,
		child, root)
	require.NoError(t, err)
	tx, err := store.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `
WITH ids AS (SELECT gen_random_uuid() AS id FROM generate_series(1, 2000)),
other AS (
  INSERT INTO agents(id, root_agent_id, org_id, project_id, state, current_config_id, agent_profile_id,
                     created_at, updated_at)
  SELECT id, id, $1, $2, 'active', $3, $7, now(), now() FROM ids
  RETURNING id),
hours AS (SELECT hour FROM generate_series(date_trunc('hour', now(), 'UTC') - interval '23 hours',
  date_trunc('hour', now(), 'UTC'), interval '1 hour') hour)
INSERT INTO hourly_machine_usage(org_id, project_id, agent_profile_id, agent_id, machine_pool_id, hour, active_ms,
                                 asleep_ms)
SELECT $1, $2, NULL::uuid, agent, $5, hour, 1000, 0 FROM hours
CROSS JOIN (SELECT id FROM other UNION ALL SELECT unnest($4::uuid[])) a(agent)
UNION ALL
SELECT $1, $2, $6, NULL::uuid, NULL::uuid, hour, 2000, 0 FROM hours
UNION ALL
SELECT $1, $2, $7, NULL::uuid, NULL::uuid, hour, 2000000, 0 FROM hours`,
		fixture.OrgID, testProjectID, otherProfile.CurrentConfigID, []uuid.UUID{root, child},
		fixture.PoolID, profile, otherProfile.ID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
WITH retired AS (
  INSERT INTO machines(org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
                       lifecycle_changed_at, provider_options, active_started_at, active_ended_at, deleted_at,
                       created_at, updated_at)
  SELECT $1, pool.id, 'pool', 'retired', pool.provider, 'deleted', now(), '{}',
         date_trunc('hour', now(), 'UTC') - interval '3 hours', date_trunc('hour', now(), 'UTC') - interval '2 hours',
         now(), now() - interval '3 hours', now()
  FROM machine_pools pool CROSS JOIN generate_series(1, 8000)
  WHERE pool.id = $2
  RETURNING id, org_id, active_started_at, active_ended_at
), bound AS (
  INSERT INTO agent_machine_bindings(
    org_id, project_id, agent_id, machine_id, binding_kind, state, created_at, updated_at
  )
  SELECT org_id, $3, $4, id, 'pool', 'released', active_started_at, now() FROM retired
)
INSERT INTO machine_usage_periods(machine_id, period_kind, started_at, ended_at, org_id, project_id, machine_pool_id,
                                  agent_id, agent_profile_id, merged_until)
SELECT id, 'active', active_started_at, active_ended_at, org_id, $3, $2, $4, $5, active_started_at FROM retired`,
		fixture.OrgID, fixture.PoolID, testProjectID, root, profile)
	require.NoError(t, err)
	merged, err := dbsqlc.New(tx).MergeHourlyMachineUsage(ctx, dbsqlc.MergeHourlyMachineUsageParams{HourLimit: 8000})
	require.NoError(t, err)
	require.Equal(t, int64(8000), merged)
	_, err = tx.Exec(ctx, "ANALYZE machine_usage_periods")
	require.NoError(t, err)
	totals := integrationdb.GeneratedQuery(t, "../internal/dbsqlc/machine_usage.sql.go", "SumMachineUsage")
	plans := integrationdb.PreparedPlans(t, tx, totals, fixture.OrgID, false, nil, nil, nil, nil, false, nil, nil)
	for mode, raw := range plans {
		integrationdb.ReadPlan(t, raw).Walk(func(node integrationdb.PlanNode) {
			if node.Relation == "machine_usage_periods" && node.Loops > 0 {
				require.Zero(t, node.Rows, "%s: %s", mode, raw)
				require.Zero(t, node.Removed, "%s scanned fully merged periods: %s", mode, raw)
				require.LessOrEqual(t, node.PlanRows, 10.0, "%s overestimates unmerged history: %s", mode, raw)
			}
		})
	}
	_, err = tx.Exec(ctx, `
WITH bystanders AS (
  SELECT id, row_number() OVER (ORDER BY id) AS n FROM agents
  WHERE project_id = $2 AND agent_profile_id = $6
), owners AS (
  SELECT id, n, $6::uuid AS profile FROM bystanders
  UNION ALL SELECT owner, 0, $5::uuid FROM unnest($3::uuid[]) owner
), machine AS (
  INSERT INTO machines(id, org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
                       lifecycle_changed_at, provider_resource_id, provider_options, active_started_at,
                       active_ended_at, next_reconcile_after, delete_reason_code, created_at, updated_at)
  SELECT gen_random_uuid(), $1, $4, 'pool', 'plan', pool.provider, lifecycle.state, now(), 'plan-' || owners.id,
         '{}', now() - interval '3 hours', CASE lifecycle.state WHEN 'deleting' THEN now() - interval '1 hour' END,
         CASE lifecycle.state WHEN 'deleting' THEN now() END, CASE lifecycle.state WHEN 'deleting' THEN 'test' END,
         now(), now()
  FROM owners
  CROSS JOIN machine_pools pool
  CROSS JOIN LATERAL (SELECT CASE WHEN owners.n BETWEEN 1 AND 1000 THEN 'active' ELSE 'deleting' END AS state) lifecycle
  WHERE pool.id = $4
  RETURNING id, lifecycle_state, active_started_at, active_ended_at, provider_resource_id
), bound AS (
  INSERT INTO agent_machine_bindings(org_id, project_id, agent_id, machine_id, binding_kind, created_at, updated_at)
  SELECT $1, $2, substring(provider_resource_id FROM 6)::uuid, id, 'pool', now(), now() FROM machine
)
INSERT INTO machine_usage_periods(machine_id, period_kind, started_at, ended_at, org_id, project_id, machine_pool_id,
                                  agent_id, agent_profile_id, merged_until)
SELECT machine.id, 'active', date_trunc('milliseconds', machine.active_started_at),
       date_trunc('milliseconds', machine.active_ended_at), $1, $2, $4, owners.id,
       owners.profile, date_trunc('milliseconds', machine.active_started_at)
FROM machine JOIN owners ON 'plan-' || owners.id = machine.provider_resource_id
WHERE machine.lifecycle_state = 'deleting'`,
		fixture.OrgID, testProjectID, []uuid.UUID{root, child}, fixture.PoolID, profile, otherProfile.ID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
INSERT INTO hourly_machine_usage(org_id, project_id, hour, active_ms, asleep_ms)
SELECT $1::uuid, $2::uuid, date_trunc('hour', now(), 'UTC') - n * interval '1 hour', 1000, 0
FROM generate_series(97, 2000) n
UNION ALL
SELECT $3, $4, date_trunc('hour', now(), 'UTC') - n * interval '1 hour', 1000, 0
FROM generate_series(0, 2000) n`,
		fixture.OrgID, sparseProject, otherOrg, otherProject)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `ANALYZE agents, hourly_machine_usage, machine_usage_periods, machines,
agent_machine_bindings, machine_pools, projects, agent_profiles`)
	require.NoError(t, err)
	var orgMachines, familyMachines, queuedMachines int
	require.NoError(t, tx.QueryRow(ctx, `
SELECT (SELECT count(*) FROM machines WHERE org_id = $1),
       (SELECT count(*) FROM agent_machine_bindings
        WHERE org_id = $1 AND agent_id = ANY($2::uuid[]) AND binding_kind = 'pool' AND state = 'attached'),
       (SELECT count(*) FROM machine_usage_periods WHERE org_id = $1 AND merged_until < ended_at)`,
		fixture.OrgID, []uuid.UUID{root, child}).Scan(&orgMachines, &familyMachines, &queuedMachines))
	plan := func(name, args string, want, queued, machines, maxScans int) int {
		t.Helper()
		_, err := tx.Exec(ctx, "PREPARE "+name+" AS "+
			integrationdb.GeneratedQuery(t, "../internal/dbsqlc/machine_usage.sql.go", name))
		require.NoError(t, err)
		defer func() { _, _ = tx.Exec(ctx, "DEALLOCATE "+name) }()
		var raw []byte
		require.NoError(t, tx.QueryRow(ctx, "EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) EXECUTE "+name+"("+args+")").Scan(&raw))
		read, examined, visited, bindings, scans, agentRows := 0, 0, 0, 0, 0, 0
		integrationdb.ReadPlan(t, raw).Walk(func(node integrationdb.PlanNode) {
			if node.Loops == 0 {
				return
			}
			if name == "SumMachineUsageByBucket" || name == "SumMachineUsageByProfileBucket" {
				require.LessOrEqual(t, node.JoinRemoved*node.Loops, float64(100*(want+queued+machines)),
					"chart joins should not compare every bucket with every agent: %s", raw)
			}
			rows := int(math.Round(node.Rows * node.Loops))
			minFiltered := max(0, int(math.Ceil((node.Removed-0.5)*node.Loops)))
			switch node.Relation {
			case "hourly_machine_usage":
				if node.Parallel {
					scans++
				} else {
					scans += int(node.Loops)
				}
				require.Zero(t, node.Removed, "%s %s", name, raw)
				read += rows
			case "machine_usage_periods":
				examined += rows + minFiltered
			case "machines":
				visited += rows + minFiltered
			case "agent_machine_bindings":
				bindings += rows + minFiltered
			case "agents":
				agentRows += rows + minFiltered
			case "machine_pools", "agent_profiles":
				if name == "SumMachineUsageByBucket" || name == "SumMachineUsageByProfileBucket" {
					require.Equal(t, float64(1), node.Loops, "%s looks up %s once: %s", name, node.Relation, raw)
				}
			}
		})
		require.LessOrEqual(t, scans, maxScans, "%s hourly scans: %s", name, raw)
		require.Equal(t, want, read, "%s reads only the requested hours: %s", name, raw)
		require.Equal(t, queued, examined, "%s examines only the requested agents' queued periods: %s", name, raw)
		require.LessOrEqual(t, visited, machines, "%s visits only the machines it reports on, once: %s", name, raw)
		require.LessOrEqual(t, bindings, machines, "%s reads only the requested machines' bindings: %s", name, raw)
		return agentRows
	}
	org, projects := fmt.Sprintf("'%s'", fixture.OrgID), fmt.Sprintf("ARRAY['%s']::uuid[]", testProjectID)
	lastHours := "date_trunc('hour', now(), 'UTC') - interval '1 hour'"
	lastDay := "date_trunc('hour', now(), 'UTC') - interval '23 hours'"
	until := "date_trunc('hour', now(), 'UTC') + interval '1 hour'"
	plan("FirstMachineUsageAt", fmt.Sprintf("%s,%s,%s,ARRAY['%s']::uuid[],true",
		org, until, projects, uuid.New()), 0, 0, 0, 1)
	modes := []string{"force_custom_plan", "force_generic_plan"}
	for _, mode := range modes {
		_, err = tx.Exec(ctx, "SET LOCAL plan_cache_mode="+mode)
		require.NoError(t, err)
		poolFamilyReads := plan("SumMachineUsage", fmt.Sprintf("%s,true,NULL,NULL,%s,ARRAY['%s']::uuid[],true,NULL,NULL",
			org, projects, profile), 2*24, 2, familyMachines, 1)
		require.LessOrEqual(t, poolFamilyReads, 3, "%s: pool reports should only visit the family", mode)
		poolRootReads := plan("SumMachineUsage", fmt.Sprintf("%s,true,NULL,NULL,%s,ARRAY['%s']::uuid[],false,NULL,NULL",
			org, projects, profile), 24, 1, familyMachines, 1)
		require.LessOrEqual(t, poolRootReads, 1, "%s: root-only pool reports should skip the member join", mode)
		for _, byPool := range []bool{true, false} {
			plan("SumMachineUsage", fmt.Sprintf(
				"%s,%t,NULL,NULL,%s,NULL,false,NULL,ARRAY['%s','%s']::uuid[]",
				org, byPool, projects, root, child), 2*24, 2, familyMachines, 1)
		}
		for _, scope := range []string{"NULL", projects} {
			plan("FirstMachineUsageAt", fmt.Sprintf("%s,%s,%s,NULL,false", org, until, scope),
				1, queuedMachines, orgMachines, 1)
			plan("FirstMachineUsageAt", fmt.Sprintf("%s,%s,%s,ARRAY['%s']::uuid[],true", org, until, scope, profile),
				1, 2, familyMachines, 1)
			rootReads := plan("FirstMachineUsageAt", fmt.Sprintf("%s,%s,%s,ARRAY['%s']::uuid[],false",
				org, until, scope, profile), 2, 1, familyMachines, 2)
			require.LessOrEqual(t, rootReads, 2, "%s: one root lookup each for hourly and unmerged usage", mode)
			poolReads := plan("SumMachineUsageByBucket", fmt.Sprintf(
				"%s,%s,%s,%s,NULL,false,ARRAY[%s,date_trunc('hour', now(), 'UTC')],true",
				org, lastHours, until, scope, lastHours), 2*2002, queuedMachines, orgMachines, 1)
			require.Zero(t, poolReads, "%s: unfiltered pool charts should skip agents", mode)
			plan("SumMachineUsageByProfileBucket", fmt.Sprintf("%s,%s,%s,%s,NULL,false,ARRAY[%s]",
				org, lastHours, until, scope, lastHours), 4, queuedMachines, orgMachines, 1)
			plan("SumMachineUsageByBucket", fmt.Sprintf("%s,%s,%s,%s,NULL,false,ARRAY[%s],false",
				org, lastHours, until, scope, lastHours), 4, queuedMachines, orgMachines, 1)
			for _, subagents := range []bool{false, true} {
				agents := 1
				if subagents {
					agents = 2
				}
				args := fmt.Sprintf("%s,%s,%s,%s,ARRAY['%s']::uuid[],%t,ARRAY[%s]",
					org, lastDay, until, scope, profile, subagents, lastDay)
				profileReads := plan("SumMachineUsageByProfileBucket", args, 24, agents, familyMachines, 1)
				require.LessOrEqual(t, profileReads, 3, "%s: profile chart should only visit the family", mode)
				poolReads := plan("SumMachineUsageByBucket", args+",true", agents*24, agents, familyMachines, 1)
				require.LessOrEqual(t, poolReads, 3, "%s: pool chart should only visit the family", mode)
				chartReads := plan("SumMachineUsageByBucket", args+",false", 24, agents, familyMachines, 1)
				require.LessOrEqual(t, chartReads, 3, "%s: ungrouped charts should only visit the family", mode)
				reportReads := plan("SumMachineUsage", fmt.Sprintf(
					"%s,false,%s,%s,%s,ARRAY['%s']::uuid[],%t,NULL,NULL",
					org, lastDay, until, scope, profile, subagents), 24, agents, familyMachines, 1)
				require.LessOrEqual(t, reportReads, 3, "%s: ungrouped reports should only visit the family", mode)
			}
		}
		emptyReads := plan("SumMachineUsageByProfileBucket", fmt.Sprintf(
			"%s,%s,%s,%s,ARRAY['%s']::uuid[],true,ARRAY[%s]",
			org, lastDay, until, projects, uuid.New(), lastDay), 0, 0, 0, 1)
		require.Zero(t, emptyReads, "%s: an empty profile should skip unrelated agents", mode)
	}

	_, err = tx.Exec(ctx, `
INSERT INTO hourly_machine_usage(org_id, project_id, agent_profile_id, agent_id, machine_pool_id, hour, active_ms,
                                 asleep_ms)
VALUES ($1, $2, NULL, $3, $4, date_trunc('hour', now(), 'UTC') - interval '24 hours', 1000, 0),
       ($1, $2, $5, NULL, NULL, date_trunc('hour', now(), 'UTC') - interval '24 hours', 1000, 0)`,
		fixture.OrgID, testProjectID, child, fixture.PoolID, profile)
	require.NoError(t, err)
	for _, mode := range modes {
		_, err = tx.Exec(ctx, "SET LOCAL plan_cache_mode="+mode)
		require.NoError(t, err)
		plan("FirstMachineUsageAt", fmt.Sprintf("%s,%s,%s,ARRAY['%s']::uuid[],false", org, until, projects, profile),
			2, 1, familyMachines, 3)
	}

	_, err = tx.Exec(ctx, `
WITH ids AS (SELECT gen_random_uuid() AS id FROM generate_series(1, 128)),
owners AS (
  INSERT INTO agents(id, root_agent_id, org_id, project_id, state, current_config_id, created_at, updated_at)
  SELECT id, id, $1, $2, 'active', $3, now(), now() FROM ids RETURNING id
)
INSERT INTO hourly_machine_usage(org_id, project_id, agent_id, machine_pool_id, hour, active_ms, asleep_ms)
SELECT $1, $2, id, $4::uuid, date_trunc('hour', now(), 'UTC') - n * interval '1 hour', 1000, 0
FROM owners CROSS JOIN generate_series(25, 96) n
UNION ALL
SELECT $1, $2, (SELECT id FROM owners LIMIT 1), $4, date_trunc('hour', now(), 'UTC'), 1000, 0
UNION ALL
SELECT $1, $2, NULL, NULL, date_trunc('hour', now(), 'UTC'), 1000, 0
UNION ALL
SELECT $1, $2, NULL, NULL, date_trunc('hour', now(), 'UTC') - n * interval '1 hour', 128000, 0
FROM generate_series(25, 96) n`,
		fixture.OrgID, sparseProject, sparseConfig, fixture.PoolID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, "ANALYZE agents, hourly_machine_usage, projects")
	require.NoError(t, err)
	checkProjectPlan := func(name string, want int, args ...any) {
		t.Helper()
		query := integrationdb.GeneratedQuery(t, "../internal/dbsqlc/machine_usage.sql.go", name)
		for mode, raw := range integrationdb.PreparedPlans(t, tx, query, args...) {
			rows, blocks := 0, 0
			integrationdb.ReadPlan(t, raw).Walk(func(node integrationdb.PlanNode) {
				if node.Loops == 0 {
					return
				}
				switch node.Relation {
				case "hourly_machine_usage":
					require.Zero(t, node.Removed, "%s %s filtered hourly rows: %s", mode, name, raw)
					rows += int(node.Rows * node.Loops)
					blocks += node.Hit + node.Read
				case "agents":
					if name == "SumMachineUsageByProfileBucket" {
						require.Zero(t, node.Rows+node.Removed, "%s enumerated unrelated agents: %s", mode, raw)
					}
				case "machine_usage_periods", "machines", "agent_machine_bindings":
					require.Zero(t, node.Rows+node.Removed, "%s read unrelated %s: %s", name, node.Relation, raw)
				}
			})
			require.Equal(t, want, rows, "%s %s hourly rows: %s", mode, name, raw)
			require.LessOrEqual(t, blocks, 64, "%s %s hourly buffers: %s", mode, name, raw)
		}
	}
	var end time.Time
	require.NoError(t, tx.QueryRow(ctx, "SELECT "+until).Scan(&end))
	since := end.Add(-24 * time.Hour)
	for _, tc := range []struct {
		ids  string
		want int
	}{
		{fmt.Sprintf("{%s}", emptyProject), 0},
		{fmt.Sprintf("{%s}", sparseProject), 1},
		{fmt.Sprintf("{%s,%s}", sparseProject, emptyProject), 1},
	} {
		for _, byPool := range []bool{false, true} {
			checkProjectPlan("SumMachineUsage", tc.want, fixture.OrgID, byPool, since, end, tc.ids, nil, false, nil, nil)
		}
		checkProjectPlan("SumMachineUsageByBucket", tc.want, fixture.OrgID, since, end, tc.ids, nil, false,
			[]time.Time{since}, true)
		checkProjectPlan("SumMachineUsageByProfileBucket", tc.want, fixture.OrgID, since, end, tc.ids, nil, false,
			[]time.Time{since})
		checkProjectPlan("FirstMachineUsageAt", tc.want, fixture.OrgID, end, tc.ids, nil, false)
	}

	profileIDs := []string{profile.String()}
	for i := range 10 {
		projectID := seedAdditionalProjectForTest(t, ctx, store.pool, fmt.Sprintf("profile-usage-%d", i))
		configID := mustCreateAgentConfig(t, ctx, store, projectID)
		p, err := store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
			ProjectID: projectID, Name: "Profile", CurrentConfigID: configID,
		})
		require.NoError(t, err)
		profileIDs = append(profileIDs, p.ID.String())
		_, err = tx.Exec(ctx, `
WITH owner AS (
  INSERT INTO agents(id, root_agent_id, org_id, project_id, state, current_config_id, agent_profile_id,
                     created_at, updated_at)
  VALUES ($1, $1, $2, $3, 'active', $4, $5, now(), now())
  RETURNING org_id, project_id, agent_profile_id, id
)
INSERT INTO hourly_machine_usage(org_id, project_id, agent_profile_id, agent_id, machine_pool_id, hour,
                                 active_ms, asleep_ms)
SELECT org_id, project_id, scope.profile, scope.agent, scope.pool,
       date_trunc('hour', now(), 'UTC') - n * interval '1 hour', 1000, 0
FROM owner CROSS JOIN generate_series(0, 23) n
CROSS JOIN LATERAL (VALUES (NULL::uuid, id, $6::uuid), (agent_profile_id, NULL, NULL)) scope(profile, agent, pool)`,
			uuid.New(), fixture.OrgID, projectID, configID, p.ID, fixture.PoolID)
		require.NoError(t, err)
	}
	_, err = tx.Exec(ctx, "ANALYZE agents, hourly_machine_usage, projects, agent_profiles")
	require.NoError(t, err)
	for _, mode := range modes {
		_, err = tx.Exec(ctx, "SET LOCAL plan_cache_mode="+mode)
		require.NoError(t, err)
		plan("SumMachineUsageByProfileBucket", fmt.Sprintf(
			"%s,%s,%s,NULL,'{%s}'::uuid[],false,ARRAY[%s]", org, lastDay, until, strings.Join(profileIDs, ","), lastDay),
			24*len(profileIDs), 1, familyMachines, len(profileIDs))
	}
}

func TestMachineUsageMergeLocksAgentsInOrder(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	f := newIdlePoolMachineFixture(t, ctx, "usage_lock_order", idlePoolMachinePolicy{})
	pool := f.Store.pool
	const count = 20
	_, err := pool.Exec(ctx, `
WITH owners AS (
  INSERT INTO agents(id, root_agent_id, org_id, project_id, state, current_config_id, created_at, updated_at)
  SELECT md5('agent-' || n)::uuid, md5('agent-' || n)::uuid, org_id, project_id,
         'active', current_config_id, now(), now()
  FROM agents CROSS JOIN generate_series(1, $1::int) n WHERE id=$2
  RETURNING org_id, project_id, id
), machines_created AS (
  INSERT INTO machines(org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
                       lifecycle_changed_at, provider_resource_id, provider_options, active_started_at,
                       created_at, updated_at)
  SELECT owners.org_id, pool.id, 'pool', 'merge', pool.provider, 'active', now()-interval '2 hours',
         owners.id::text, '{}', now()-interval '2 hours', now()-interval '2 hours', now()
  FROM owners CROSS JOIN machine_pools pool WHERE pool.id=$3
  RETURNING org_id, id, provider_resource_id
)
INSERT INTO agent_machine_bindings(org_id, project_id, agent_id, machine_id, binding_kind, created_at, updated_at)
SELECT m.org_id, owners.project_id, owners.id, m.id, 'pool', now(), now()
FROM machines_created m JOIN owners ON owners.id=m.provider_resource_id::uuid`, count, f.AgentID, f.PoolID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `
INSERT INTO machine_usage_periods(
    machine_id, period_kind, started_at, ended_at, org_id, project_id,
    machine_pool_id, agent_id, agent_profile_id, merged_until
)
SELECT u.* FROM machines m CROSS JOIN LATERAL machine_usage_rows(
  m.org_id, m.id, m.machine_pool_id, NULL, NULL,
  date_trunc('hour',now(),'UTC') - interval '30 minutes', date_trunc('hour',now(),'UTC')
) u WHERE m.machine_pool_id=$1 AND m.id<>$2`, f.PoolID, f.MachineID)
	require.NoError(t, err)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT id FROM agents WHERE project_id=$1
		AND id IN (SELECT agent_id FROM machine_usage_periods WHERE merged_until < ended_at)
		ORDER BY id LIMIT 1 FOR UPDATE`, testProjectID)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		_, mergeErr := f.Store.Execution().MergeHourlyMachineUsage(ctx, count)
		done <- mergeErr
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "MergeHourlyMachineUsage", 1)
	_, err = tx.Exec(ctx, `SELECT id FROM agents WHERE project_id=$1 ORDER BY id FOR UPDATE NOWAIT`, testProjectID)
	require.NoError(t, err, "the merge must wait on the first agent before taking locks on later agents")
	require.NoError(t, tx.Commit(ctx))
	require.NoError(t, <-done)
	var merged int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM hourly_machine_usage WHERE machine_pool_id=$1`, f.PoolID).Scan(&merged))
	require.Equal(t, count, merged)
}
