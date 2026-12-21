//go:build integration

package executionstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestDaemonRuntimeTemporalInvariantsRejectImpossibleHistory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "daemon-runtime-temporal-invariants")

	_, err := fixture.Store.pool.Exec(ctx, `
UPDATE daemon_runtimes
SET last_seen_at = last_seen_at - interval '1 microsecond'
WHERE org_id = $1 AND machine_id = $2 AND id = $3
`, fixture.OrgID, fixture.MachineID, fixture.RuntimeID)
	assertPgConstraint(t, err, "23514", "daemon_runtimes_last_seen_monotonic")

	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE daemon_runtimes
SET created_at = last_seen_at + interval '1 microsecond'
WHERE org_id = $1 AND machine_id = $2 AND id = $3
`, fixture.OrgID, fixture.MachineID, fixture.RuntimeID)
	assertPgConstraint(t, err, "23514", "daemon_runtimes_time_order_check")

	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE daemon_runtimes
SET state = 'ended',
    state_reason_code = 'invalid_time_order',
    ended_at = last_seen_at - interval '1 microsecond',
    updated_at = statement_timestamp()
WHERE org_id = $1 AND machine_id = $2 AND id = $3
	`, fixture.OrgID, fixture.MachineID, fixture.RuntimeID)
	assertPgConstraint(t, err, "23514", "daemon_runtimes_time_order_check")

	var lastSeenAt time.Time
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT last_seen_at
FROM daemon_runtimes
WHERE org_id = $1 AND machine_id = $2 AND id = $3
`, fixture.OrgID, fixture.MachineID, fixture.RuntimeID).Scan(&lastSeenAt), "load daemon runtime last seen time")
	waitForDatabaseTime(t, ctx, fixture.Store.pool, lastSeenAt.Add(time.Millisecond))
	ended, err := fixture.Store.Execution().EndDaemonRuntime(ctx, fixture.authority())
	require.NoError(t, err, "end daemon runtime")
	require.NotNil(t, ended.EndedAt, "ended daemon runtime = %+v, want end after %s", ended, lastSeenAt)
	require.True(t, ended.EndedAt.After(lastSeenAt), "ended daemon runtime = %+v, want end after %s", ended, lastSeenAt)
	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE daemon_runtimes
SET state = 'ended', updated_at = statement_timestamp()
WHERE org_id = $1 AND machine_id = $2 AND id = $3
`, fixture.OrgID, fixture.MachineID, fixture.RuntimeID)
	require.NoError(t, err, "repeat ended daemon runtime state")
	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE daemon_runtimes
SET state = 'active',
    state_reason_code = NULL,
    state_reason_message = '',
    ended_at = NULL,
    updated_at = statement_timestamp()
WHERE org_id = $1 AND machine_id = $2 AND id = $3
`, fixture.OrgID, fixture.MachineID, fixture.RuntimeID)
	assertPgConstraint(t, err, "23514", "daemon_runtimes_last_seen_monotonic")

	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE daemon_runtimes
SET state = 'active',
    state_reason_code = NULL,
    state_reason_message = '',
    last_seen_at = $4::timestamptz,
    lease_expires_at = $4::timestamptz + interval '1 hour',
    ended_at = NULL,
    updated_at = statement_timestamp()
WHERE org_id = $1 AND machine_id = $2 AND id = $3
`, fixture.OrgID, fixture.MachineID, fixture.RuntimeID, lastSeenAt)
	assertPgConstraint(t, err, "23514", "daemon_runtimes_last_seen_monotonic")
}

