//go:build integration

package executionstore_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

type queuedMachineUsage struct {
	Asleep         bool
	StartedAt      time.Time
	EndedAt        time.Time
	ProjectID      uuid.UUID
	AgentID        uuid.UUID
	AgentProfileID *uuid.UUID
}

func queuedMachineUsageForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	machineID uuid.UUID,
) []queuedMachineUsage {
	t.Helper()
	rows, err := store.pool.Query(ctx, `
SELECT asleep, started_at, ended_at, project_id, agent_id, agent_profile_id
FROM pending_machine_usage WHERE machine_id = $1 ORDER BY started_at, asleep`, machineID)
	require.NoError(t, err)
	queued, err := pgx.CollectRows(rows, pgx.RowToStructByPos[queuedMachineUsage])
	require.NoError(t, err)
	for index := range queued {
		queued[index].StartedAt, queued[index].EndedAt = queued[index].StartedAt.UTC(), queued[index].EndedAt.UTC()
	}
	return queued
}

func agentMachineUsageForTest(
	t *testing.T,
	ctx context.Context,
	fixture idlePoolMachineFixture,
	window executionstore.UsageWindow,
) executionstore.MachineUsageTotals {
	t.Helper()
	report, err := fixture.Store.Execution().SumAgentsUsage(ctx, executionstore.SumAgentsUsageInput{
		OrgID: fixture.OrgID, ProjectID: testProjectID, AgentIDs: []uuid.UUID{fixture.AgentID}, Window: window,
	})
	require.NoError(t, err)
	totals, err := report.Totals()
	require.NoError(t, err)
	if len(report.MachinePools) > 0 {
		require.Len(t, report.MachinePools, 1)
		require.Equal(t, fixture.PoolID, report.MachinePools[0].MachinePoolID)
		require.Equal(t, totals.Machines, report.MachinePools[0].Totals)
	}
	return totals.Machines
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
       date_trunc('milliseconds', active_ended_at) AT TIME ZONE 'UTC',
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
	period := func(asleep bool, startedAt, endedAt time.Time) queuedMachineUsage {
		return queuedMachineUsage{Asleep: asleep, StartedAt: startedAt, EndedAt: endedAt, ProjectID: testProjectID,
			AgentID: fixture.AgentID, AgentProfileID: &profile}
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
	require.Empty(t, queuedMachineUsageForTest(t, ctx, store, fixture.MachineID), "open periods aren't queued")
	waitPastMillisecond(*firstSleep)
	_, err = store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID: fixture.OrgID, MachineID: fixture.MachineID, DaemonTokenID: fixture.TokenID,
		DaemonInstanceID: fixture.DaemonID, DaemonVersion: "1.0.0", LeaseTimeout: testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "wake")
	queued := queuedMachineUsageForTest(t, ctx, store, fixture.MachineID)
	require.Len(t, queued, 1, "waking queues the finished asleep period once")
	require.Equal(t, period(true, *firstSleep, queued[0].EndedAt), queued[0])

	_, err = store.Execution().SleepDaemonRuntime(ctx,
		fixture.authorityForRuntime(activeDaemonRuntimeID(t, ctx, store, fixture.OrgID, fixture.MachineID)))
	require.NoError(t, err)
	_, _, secondSleep := machineTimes()
	waitPastMillisecond(*secondSleep)
	markMachineDeletingForTest(t, ctx, fixture)
	_, end, stillAsleep := machineTimes()
	require.NotNil(t, end, "leaving active stamps the end")
	require.Equal(t, secondSleep, stillAsleep)
	require.Equal(t, []queuedMachineUsage{
		period(false, start, *end),
		queued[0],
		period(true, *secondSleep, *end),
	}, queuedMachineUsageForTest(t, ctx, store, fixture.MachineID),
		"leaving active queues the active period and the open asleep period once, ending both when it left")

	window := executionstore.UsageWindow{Until: new(end.Truncate(time.Hour).Add(time.Hour))}
	usage := agentMachineUsageForTest(t, ctx, fixture, window)
	require.Equal(t, end.Sub(start).Milliseconds(), usage.ActiveMs)
	require.Equal(t, queued[0].EndedAt.Sub(queued[0].StartedAt).Milliseconds()+end.Sub(*secondSleep).Milliseconds(),
		usage.AsleepMs)
	merged, err := store.Execution().MergeHourlyMachineUsage(ctx, 10_000)
	require.NoError(t, err)
	require.Positive(t, merged)
	require.Empty(t, queuedMachineUsageForTest(t, ctx, store, fixture.MachineID))
	require.Equal(t, usage, agentMachineUsageForTest(t, ctx, fixture, window), "merging doesn't change usage")

	stats, err := store.Execution().AgentProfileStats(ctx, executionstore.AgentProfileStatsInput{
		OrgID: fixture.OrgID, ProjectIDs: []uuid.UUID{testProjectID}, AgentProfileIDs: []uuid.UUID{profile},
	})
	require.NoError(t, err)
	require.Equal(t, usage, stats[profile].Usage.Machines, "profile rows match agent rows")
	totals, err := store.Execution().AgentUsageTotals(ctx, executionstore.AgentUsageTotalsInput{
		OrgID: fixture.OrgID, ProjectIDs: []uuid.UUID{testProjectID}, AgentIDs: []uuid.UUID{fixture.AgentID},
	})
	require.NoError(t, err)
	require.Equal(t, usage, totals[fixture.AgentID].Machines)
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
		totals, err := store.Execution().AgentUsageTotals(ctx, executionstore.AgentUsageTotalsInput{
			OrgID: fixture.OrgID, ProjectIDs: []uuid.UUID{testProjectID}, AgentIDs: []uuid.UUID{parent.ID, child.Agent.ID},
		})
		require.NoError(t, err)
		require.Zero(t, totals[child.Agent.ID].Machines, "sharing a machine does not transfer ownership")
		return totals[parent.ID].Machines
	}
	require.Positive(t, familyUsage().ActiveMs)
	markMachineDeletingForTest(t, ctx, fixture)
	queued := queuedMachineUsageForTest(t, ctx, store, fixture.MachineID)
	require.Len(t, queued, 1)
	require.Equal(t, parent.ID, queued[0].AgentID)
	want := executionstore.MachineUsageTotals{ActiveMs: queued[0].EndedAt.Sub(queued[0].StartedAt).Milliseconds()}
	require.Equal(t, want, familyUsage())
	_, err = store.Execution().MergeHourlyMachineUsage(ctx, 1000)
	require.NoError(t, err)
	require.Empty(t, queuedMachineUsageForTest(t, ctx, store, fixture.MachineID))
	require.Equal(t, want, familyUsage())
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
	queue := func(asleep bool, startedAt, endedAt time.Time) {
		t.Helper()
		_, err := store.pool.Exec(ctx, `
INSERT INTO pending_machine_usage(machine_id, asleep, started_at, ended_at, org_id, project_id, machine_pool_id,
                                  agent_id, agent_profile_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, fixture.MachineID, asleep, startedAt, endedAt, fixture.OrgID,
			testProjectID, fixture.PoolID, fixture.AgentID, profile)
		require.NoError(t, err)
	}
	queue(false, at("10:20"), at("14:15"))
	queue(true, at("10:40"), at("11:10"))
	queue(true, at("13:00"), at("14:15"))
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
	require.Len(t, queuedMachineUsageForTest(t, ctx, store, fixture.MachineID), 3)

	for piece := 1; piece <= 9; piece++ {
		merged, err = store.Execution().MergeHourlyMachineUsage(ctx, 1)
		require.NoError(t, err)
		require.Equal(t, int64(1), merged, "piece %d", piece)
		require.Equal(t, clipped, agentMachineUsageForTest(t, ctx, fixture, window), "piece %d", piece)
	}
	require.Empty(t, queuedMachineUsageForTest(t, ctx, store, fixture.MachineID))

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
		got, found, err := store.Execution().FirstUsageAt(ctx, executionstore.UsageSeriesFilter{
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
		series, err := store.Execution().SumUsageSeries(ctx, executionstore.UsageSeriesFilter{
			OrgID: fixture.OrgID, ProjectIDs: []uuid.UUID{testProjectID},
			Since: &since, Until: until, IncludeMachineRows: true,
		}, []time.Time{since})
		require.NoError(t, err)
		require.Len(t, series.MachineRows, 1, stage)
		require.Equal(t, want, series.MachineRows[0].Totals, stage)
	}
	merge := func() {
		t.Helper()
		merged, err := store.Execution().MergeHourlyMachineUsage(ctx, 1000)
		require.NoError(t, err)
		require.Positive(t, merged)
	}
	check("open sleep")
	require.NoError(t, dbsqlc.New(store.pool).ClearMachineSleep(ctx, dbsqlc.ClearMachineSleepParams{
		OrgID: fixture.OrgID, ID: fixture.MachineID,
	}))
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
	profile := machineProfileForTest(t, ctx, fixture)
	hour := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	queue := func(machine uuid.UUID, asleep bool, startedAt, endedAt time.Time) {
		t.Helper()
		_, err := store.pool.Exec(ctx, `
INSERT INTO pending_machine_usage(machine_id, asleep, started_at, ended_at, org_id, project_id, machine_pool_id,
                                  agent_id, agent_profile_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, machine, asleep, startedAt, endedAt, fixture.OrgID, testProjectID,
			fixture.PoolID, fixture.AgentID, profile)
		require.NoError(t, err)
	}
	for _, asleepFrom := range []*time.Time{nil, new(hour.Add(30 * time.Minute))} {
		machine := addUsageMachine(t, ctx, fixture, hour, new(hour.Add(time.Hour)))
		queue(machine, false, hour, hour.Add(time.Hour))
		if asleepFrom != nil {
			queue(machine, true, *asleepFrom, hour.Add(time.Hour))
		}
	}
	sharedHour := executionstore.MachineUsageTotals{
		ActiveMs: 2 * time.Hour.Milliseconds(), AsleepMs: 30 * time.Minute.Milliseconds(),
	}
	series := func(bucketStarts []time.Time, until time.Time, machineRows bool) executionstore.UsageSeries {
		t.Helper()
		series, err := store.Execution().SumUsageSeries(ctx, executionstore.UsageSeriesFilter{
			OrgID: fixture.OrgID, ProjectIDs: []uuid.UUID{testProjectID}, IncludeMachineRows: machineRows,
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
			got := series(bucketStarts, hour.Add(2*time.Hour), true)
			require.Len(t, got.MachineRows, 1, message)
			row := got.MachineRows[0]
			require.Equal(t, []any{bucket, fixture.PoolID, uuid.Nil, sharedHour},
				[]any{row.Bucket, row.MachinePoolID, row.ProfileID, row.Totals}, message)
			require.Equal(t, sharedHour, got.Totals.Machines, message)
			got = series(bucketStarts, hour.Add(2*time.Hour), false)
			require.Empty(t, got.MachineRows, "model charts skip machine rows")
			require.Equal(t, sharedHour, got.Totals.Machines, "model charts keep machine totals: %s", message)
		}
	}
	requireSharedHour("machines sharing an agent hour add up")
	merged, err := store.Execution().MergeHourlyMachineUsage(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), merged)
	requireSharedHour("a partial merge doesn't change the chart")
	_, err = store.Execution().MergeHourlyMachineUsage(ctx, 10_000)
	require.NoError(t, err)
	var queued int
	require.NoError(t, store.pool.QueryRow(ctx, `SELECT count(*) FROM pending_machine_usage WHERE org_id = $1`,
		fixture.OrgID).Scan(&queued))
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
	for _, row := range series(months, until, true).MachineRows {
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
		_, err = store.SumProjectUsage(ctx, executionstore.SumProjectUsageInput{
			OrgID: testOrgID, ProjectID: testProjectID,
		})
		require.NoError(t, err)
		_, _, err = store.FirstUsageAt(ctx, filter)
		require.NoError(t, err)
		_, err = store.SumUsageSeries(ctx, filter, []time.Time{until.Add(-time.Hour)})
		require.NoError(t, err)

		filter.IncludeMachineRows = true
		_, err = store.SumUsageSeries(ctx, filter, []time.Time{until.Add(-time.Hour)})
		require.NoError(t, err)

		var prepared []string
		require.NoError(t, pool.QueryRow(ctx, `
SELECT ARRAY(SELECT split_part(statement, ' ', 3) FROM pg_prepared_statements WHERE statement LIKE '-- name: %')`,
		).Scan(&prepared))
		require.Contains(t, prepared, "SumModelCallUsageByBucket")
		for _, name := range []string{
			"SumMachineUsageByBucket", "FirstMachineUsageAt", "SumMachineUsageByPool", "SumMachineUsageTotals",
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
	root, child := fixture.AgentID, uuid.New()
	_, err := store.pool.Exec(ctx, `
INSERT INTO agents(id, root_agent_id, parent_agent_id, subagent_key, org_id, project_id, state, current_config_id,
                   created_at, updated_at)
SELECT $1, id, id, 'fork', org_id, project_id, 'active', current_config_id, now(), now() FROM agents WHERE id = $2`,
		child, root)
	require.NoError(t, err)
	tx, err := store.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	emptyProject := uuid.New()
	_, err = tx.Exec(ctx, `INSERT INTO projects(id, org_id, name, created_at, updated_at)
VALUES ($1, $2, 'empty usage', now(), now())`, emptyProject, fixture.OrgID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
WITH ids AS (SELECT gen_random_uuid() AS id FROM generate_series(1, 2000)),
other AS (INSERT INTO agents(id, root_agent_id, org_id, project_id, state, current_config_id, created_at, updated_at)
  SELECT id, id, $1, $2, 'active', (SELECT current_config_id FROM agents WHERE id = $3), now(), now() FROM ids
  RETURNING id),
hours AS (SELECT hour FROM generate_series(date_trunc('hour', now(), 'UTC') - interval '23 hours',
  date_trunc('hour', now(), 'UTC'), interval '1 hour') hour)
INSERT INTO hourly_machine_usage(org_id, project_id, agent_profile_id, agent_id, machine_pool_id, hour, active_ms,
                                 asleep_ms)
SELECT $1, $2, NULL::uuid, agent, $5, hour, 1000, 0 FROM hours
CROSS JOIN (SELECT id FROM other UNION ALL SELECT unnest($4::uuid[])) a(agent)
UNION ALL
SELECT $1, $2, $6, NULL::uuid, NULL::uuid, hour, 2000, 0 FROM hours`,
		fixture.OrgID, testProjectID, root, []uuid.UUID{root, child}, fixture.PoolID, profile)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
WITH bystanders AS (
  SELECT id, row_number() OVER (ORDER BY id) AS n FROM agents
  WHERE project_id = $2 AND id <> ALL($3::uuid[]) AND parent_agent_id IS NULL AND agent_profile_id IS NULL
  ORDER BY id LIMIT 2000
), owners AS (
  SELECT id, n, false AS family FROM bystanders
  UNION ALL SELECT owner, 0, true FROM unnest($3::uuid[]) owner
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
INSERT INTO pending_machine_usage(machine_id, asleep, started_at, ended_at, org_id, project_id, machine_pool_id,
                                  agent_id, agent_profile_id)
SELECT machine.id, false, date_trunc('milliseconds', machine.active_started_at),
       date_trunc('milliseconds', machine.active_ended_at), $1, $2, $4, owners.id,
       CASE WHEN owners.family THEN $5::uuid END
FROM machine JOIN owners ON 'plan-' || owners.id = machine.provider_resource_id
WHERE machine.lifecycle_state = 'deleting'`,
		fixture.OrgID, testProjectID, []uuid.UUID{root, child}, fixture.PoolID, profile)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
WITH retired AS (
  INSERT INTO machines(org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
                       lifecycle_changed_at, provider_options, active_started_at, active_ended_at, deleted_at,
                       created_at, updated_at)
  SELECT $1, pool.id, 'pool', 'retired', pool.provider, 'deleted', now(), '{}',
         now() - interval '2 days', now() - interval '1 day', now(), now() - interval '2 days', now()
  FROM machine_pools pool CROSS JOIN generate_series(1, 4000)
  WHERE pool.id = $2
  RETURNING id, org_id, active_started_at
)
INSERT INTO agent_machine_bindings(
  org_id, project_id, agent_id, machine_id, binding_kind, state, created_at, updated_at
)
SELECT org_id, $3, $4, id, 'pool', 'released', active_started_at, now() FROM retired`,
		fixture.OrgID, fixture.PoolID, testProjectID, root)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `ANALYZE agents, hourly_machine_usage, pending_machine_usage, machines,
agent_machine_bindings, machine_pools, projects, agent_profiles`)
	require.NoError(t, err)
	var orgMachines, familyMachines, queuedMachines int
	require.NoError(t, tx.QueryRow(ctx, `
SELECT (SELECT count(*) FROM machines WHERE org_id = $1),
       (SELECT count(*) FROM agent_machine_bindings
        WHERE org_id = $1 AND agent_id = ANY($2::uuid[]) AND binding_kind = 'pool' AND state = 'attached'),
       (SELECT count(*) FROM pending_machine_usage WHERE org_id = $1)`,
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
			if name == "SumMachineUsageByBucket" {
				require.LessOrEqual(t, node.JoinRemoved*node.Loops, float64(100*(want+queued+machines)),
					"chart joins should not compare every bucket with every agent: %s", raw)
			}
			switch node.Relation {
			case "hourly_machine_usage":
				scans += int(node.Loops)
				require.Zero(t, node.Removed, "%s %s", name, raw)
				read += int(node.Rows * node.Loops)
			case "pending_machine_usage":
				examined += int((node.Rows + node.Removed) * node.Loops)
			case "machines":
				visited += int((node.Rows + node.Removed) * node.Loops)
			case "agent_machine_bindings":
				bindings += int((node.Rows + node.Removed) * node.Loops)
			case "agents":
				agentRows += int((node.Rows + node.Removed) * node.Loops)
			case "machine_pools", "agent_profiles":
				if name == "SumMachineUsageByBucket" {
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
	emptyProjects := fmt.Sprintf("ARRAY['%s']::uuid[]", emptyProject)
	plan("SumMachineUsageByBucket", fmt.Sprintf("%s,%s,%s,%s,NULL,false,'machine_pool',ARRAY[%s]",
		org, lastDay, until, emptyProjects, lastDay), 0, 0, 0, 1)
	plan("SumMachineUsageTotals", fmt.Sprintf("%s,%s,%s,%s,NULL,false",
		org, lastDay, until, emptyProjects), 0, 0, 0, 1)
	plan("FirstMachineUsageAt", fmt.Sprintf("%s,%s,%s,NULL,false", org, until, emptyProjects), 0, 0, 0, 1)
	plan("FirstMachineUsageAt", fmt.Sprintf("%s,%s,%s,ARRAY['%s']::uuid[],true",
		org, until, projects, uuid.New()), 0, 0, 0, 1)
	modes := []string{"force_custom_plan", "force_generic_plan"}
	for _, mode := range modes {
		_, err = tx.Exec(ctx, "SET LOCAL plan_cache_mode="+mode)
		require.NoError(t, err)
		plan("SumMachineUsageByPool", fmt.Sprintf("%s,NULL,NULL,%s,ARRAY['%s']::uuid[],true,NULL,NULL",
			org, projects, profile), 2*24, 2, familyMachines, 1)
		poolRootReads := plan("SumMachineUsageByPool", fmt.Sprintf("%s,NULL,NULL,%s,ARRAY['%s']::uuid[],false,NULL,NULL",
			org, projects, profile), 24, 1, familyMachines, 1)
		require.LessOrEqual(t, poolRootReads, 1, "%s: root-only pool reports should skip the member join", mode)
		plan("SumMachineUsageByAgentTree", fmt.Sprintf("%s,%s,ARRAY['%s']::uuid[]", org, projects, root), 2*24, 2,
			familyMachines, 1)
		profileReads := plan("SumMachineUsageByAgentProfile", fmt.Sprintf("%s,NULL,%s,ARRAY['%s']::uuid[]",
			org, projects, profile), 24, 2, familyMachines, 1)
		require.LessOrEqual(t, profileReads, 3, "%s: one root lookup and two family member lookups", mode)
		for _, scope := range []string{"NULL", projects} {
			plan("FirstMachineUsageAt", fmt.Sprintf("%s,%s,%s,NULL,false", org, until, scope),
				1, queuedMachines, orgMachines, 1)
			plan("FirstMachineUsageAt", fmt.Sprintf("%s,%s,%s,ARRAY['%s']::uuid[],true", org, until, scope, profile),
				1, 2, familyMachines, 1)
			rootReads := plan("FirstMachineUsageAt", fmt.Sprintf("%s,%s,%s,ARRAY['%s']::uuid[],false",
				org, until, scope, profile), 2, 1, familyMachines, 2)
			require.LessOrEqual(t, rootReads, 2, "%s: one root lookup each for hourly and unmerged usage", mode)
			poolReads := plan("SumMachineUsageByBucket", fmt.Sprintf(
				"%s,%s,%s,%s,NULL,false,'machine_pool',ARRAY[%s,date_trunc('hour', now(), 'UTC')]",
				org, lastHours, until, scope, lastHours), 2*2002, queuedMachines, orgMachines, 1)
			require.Zero(t, poolReads, "%s: unfiltered pool charts should skip agents", mode)
		}
		plan("SumMachineUsageByBucket", fmt.Sprintf("%s,%s,%s,%s,ARRAY['%s']::uuid[],true,'profile',ARRAY[%s]",
			org, lastDay, until, projects, profile, lastDay), 2*24, 2, familyMachines, 2)
		plan("SumMachineUsageTotals", fmt.Sprintf("%s,%s,%s,%s,ARRAY['%s']::uuid[],true",
			org, lastDay, until, projects, profile), 2*24, 2, familyMachines, 2)
		emptyReads := plan("SumMachineUsageByAgentProfile", fmt.Sprintf("%s,NULL,%s,ARRAY['%s']::uuid[]",
			org, projects, uuid.New()), 0, 0, 0, 1)
		require.Zero(t, emptyReads, "%s: an empty profile should skip unrelated agents", mode)
		plan("SumMachineUsageByBucket", fmt.Sprintf("%s,%s,%s,%s,ARRAY['%s']::uuid[],true,'profile',ARRAY[%s]",
			org, lastDay, until, projects, uuid.New(), lastDay), 0, 0, 0, 2)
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
}

func TestMachineUsageExplicitWriters(t *testing.T) {
	ctx := t.Context()
	f := newIdlePoolMachineFixture(t, ctx, "usage_writers", idlePoolMachinePolicy{PoolMinutes: new(5)})
	setMachineSandboxURL(t, ctx, f.Store, f.MachineID, "https://usage.test/")
	_, err := f.Store.Execution().SleepDaemonRuntime(ctx, f.authority())
	require.NoError(t, err)
	backdateIdleMachineForTest(t, ctx, f, time.Hour)
	tx, err := f.Store.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `
DROP TRIGGER IF EXISTS machines_stamp_active_period ON machines;
DROP TRIGGER IF EXISTS machines_queue_usage ON machines;`)
	require.NoError(t, err)
	var provisioning uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `
INSERT INTO machines(org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
                     lifecycle_changed_at, provider_resource_id, provider_provision_attempted_at,
                     provider_options, next_reconcile_after, created_at, updated_at)
SELECT org_id, id, 'pool', 'starting', provider, 'provisioning', now(), 'new-resource', now(), '{}', now(), now(), now()
FROM machine_pools WHERE id=$1 RETURNING id`, f.PoolID).Scan(&provisioning))
	_, err = dbsqlc.New(tx).CompletePoolMachineProvisioning(ctx, dbsqlc.CompletePoolMachineProvisioningParams{
		OrgID: f.OrgID, ID: provisioning, ProviderResourceID: new("new-resource"),
	})
	require.NoError(t, err)
	var stamped bool
	require.NoError(t, tx.QueryRow(ctx, `SELECT active_started_at=lifecycle_changed_at FROM machines WHERE id=$1`,
		provisioning).Scan(&stamped))
	require.True(t, stamped)
	var version int64
	var provider, resource string
	var asleep, start time.Time
	var grant uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `
SELECT m.lifecycle_version, m.provider, m.provider_resource_id, m.asleep_since, m.active_started_at,
       g.project_machine_pool_grant_id
FROM machines m JOIN project_machine_grants g ON g.machine_id=m.id WHERE m.id=$1`, f.MachineID).
		Scan(&version, &provider, &resource, &asleep, &start, &grant))
	_, err = tx.Exec(ctx, `
INSERT INTO org_managed_work_admission(
  org_id, new_managed_work_allowed, admission_changed_at, delete_machines_after_minutes
)
VALUES($1,false,now()-interval '1 day',5)`, f.OrgID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE machines SET provider_runtime_mismatch_since=asleep_since WHERE id=$1`, f.MachineID)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, file string
		args       []any
	}{
		{"ClearMachineSleep", "machine_daemon", []any{f.OrgID, f.MachineID}},
		{"MarkPoolMachineDeleting", "execution_resources", []any{"test", "", f.OrgID, f.MachineID, version}},
		{"MarkMachinePoolMachinesDeleting", "execution_resources", []any{"test", "", f.OrgID, f.PoolID}},
		{"MarkManagedWorkDeniedPoolMachineDeleting", "execution_resources", []any{f.OrgID, f.MachineID, version}},
		{"MarkPoolGrantMachinesDeleting", "project_machine_pool_grants", []any{f.OrgID, testProjectID, grant}},
		{"MarkRemovedAgentPoolSourceMachinesDeleting", "agent_machine_bindings", []any{
			"test", "", testProjectID, f.AgentID, f.PoolID,
		}},
		{"MarkArchivedAgentPoolMachinesDeleting", "agent_machine_bindings", []any{"test", "", testProjectID, f.AgentID}},
		{"ClaimPoolMachineDeletion", "execution_resources", []any{60, f.OrgID, f.MachineID, version, 60, 3, "test", "", 25}},
		{"ClaimExpiredIdlePoolMachineDeletion", "execution_resources", []any{f.OrgID, f.MachineID, 25}},
		{"ClaimProviderRuntimeMismatchDeletion", "provider_runtime_reconciliation", []any{
			25, f.OrgID, f.MachineID, f.PoolID, version, provider, resource, asleep, 0, nil, f.RuntimeID, asleep, 0,
		}},
		{"ClaimProviderRuntimeTerminatedDeletion", "provider_runtime_reconciliation", []any{
			25, f.OrgID, f.MachineID, f.PoolID, version, provider, resource, asleep, nil, f.RuntimeID, asleep,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub, err := tx.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = sub.Rollback(ctx) }()
			switch tc.name {
			case "MarkMachinePoolMachinesDeleting":
				_, err = sub.Exec(ctx, `UPDATE machine_pools SET deleted_at=statement_timestamp() WHERE id=$1`, f.PoolID)
			case "MarkArchivedAgentPoolMachinesDeleting":
				_, err = sub.Exec(ctx, `UPDATE agents SET state='archived',archived_at=statement_timestamp() WHERE id=$1`,
					f.AgentID)
			case "ClaimPoolMachineDeletion":
				_, err = sub.Exec(ctx, `UPDATE machines SET current_daemon_runtime_id=NULL WHERE id=$1`, f.MachineID)
			}
			require.NoError(t, err)
			query := integrationdb.GeneratedQuery(t, "../internal/dbsqlc/"+tc.file+".sql.go", tc.name)
			for range 2 {
				_, err = sub.Exec(ctx, query, tc.args...)
				require.NoError(t, err)
			}
			var active, sleeps int
			var correct bool
			require.NoError(t, sub.QueryRow(ctx, `
SELECT count(*) FILTER (WHERE NOT p.asleep), count(*) FILTER (WHERE p.asleep),
       coalesce(bool_and(p.agent_id=$2 AND p.started_at=date_trunc('milliseconds',
         CASE WHEN p.asleep THEN $3::timestamptz ELSE $4::timestamptz END)
         AND p.ended_at=date_trunc('milliseconds',coalesce(m.active_ended_at,m.updated_at))), false)
FROM pending_machine_usage p JOIN machines m ON m.id=p.machine_id WHERE p.machine_id=$1`,
				f.MachineID, f.AgentID, asleep, start).Scan(&active, &sleeps, &correct))
			require.Equal(t, 1, sleeps)
			if tc.name == "ClearMachineSleep" {
				require.Zero(t, active)
			} else {
				require.Equal(t, 1, active)
			}
			require.True(t, correct)
		})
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
INSERT INTO pending_machine_usage
SELECT u.* FROM machines m CROSS JOIN LATERAL machine_usage_periods(
  m.org_id, m.id, m.machine_pool_id, NULL, NULL,
  date_trunc('hour',now(),'UTC') - interval '30 minutes', date_trunc('hour',now(),'UTC')
) u WHERE m.machine_pool_id=$1 AND m.id<>$2`, f.PoolID, f.MachineID)
	require.NoError(t, err)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT id FROM agents WHERE project_id=$1
		AND id IN (SELECT agent_id FROM pending_machine_usage) ORDER BY id LIMIT 1 FOR UPDATE`, testProjectID)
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