func TestMachineOnlineIntervalsTrackAndCapDaemonLeaseSessions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	mustCreateProjectOperatorUser(t, ctx, store, "machine-intervals@example.com", "Machine Intervals")
	machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Machine Interval Test",
		IdempotencyKey: "machine-interval-test",
	})
	require.NoError(t, err, "create machine")
	token, err := store.Execution().CreateBYOMachineDaemonToken(ctx, executionstore.CreateBYOMachineDaemonTokenInput{
		OrgID:     testOrgID,
		MachineID: machine.ID,
		Name:      "machine-interval-daemon",
	})
	require.NoError(t, err, "create daemon token")
	daemonInstanceID := testID("machine-interval-daemon")
	runtime, err := store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            testOrgID,
		MachineID:        machine.ID,
		DaemonTokenID:    token.Record.ID,
		DaemonInstanceID: daemonInstanceID,
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     time.Hour,
	})
	require.NoError(t, err, "register daemon runtime")

	intervals := loadMachineOnlineIntervals(t, ctx, pool, machine.ID)
	if len(intervals) != 1 || intervals[0].DaemonRuntimeID != runtime.ID ||
		intervals[0].StartedAt.After(runtime.LastSeenAt) || intervals[0].EndedAt != nil {
		t.Fatalf("initial online intervals = %+v", intervals)
	}

	_, err = store.Execution().HeartbeatDaemonRuntime(ctx, executionstore.DaemonRuntimeLeaseInput{
		Authority: executionstore.DaemonRuntimeAuthority{
			OrgID:           testOrgID,
			MachineID:       machine.ID,
			DaemonRuntimeID: runtime.ID,
			DaemonTokenID:   token.Record.ID,
		},
		DaemonInstanceID: daemonInstanceID,
		LeaseTimeout:     time.Hour,
	})
	require.NoError(t, err, "heartbeat daemon runtime")
	intervals = loadMachineOnlineIntervals(t, ctx, pool, machine.ID)
	require.Len(t, intervals, 1, "ordinary heartbeat changed intervals")
	require.Nil(t, intervals[0].EndedAt, "ordinary heartbeat changed intervals")
	refreshed, err := store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            testOrgID,
		MachineID:        machine.ID,
		DaemonTokenID:    token.Record.ID,
		DaemonInstanceID: daemonInstanceID,
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     time.Hour,
	})
	require.NoError(t, err, "refresh daemon runtime registration")
	if refreshed.ID != runtime.ID || len(loadMachineOnlineIntervals(t, ctx, pool, machine.ID)) != 1 {
		t.Fatalf("registration refresh created another online interval: %+v", refreshed)
	}
	_, err = pool.Exec(ctx, `
INSERT INTO machine_online_intervals(
    org_id, machine_id, daemon_runtime_id, started_at
) VALUES ($1, $2, $3, statement_timestamp())
`, testOrgID, machine.ID, runtime.ID)
	require.Error(t, err, "second open machine interval was accepted")
	_, err = pool.Exec(ctx, `
UPDATE machine_online_intervals
SET ended_at = started_at - interval '1 second', end_reason_code = 'invalid'
WHERE org_id = $1 AND machine_id = $2 AND ended_at IS NULL
`, testOrgID, machine.ID)
	require.Error(t, err, "online interval accepted an end before its start")

	ended, err := store.Execution().EndDaemonRuntime(ctx, executionstore.DaemonRuntimeAuthority{
		OrgID:           testOrgID,
		MachineID:       machine.ID,
		DaemonRuntimeID: runtime.ID,
		DaemonTokenID:   token.Record.ID,
	})
	require.NoError(t, err, "end daemon runtime")
	intervals = loadMachineOnlineIntervals(t, ctx, pool, machine.ID)
	if len(intervals) != 1 || intervals[0].EndedAt == nil || ended.EndedAt == nil ||
		!intervals[0].EndedAt.Equal(*ended.EndedAt) {
		t.Fatalf("closed online interval = %+v, runtime = %+v", intervals, ended)
	}
	_, err = pool.Exec(ctx,
		`UPDATE machine_online_intervals SET ended_at = ended_at + interval '1 second' WHERE id = $1`, intervals[0].ID)
	require.Error(t, err, "closed online interval accepted a rewrite")
	_, err = pool.Exec(ctx, `DELETE FROM machine_online_intervals WHERE id = $1`, intervals[0].ID)
	require.Error(t, err, "closed online interval accepted a delete")

	var revivedLastSeen time.Time
	require.NoError(t, pool.QueryRow(ctx, `
UPDATE daemon_runtimes
SET state = 'active',
    state_reason_code = NULL,
    state_reason_message = '',
    last_seen_at = statement_timestamp(),
    lease_expires_at = statement_timestamp() + interval '1 hour',
    ended_at = NULL,
    updated_at = statement_timestamp()
WHERE org_id = $1 AND machine_id = $2 AND id = $3
RETURNING last_seen_at
`, testOrgID, machine.ID, runtime.ID).Scan(&revivedLastSeen), "revive daemon runtime")
	intervals = loadMachineOnlineIntervals(t, ctx, pool, machine.ID)
	require.Len(t, intervals, 2, "revived online intervals")
	require.Nil(t, intervals[1].EndedAt, "revived online intervals")
	require.True(t, intervals[1].StartedAt.Equal(revivedLastSeen), "revived online intervals")
	revivedLeaseExpires := expireDaemonRuntimeLeaseForTest(t, ctx, store, testOrgID, machine.ID, runtime.ID)

	renewed, err := store.Execution().HeartbeatDaemonRuntime(ctx, executionstore.DaemonRuntimeLeaseInput{
		Authority: executionstore.DaemonRuntimeAuthority{
			OrgID:           testOrgID,
			MachineID:       machine.ID,
			DaemonRuntimeID: runtime.ID,
			DaemonTokenID:   token.Record.ID,
		},
		DaemonInstanceID: daemonInstanceID,
		LeaseTimeout:     time.Hour,
	})
	require.NoError(t, err, "renew daemon runtime after lease lapse")
	renewedLastSeen, renewedLeaseExpires := renewed.LastSeenAt, renewed.LeaseExpiresAt
	intervals = loadMachineOnlineIntervals(t, ctx, pool, machine.ID)
	require.Len(t, intervals, 3, "post-lapse online intervals")
	require.NotNil(t, intervals[1].EndedAt, "post-lapse online intervals")
	require.True(t, intervals[1].EndedAt.Equal(revivedLeaseExpires), "post-lapse online intervals")
	require.Equal(t, "daemon_lease_expired", intervals[1].EndReason, "post-lapse online intervals")
	require.Nil(t, intervals[2].EndedAt, "post-lapse online intervals")
	require.True(t, intervals[2].StartedAt.Equal(renewedLastSeen), "post-lapse online intervals")

	var effectiveEnd, observedThrough, confirmedThrough time.Time
	require.NoError(t, pool.QueryRow(ctx, `
SELECT effective_end_at, observed_through, confirmed_through
FROM machine_online_interval_facts
WHERE id = $1
`, intervals[2].ID).Scan(&effectiveEnd, &observedThrough, &confirmedThrough), "load capped online interval fact")
	if !effectiveEnd.Equal(renewedLeaseExpires) || observedThrough.After(effectiveEnd) ||
		observedThrough.Before(intervals[2].StartedAt) ||
		!confirmedThrough.Equal(renewedLastSeen) {
		t.Fatalf("interval fact = effective end %s observed through %s confirmed through %s; interval = %+v",
			effectiveEnd, observedThrough, confirmedThrough, intervals[2])
	}

	replacement, err := store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            testOrgID,
		MachineID:        machine.ID,
		DaemonTokenID:    token.Record.ID,
		DaemonInstanceID: testID("machine-interval-replacement-daemon"),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     time.Hour,
	})
	require.NoError(t, err, "register replacement daemon runtime")
	intervals = loadMachineOnlineIntervals(t, ctx, pool, machine.ID)
	if len(intervals) != 4 || intervals[2].EndedAt == nil ||
		intervals[2].EndReason != "daemon_runtime_replaced" ||
		intervals[3].DaemonRuntimeID != replacement.ID || intervals[3].EndedAt != nil {
		t.Fatalf("replacement daemon online intervals = %+v", intervals)
	}
	require.NoError(t, pool.QueryRow(ctx, `
SELECT confirmed_through
FROM machine_online_interval_facts
WHERE id = $1
`, intervals[2].ID).Scan(&confirmedThrough), "load closed online interval confirmation")
	if !confirmedThrough.Equal(*intervals[2].EndedAt) {
		t.Fatalf("closed interval confirmed through %s, want %s", confirmedThrough, *intervals[2].EndedAt)
	}
	_, err = store.Execution().DeleteMachine(ctx,
		executionstore.DeleteMachineInput{OrgID: testOrgID, MachineID: machine.ID})
	require.NoError(t, err, "delete machine with active online interval")
	intervals = loadMachineOnlineIntervals(t, ctx, pool, machine.ID)
	require.Len(t, intervals, 4, "deleted-machine online intervals")
	require.NotNil(t, intervals[3].EndedAt, "deleted-machine online intervals")
	require.Equal(t, "machine_deleted", intervals[3].EndReason, "deleted-machine online intervals")
}

type machineOnlineIntervalTestRecord struct {
	ID              uuid.UUID
	DaemonRuntimeID uuid.UUID
	StartedAt       time.Time
	EndedAt         *time.Time
	EndReason       string
}

func loadMachineOnlineIntervals(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	machineID uuid.UUID,
) []machineOnlineIntervalTestRecord {
	t.Helper()
	rows, err := pool.Query(ctx, `
SELECT id, daemon_runtime_id, started_at, ended_at, coalesce(end_reason_code, '')
FROM machine_online_intervals
WHERE org_id = $1 AND machine_id = $2
ORDER BY started_at, id
`, testOrgID, machineID)
	require.NoError(t, err, "query machine online intervals")
	defer rows.Close()
	var intervals []machineOnlineIntervalTestRecord
	for rows.Next() {
		var interval machineOnlineIntervalTestRecord
		require.NoError(t, rows.Scan(&interval.ID, &interval.DaemonRuntimeID, &interval.StartedAt, &interval.EndedAt,
			&interval.EndReason), "scan machine online interval")
		intervals = append(intervals, interval)
	}
	require.NoError(t, rows.Err(), "iterate machine online intervals")
	return intervals
}
