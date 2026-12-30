//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/require"
)

func TestProviderRuntimeCandidateStorageLifecycleAndPagination(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "candidate-lifecycle", true)
	first := fixture.insertInactiveMachine(t, ctx, "first")
	second := fixture.insertInactiveMachine(t, ctx, "second")

	fixture.insertNeverConnectedMachine(t, ctx, "never-connected")
	fixture.insertInactiveBYOMachine(t, ctx, "byo")
	online := fixture.insertInactiveMachine(t, ctx, "online")
	onlineDaemonInstanceID := uuid.New()
	onlineRegistration, err := fixture.store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            testOrgID,
			MachineID:        online.machineID,
			DaemonTokenID:    online.tokenID,
			DaemonInstanceID: onlineDaemonInstanceID,
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     time.Minute,
		},
	)
	require.NoError(t, err, "make excluded machine online")
	_, err = fixture.pool.Exec(ctx, `
UPDATE machines
SET provider_runtime_mismatch_since = statement_timestamp()
WHERE org_id = $1 AND id = $2
`, testOrgID, online.machineID)
	require.NoError(t, err, "seed stale provider runtime mismatch before heartbeat")
	_, err = fixture.store.Execution().HeartbeatDaemonRuntime(ctx, executionstore.DaemonRuntimeLeaseInput{
		Authority: executionstore.DaemonRuntimeAuthority{
			OrgID:           testOrgID,
			MachineID:       online.machineID,
			DaemonRuntimeID: onlineRegistration.Runtime.ID,
			DaemonTokenID:   online.tokenID,
		},
		DaemonInstanceID: onlineDaemonInstanceID,
		LeaseTimeout:     time.Minute,
	})
	require.NoError(t, err, "heartbeat online machine with stale provider runtime mismatch")
	var onlineMismatchSince *time.Time
	require.NoError(t, fixture.pool.QueryRow(ctx,
		`SELECT provider_runtime_mismatch_since FROM machines WHERE org_id = $1 AND id = $2`, testOrgID,
		online.machineID).Scan(&onlineMismatchSince), "load provider runtime mismatch after heartbeat")
	if onlineMismatchSince != nil {
		t.Fatalf("heartbeat did not clear provider runtime mismatch: %s", *onlineMismatchSince)
	}
	transitional := fixture.insertInactiveMachine(t, ctx, "transitional")
	before := fixture.discoveryCandidate(t, ctx, transitional.machineID)
	_, deleting, err := fixture.store.Execution().MarkPoolMachineDeleting(ctx, executionstore.MachineDeletingInput{
		OrgID: testOrgID, MachineID: transitional.machineID, ExpectedLifecycleVersion: before.LifecycleVersion,
		LifecycleReasonCode: "test_cleanup", LifecycleReasonMessage: "test cleanup",
	})
	require.NoError(t, err, "mark discovery candidate deleting")
	require.True(t, deleting)
	unprotected := fixture
	unprotected.machinePool = createProviderRuntimeMachinePoolForTest(t, ctx, fixture.store, fixture.secretID,
		"candidate-disabled", false)
	unprotected.insertInactiveMachine(t, ctx, "disabled")

	var candidates []executionstore.ProviderRuntimeCandidate
	cursor := executionstore.ListProviderRuntimeCandidatesInput{Limit: 1}
	for {
		page, err := fixture.store.Execution().ListProviderRuntimeDiscoveryCandidates(ctx, cursor)
		require.NoError(t, err, "list provider runtime candidates")
		if len(page) == 0 {
			break
		}
		require.Equal(t, 1, len(page), "candidate page size")
		candidates = append(candidates, page[0])
		cursor.AfterMachineID = page[0].MachineID
	}
	require.Len(t, candidates, 2, "discovery candidates")
	wantMachines := map[uuid.UUID]bool{first.machineID: true, second.machineID: true}
	for _, candidate := range candidates {
		if !wantMachines[candidate.MachineID] {
			t.Fatalf("unexpected discovery candidate: %+v", candidate)
		}
		delete(wantMachines, candidate.MachineID)
		require.NotEmpty(t, candidate.ScopeKey, "candidate scope identity = %+v", candidate)
		require.NotEqual(t, uuid.Nil, candidate.ProviderAuthVersionID, "candidate scope identity = %+v", candidate)
		require.Equal(t, fixture.secretID, candidate.ProviderAuthSecretID, "candidate scope identity = %+v", candidate)
		require.NotContains(t, string(candidate.ScopeKey), fixture.providerToken,
			"provider runtime scope key contains credential material")
	}
	if len(wantMachines) != 0 || candidates[0].ScopeKey != candidates[1].ScopeKey {
		t.Fatalf("candidate pagination lost machines or split one scope: %+v", candidates)
	}

	candidate := candidates[0]
	marked, err := fixture.store.Execution().MarkProviderRuntimeMismatch(ctx, candidate)
	require.NoError(t, err, "mark provider runtime mismatch")
	require.True(t, marked, "mark provider runtime mismatch")
	if marked, err := fixture.store.Execution().MarkProviderRuntimeMismatch(ctx, candidate); err != nil || marked {
		t.Fatalf("repeat mismatch mark = (%t, %v), want idempotent no-op", marked, err)
	}
	require.Len(t, listDueProviderRuntimeCandidatesForTest(t, ctx, fixture.store, 10*time.Minute), 0,
		"not-yet-due mismatch candidates")
	secondCandidate := candidates[1]
	require.NotEqual(t, candidate.MachineID, secondCandidate.MachineID,
		"candidate pagination returned the same machine twice")
	if marked, err := fixture.store.Execution().MarkProviderRuntimeMismatch(ctx,
		secondCandidate); err != nil || !marked {
		t.Fatalf("mark second provider runtime mismatch = (%t, %v)", marked, err)
	}
	fixture.backdateMismatch(t, ctx, candidate.MachineID)
	fixture.backdateMismatch(t, ctx, secondCandidate.MachineID)
	var due []executionstore.ProviderRuntimeCandidate
	dueCursor := executionstore.ListDueProviderRuntimeMismatchesInput{
		Limit:             1,
		ConfirmationGrace: time.Millisecond,
		InactivityGrace:   time.Millisecond,
	}
	for {
		page, err := fixture.store.Execution().ListDueProviderRuntimeMismatches(ctx, dueCursor)
		require.NoError(t, err, "page due provider runtime mismatches")
		if len(page) == 0 {
			break
		}
		require.Len(t, page, 1, "due mismatch page")
		require.NotNil(t, page[0].ProviderRuntimeMismatchSince, "due mismatch page")
		due = append(due, page[0])
		dueCursor.After = executionstore.ProviderRuntimeMismatchCursor{
			MismatchSince: *page[0].ProviderRuntimeMismatchSince,
			MachineID:     page[0].MachineID,
		}
	}
	require.Len(t, due, 2, "due mismatch candidates")
	result, err := fixture.store.Execution().ApplyProviderRuntimeInactiveObservation(ctx, due[0])
	if err != nil || !result.Applied || result.WakeAttemptCleared {
		t.Fatalf("clear mismatch = (%+v, %v)", result, err)
	}
	if result, err := fixture.store.Execution().ApplyProviderRuntimeInactiveObservation(ctx,
		due[0]); err != nil || result.Applied {
		t.Fatalf("repeat mismatch clear = (%+v, %v), want fenced no-op", result, err)
	}
	_, err = fixture.pool.Exec(ctx, `
UPDATE machines
SET asleep_since = asleep_since + interval '1 second',
    updated_at = statement_timestamp()
WHERE org_id = $1 AND id = $2
`, testOrgID, due[1].MachineID)
	require.NoError(t, err, "advance machine inactivity epoch")
	if result, err := fixture.store.Execution().ApplyProviderRuntimeInactiveObservation(ctx,
		due[1]); err != nil || result.Applied {
		t.Fatalf("stale inactive observation = (%+v, %v), want fenced no-op", result, err)
	}
}

func TestProviderRuntimeCandidatesDeriveCrashedDaemonInactivity(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		activateEnded bool
	}{{name: "expired active runtime", activateEnded: true}, {name: "ended runtime"}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newProviderRuntimeStorageFixture(t, ctx, "crashed-"+test.name, true)
			machine := fixture.insertInactiveMachine(t, ctx, "crashed-"+test.name)
			if test.activateEnded {
				_, err := fixture.pool.Exec(ctx, `
UPDATE daemon_runtimes
SET state = 'active',
    state_reason_code = NULL,
    last_seen_at = ended_at,
    lease_expires_at = ended_at + interval '1 microsecond',
    ended_at = NULL,
    updated_at = statement_timestamp()
WHERE org_id = $1 AND machine_id = $2 AND id = $3
`, testOrgID, machine.machineID, machine.runtimeID)
				require.NoError(t, err, "restore expired daemon runtime to active")
			}
			_, err := fixture.pool.Exec(ctx, `
UPDATE machines
SET asleep_since = NULL,
    updated_at = statement_timestamp()
WHERE org_id = $1 AND id = $2
`, testOrgID, machine.machineID)
			require.NoError(t, err, "clear daemon-reported sleep state")
			var expectedInactiveSince time.Time
			require.NoError(t, fixture.pool.QueryRow(ctx, `
SELECT runtime.effective_end_at
FROM daemon_runtime_connection_facts runtime
WHERE runtime.org_id = $1 AND runtime.machine_id = $2 AND runtime.id = $3
`, testOrgID, machine.machineID, machine.runtimeID).Scan(&expectedInactiveSince), "load expected inactive timestamp")
			candidate := fixture.discoveryCandidate(t, ctx, machine.machineID)
			require.True(t, candidate.InactiveSince.Equal(expectedInactiveSince), "candidate inactive_since = %s, want %s",
				candidate.InactiveSince, expectedInactiveSince)
			candidate = fixture.dueCandidate(t, ctx, machine.machineID)
			if _, claimed, err := fixture.store.Execution().ClaimProviderRuntimeMismatchDeletion(ctx,
				providerRuntimeClaimInput(candidate)); err != nil || !claimed {
				t.Fatalf("claim crashed runtime deletion = (%t, %v), want true/nil", claimed, err)
			}
			var state string
			var endedAt *time.Time
			require.NoError(t, fixture.pool.QueryRow(ctx, `
SELECT state, ended_at
FROM daemon_runtimes
WHERE org_id = $1 AND machine_id = $2 AND id = $3
`, testOrgID, machine.machineID, machine.runtimeID).Scan(&state, &endedAt), "load claimed daemon runtime")
			require.Equal(t, "ended", state, "claimed daemon runtime")
			require.NotNil(t, endedAt, "claimed daemon runtime")
		})
	}
}

func TestProviderRuntimeMismatchGraceStartsAfterLifecycleLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "mismatch-lock-time", true)
	machine := fixture.insertInactiveMachine(t, ctx, "mismatch-lock-time")
	candidate := fixture.discoveryCandidate(t, ctx, machine.machineID)

	blockingTx, err := fixture.pool.Begin(ctx)
	require.NoError(t, err, "begin provider runtime mismatch blocker")
	defer func() { _ = blockingTx.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, blockingTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID),
		"get provider runtime mismatch blocker backend")
	_, err = blockingTx.Exec(ctx, `
SELECT id
FROM machines
WHERE org_id = $1 AND id = $2
FOR UPDATE
`, testOrgID, machine.machineID)
	require.NoError(t, err, "lock machine before provider runtime mismatch mark")

	type markResult struct {
		marked bool
		err    error
	}
	done := make(chan markResult, 1)
	go func() {
		marked, err := fixture.store.Execution().MarkProviderRuntimeMismatch(context.Background(), candidate)
		done <- markResult{marked: marked, err: err}
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, fixture.pool, "-- name: LockMachineForLifecycle", blockingPID)
	_, err = blockingTx.Exec(ctx, `SELECT pg_sleep(0.2)`)
	require.NoError(t, err, "hold provider runtime mismatch lifecycle lock")
	var lockReleasedAfter time.Time
	require.NoError(t, fixture.pool.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&lockReleasedAfter),
		"capture provider runtime mismatch lock boundary")
	require.NoError(t, blockingTx.Commit(ctx), "release provider runtime mismatch lifecycle lock")
	result := <-done
	require.NoError(t, result.err, "mark provider runtime mismatch after lock wait")
	require.True(t, result.marked, "mark provider runtime mismatch after lock wait")

	var mismatchSince time.Time
	require.NoError(t, fixture.pool.QueryRow(ctx, `
SELECT provider_runtime_mismatch_since
FROM machines
WHERE org_id = $1 AND id = $2
`, testOrgID, machine.machineID).Scan(&mismatchSince), "load provider runtime mismatch timestamp")
	require.False(t, mismatchSince.Before(lockReleasedAfter),
		"provider runtime mismatch started at %s before lifecycle lock release boundary %s", mismatchSince, lockReleasedAfter)
}

func TestMachineWakeWaitingBehindOrganizationDeletionRejectsDeletedScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "wake-org-delete", true)
	machine := fixture.insertInactiveMachine(t, ctx, "wake-org-delete")
	attached := fixture.createProcessFixture(t, ctx, machine, "wake-org-delete")
	owner := createSecretTestUser(t, ctx, fixture.store, "Wake Organization Owner", "owner")

	// Hold deletion after its resource locks, before it archives the attached agent.
	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	_, err := dbsqlc.New(controlTx).LockAgentInProject(ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: attached.AgentID})
	require.NoError(t, err, "lock attached agent before organization deletion")

	deleteDone := integrationdb.RunAsyncError(func() error {
		_, deleteErr := fixture.store.Organizations().DeleteOrganizationOnceForIntegration(ctx, testOrgID,
			userPrincipal(owner.ID))
		return deleteErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentInProject", 1)

	wakeDone := integrationdb.RunAsync(func() (executionstore.MachineWakeDisposition, error) {
		return fixture.store.Execution().IntegrationBeginMachineWakeOnce(ctx, testOrgID, machine.machineID,
			fixture.machinePool.ID, time.Minute)
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockOrganizationLifecycleShared", 1)

	require.NoError(t, controlTx.Commit(ctx), "release machine wake control transaction")
	require.NoError(t, integrationdb.Await(t, deleteDone, "organization deletion"), "delete organization")
	wakeResult := integrationdb.Await(t, wakeDone, "machine wake")
	require.NoError(t, wakeResult.Err, "machine wake after organization deletion")
	require.Equal(t, executionstore.MachineWakeUnavailable, wakeResult.Value, "machine wake after organization deletion")

	var wakeAttemptCount int
	var agentState, machineState string
	require.NoError(t, fixture.pool.QueryRow(
		ctx,
		`SELECT
		   (SELECT count(*)::int FROM machines
		    WHERE org_id = $1 AND id = $2 AND wake_attempt_expires_at IS NOT NULL),
		   (SELECT state FROM agents WHERE id = $3),
		   (SELECT lifecycle_state FROM machines WHERE org_id = $1 AND id = $2)`,
		testOrgID,
		machine.machineID,
		attached.AgentID,
	).Scan(&wakeAttemptCount, &agentState, &machineState), "count wake attempts after organization deletion")
	require.Equal(t, 0, wakeAttemptCount, "deleted scope: wake attempts")
	require.Equal(t, "archived", agentState, "deleted scope: wake attempts")
	require.Equal(t, "deleting", machineState, "deleted scope: wake attempts")
}

func TestMachineWakeIntentFencesRuntimeProtectionDeletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "wake-intent", true)
	machine := fixture.insertInactiveMachine(t, ctx, "wake-intent")

	disposition, err := fixture.store.Execution().BeginMachineWake(ctx, testOrgID, machine.machineID,
		fixture.machinePool.ID, time.Minute)
	require.NoError(t, err, "begin protected machine wake")
	require.Equal(t, executionstore.MachineWakeReady, disposition, "begin protected machine wake")
	var firstWakeExpiresAt *time.Time
	require.NoError(t, fixture.pool.QueryRow(ctx,
		`SELECT wake_attempt_expires_at FROM machines WHERE org_id = $1 AND id = $2`, testOrgID,
		machine.machineID).Scan(&firstWakeExpiresAt), "load machine wake intent")
	require.NotNil(t, firstWakeExpiresAt, "protected machine wake did not persist intent")

	disposition, err = fixture.store.Execution().BeginMachineWake(ctx, testOrgID, machine.machineID,
		fixture.machinePool.ID, time.Minute)
	require.NoError(t, err, "repeat protected machine wake")
	require.Equal(t, executionstore.MachineWakePending, disposition, "repeat protected machine wake")
	var repeatedWakeExpiresAt *time.Time
	require.NoError(t, fixture.pool.QueryRow(ctx,
		`SELECT wake_attempt_expires_at FROM machines WHERE org_id = $1 AND id = $2`, testOrgID,
		machine.machineID).Scan(&repeatedWakeExpiresAt), "reload machine wake intent")
	if repeatedWakeExpiresAt == nil || !repeatedWakeExpiresAt.Equal(*firstWakeExpiresAt) {
		t.Fatalf("repeat wake changed deadline from %v to %v", firstWakeExpiresAt, repeatedWakeExpiresAt)
	}

	candidate := fixture.discoveryCandidate(t, ctx, machine.machineID)
	if marked, err := fixture.store.Execution().MarkProviderRuntimeMismatch(ctx, candidate); err != nil || !marked {
		t.Fatalf("mark provider runtime mismatch = (%t, %v), want true/nil", marked, err)
	}
	fixture.backdateMismatch(t, ctx, machine.machineID)
	candidate = fixture.discoveryCandidate(t, ctx, machine.machineID)
	for _, due := range listDueProviderRuntimeCandidatesForTest(t, ctx, fixture.store, time.Millisecond) {
		require.NotEqual(t, machine.machineID, due.MachineID, "fresh wake appeared in due provider runtime mismatches")
	}
	if _, claimed, err := fixture.store.Execution().ClaimProviderRuntimeMismatchDeletion(
		ctx,
		executionstore.ClaimProviderRuntimeMismatchDeletionInput{
			Candidate:         candidate,
			ConfirmationGrace: time.Millisecond,
			InactivityGrace:   time.Millisecond,
		},
	); err != nil || claimed {
		t.Fatalf("deletion during fresh wake = (%t, %v), want false/nil", claimed, err)
	}

	candidate = fixture.discoveryCandidate(t, ctx, machine.machineID)
	result, err := fixture.store.Execution().ApplyProviderRuntimeInactiveObservation(ctx, candidate)
	if err != nil || !result.Applied || result.WakeAttemptCleared {
		t.Fatalf("apply inactive observation during wake = (%+v, %v)", result, err)
	}
	var wakeExpiresAt *time.Time
	require.NoError(t, fixture.pool.QueryRow(ctx,
		`SELECT wake_attempt_expires_at FROM machines WHERE org_id = $1 AND id = $2`, testOrgID,
		machine.machineID).Scan(&wakeExpiresAt), "load wake deadline after fresh inactive observation")
	if wakeExpiresAt == nil || !wakeExpiresAt.Equal(*firstWakeExpiresAt) {
		t.Fatalf("fresh inactive observation changed wake deadline from %v to %v", firstWakeExpiresAt, wakeExpiresAt)
	}
	if disposition, err = fixture.store.Execution().BeginMachineWake(ctx, testOrgID, machine.machineID,
		fixture.machinePool.ID, time.Minute); err != nil || disposition != executionstore.MachineWakePending {
		t.Fatalf("wake after fresh inactive observation = (%v, %v), want pending", disposition, err)
	}
	if _, err := fixture.pool.Exec(ctx, `
UPDATE machines
SET wake_attempt_expires_at = statement_timestamp() - interval '1 millisecond'
WHERE org_id = $1 AND id = $2
`, testOrgID, machine.machineID); err != nil {
		t.Fatalf("expire machine wake deadline: %v", err)
	}
	if disposition, err = fixture.store.Execution().BeginMachineWake(ctx, testOrgID, machine.machineID,
		fixture.machinePool.ID, time.Minute); err != nil || disposition != executionstore.MachineWakeUnresolved {
		t.Fatalf("wake with unresolved expired attempt = (%v, %v), want unresolved", disposition, err)
	}
	candidate = fixture.discoveryCandidate(t, ctx, machine.machineID)
	require.True(t, candidate.WakeAttemptExpired, "expired wake candidate = %+v, want PostgreSQL-owned expiry", candidate)
	straddled := candidate
	straddled.WakeAttemptExpired = false
	result, err = fixture.store.Execution().ApplyProviderRuntimeInactiveObservation(ctx, straddled)
	if err != nil || result.Applied || result.WakeAttemptCleared {
		t.Fatalf("pre-expiry inactive observation after wake expiry = (%+v, %v)", result, err)
	}
	require.NoError(t, fixture.pool.QueryRow(ctx,
		`SELECT wake_attempt_expires_at FROM machines WHERE org_id = $1 AND id = $2`, testOrgID,
		machine.machineID).Scan(&wakeExpiresAt), "load wake deadline after straddled inactive observation")
	require.NotNil(t, wakeExpiresAt, "pre-expiry inactive observation cleared wake after its deadline")
	result, err = fixture.store.Execution().ApplyProviderRuntimeInactiveObservation(ctx, candidate)
	if err != nil || !result.Applied || !result.WakeAttemptCleared {
		t.Fatalf("apply inactive observation after wake expiry = (%+v, %v)", result, err)
	}
	disposition, err = fixture.store.Execution().BeginMachineWake(ctx, testOrgID, machine.machineID,
		fixture.machinePool.ID, time.Minute)
	require.NoError(t, err, "wake after authoritative inactive observation")
	require.Equal(t, executionstore.MachineWakeReady, disposition, "wake after authoritative inactive observation")
}

func TestExpiredMachineWakeDoesNotFenceRuntimeProtectionDeletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "expired-wake-deletion", true)
	machine := fixture.insertInactiveMachine(t, ctx, "expired-wake-deletion")
	if disposition, err := fixture.store.Execution().BeginMachineWake(ctx, testOrgID, machine.machineID,
		fixture.machinePool.ID, time.Minute); err != nil || disposition != executionstore.MachineWakeReady {
		t.Fatalf("begin machine wake = (%v, %v), want ready", disposition, err)
	}
	candidate := fixture.discoveryCandidate(t, ctx, machine.machineID)
	if marked, err := fixture.store.Execution().MarkProviderRuntimeMismatch(ctx, candidate); err != nil || !marked {
		t.Fatalf("mark provider runtime mismatch = (%t, %v), want true/nil", marked, err)
	}
	fixture.backdateMismatch(t, ctx, machine.machineID)
	for _, due := range listDueProviderRuntimeCandidatesForTest(t, ctx, fixture.store, time.Millisecond) {
		require.NotEqual(t, machine.machineID, due.MachineID, "fresh wake appeared in due provider runtime mismatches")
	}
	_, err := fixture.pool.Exec(ctx, `
UPDATE machines
SET wake_attempt_expires_at = statement_timestamp() - interval '1 millisecond'
WHERE org_id = $1 AND id = $2
`, testOrgID, machine.machineID)
	require.NoError(t, err, "expire machine wake deadline")
	if disposition, err := fixture.store.Execution().BeginMachineWake(ctx, testOrgID, machine.machineID,
		fixture.machinePool.ID, time.Minute); err != nil || disposition != executionstore.MachineWakeUnresolved {
		t.Fatalf("repeat expired protected wake = (%v, %v), want unresolved", disposition, err)
	}
	candidate = fixture.dueCandidate(t, ctx, machine.machineID)
	straddled := candidate
	straddled.WakeAttemptExpired = false
	if _, claimed, err := fixture.store.Execution().ClaimProviderRuntimeMismatchDeletion(ctx,
		providerRuntimeClaimInput(straddled)); err != nil || claimed {
		t.Fatalf("pre-expiry observation claimed after wake expiry = (%t, %v), want false/nil", claimed, err)
	}
	claim, claimed, err := fixture.store.Execution().ClaimProviderRuntimeMismatchDeletion(ctx,
		providerRuntimeClaimInput(candidate))
	require.NoError(t, err, "claim deletion after wake expiry")
	require.True(t, claimed, "claim deletion after wake expiry")
	if claim.Machine.LifecycleState != executionstore.MachineLifecycleStateDeleting ||
		claim.Machine.LifecycleReasonCode != "provider_runtime_mismatch" {
		t.Fatalf("claimed machine = %+v, want deleting/provider_runtime_mismatch", claim.Machine)
	}
}

func TestProviderRuntimeTerminatedDeletionRespectsWakeEpoch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "terminated-wake", true)
	machine := fixture.insertInactiveMachine(t, ctx, "terminated-wake")
	stale := fixture.discoveryCandidate(t, ctx, machine.machineID)
	if disposition, err := fixture.store.Execution().BeginMachineWake(ctx, testOrgID, machine.machineID,
		fixture.machinePool.ID, time.Minute); err != nil || disposition != executionstore.MachineWakeReady {
		t.Fatalf("begin machine wake = (%v, %v), want ready", disposition, err)
	}
	if _, claimed, err := fixture.store.Execution().ClaimProviderRuntimeTerminatedDeletion(ctx,
		stale); err != nil || claimed {
		t.Fatalf("stale terminated claim = (%t, %v), want false/nil", claimed, err)
	}
	current := fixture.discoveryCandidate(t, ctx, machine.machineID)
	require.NotNil(t, current.WakeAttemptExpiresAt, "fresh wake candidate = %+v, want a future wake deadline", current)
	require.False(t, current.WakeAttemptExpired, "fresh wake candidate = %+v, want a future wake deadline", current)
	if _, claimed, err := fixture.store.Execution().ClaimProviderRuntimeTerminatedDeletion(ctx,
		current); err != nil || claimed {
		t.Fatalf("fresh-wake terminated claim = (%t, %v), want false/nil", claimed, err)
	}
	_, err := fixture.pool.Exec(ctx, `
UPDATE machines
SET wake_attempt_expires_at = statement_timestamp() - interval '1 millisecond'
WHERE org_id = $1 AND id = $2
`, testOrgID, machine.machineID)
	require.NoError(t, err, "expire wake attempt")
	current = fixture.discoveryCandidate(t, ctx, machine.machineID)
	require.True(t, current.WakeAttemptExpired, "expired wake candidate = %+v, want PostgreSQL-owned expiry", current)
	straddled := current
	straddled.WakeAttemptExpired = false
	if _, claimed, err := fixture.store.Execution().ClaimProviderRuntimeTerminatedDeletion(ctx,
		straddled); err != nil || claimed {
		t.Fatalf("pre-expiry observation claimed after wake expiry = (%t, %v), want false/nil", claimed, err)
	}
	claim, claimed, err := fixture.store.Execution().ClaimProviderRuntimeTerminatedDeletion(ctx, current)
	require.NoError(t, err, "expired-wake terminated claim")
	require.True(t, claimed, "expired-wake terminated claim")
	if claim.Machine.LifecycleState != executionstore.MachineLifecycleStateDeleting ||
		claim.Machine.LifecycleReasonCode != "provider_runtime_terminated" {
		t.Fatalf("terminated claim machine = %+v, want deleting/provider_runtime_terminated", claim.Machine)
	}
}

func TestProviderRuntimeTerminatedDeletionRespectsMismatchEpoch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "terminated-mismatch", true)

	t.Run("marker added", func(t *testing.T) {
		t.Parallel()
		machine := fixture.insertInactiveMachine(t, ctx, "marker-added")
		stale := fixture.discoveryCandidate(t, ctx, machine.machineID)
		if marked, err := fixture.store.Execution().MarkProviderRuntimeMismatch(ctx, stale); err != nil || !marked {
			t.Fatalf("mark provider runtime mismatch = (%t, %v), want true/nil", marked, err)
		}
		if _, claimed, err := fixture.store.Execution().ClaimProviderRuntimeTerminatedDeletion(ctx,
			stale); err != nil || claimed {
			t.Fatalf("pre-marker terminated claim = (%t, %v), want false/nil", claimed, err)
		}
	})

	t.Run("marker cleared", func(t *testing.T) {
		t.Parallel()
		machine := fixture.insertInactiveMachine(t, ctx, "marker-cleared")
		candidate := fixture.discoveryCandidate(t, ctx, machine.machineID)
		if marked, err := fixture.store.Execution().MarkProviderRuntimeMismatch(ctx, candidate); err != nil || !marked {
			t.Fatalf("mark provider runtime mismatch = (%t, %v), want true/nil", marked, err)
		}
		marked := fixture.discoveryCandidate(t, ctx, machine.machineID)
		result, err := fixture.store.Execution().ApplyProviderRuntimeInactiveObservation(ctx, marked)
		require.NoError(t, err, "clear provider runtime mismatch = (%+v", result)
		require.True(t, result.Applied, "clear provider runtime mismatch = (%+v", result)
		if _, claimed, err := fixture.store.Execution().ClaimProviderRuntimeTerminatedDeletion(ctx,
			marked); err != nil || claimed {
			t.Fatalf("pre-clear terminated claim = (%t, %v), want false/nil", claimed, err)
		}
	})

	t.Run("marker replaced", func(t *testing.T) {
		t.Parallel()
		machine := fixture.insertInactiveMachine(t, ctx, "marker-replaced")
		candidate := fixture.discoveryCandidate(t, ctx, machine.machineID)
		if marked, err := fixture.store.Execution().MarkProviderRuntimeMismatch(ctx, candidate); err != nil || !marked {
			t.Fatalf("mark provider runtime mismatch = (%t, %v), want true/nil", marked, err)
		}
		stale := fixture.discoveryCandidate(t, ctx, machine.machineID)
		require.NotNil(t, stale.ProviderRuntimeMismatchSince, "marked candidate has no mismatch epoch")
		_, err := fixture.pool.Exec(ctx, `
UPDATE machines
SET provider_runtime_mismatch_since = $3
WHERE org_id = $1 AND id = $2
`, testOrgID, machine.machineID, stale.ProviderRuntimeMismatchSince.Add(time.Second))
		require.NoError(t, err, "replace provider runtime mismatch epoch")
		if _, claimed, err := fixture.store.Execution().ClaimProviderRuntimeTerminatedDeletion(ctx,
			stale); err != nil || claimed {
			t.Fatalf("replaced-marker terminated claim = (%t, %v), want false/nil", claimed, err)
		}
	})
}

func TestEnablingRuntimeProtectionPreservesInflightWake(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "enable-during-wake", false)
	machine := fixture.insertInactiveMachine(t, ctx, "enable-during-wake")
	disposition, err := fixture.store.Execution().BeginMachineWake(ctx, testOrgID, machine.machineID,
		fixture.machinePool.ID, time.Minute)
	require.NoError(t, err, "begin unprotected machine wake")
	require.Equal(t, executionstore.MachineWakeReady, disposition, "begin unprotected machine wake")
	_, err = fixture.store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
		OrgID:                    testOrgID,
		ID:                       fixture.machinePool.ID,
		RuntimeProtectionEnabled: new(true),
	})
	require.NoError(t, err, "enable runtime protection during wake")
	disposition, err = fixture.store.Execution().BeginMachineWake(ctx, testOrgID, machine.machineID,
		fixture.machinePool.ID, time.Minute)
	require.NoError(t, err, "wake after enabling protection")
	require.Equal(t, executionstore.MachineWakePending, disposition, "wake after enabling protection")
}

func TestRuntimeProtectionUpdateAndPoolDeletionSerializePoolBeforeMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "update-delete-order", true)
	machine := fixture.insertInactiveMachine(t, ctx, "update-delete-order")

	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	_, err := dbsqlc.New(controlTx).LockMachineForLifecycle(ctx,
		dbsqlc.LockMachineForLifecycleParams{OrgID: testOrgID, ID: machine.machineID})
	require.NoError(t, err, "lock machine before runtime protection update")

	updateDone := integrationdb.RunAsyncError(func() error {
		_, updateErr := fixture.store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
			OrgID:                    testOrgID,
			ID:                       fixture.machinePool.ID,
			RuntimeProtectionEnabled: new(false),
		})
		return updateErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineForLifecycle", 1)

	deleteDone := integrationdb.RunAsyncError(func() error {
		_, deleteErr := fixture.store.Execution().IntegrationDeleteMachinePoolOnce(ctx, testOrgID,
			fixture.machinePool.ID)
		return deleteErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachinePoolForUpdate", 1)

	require.NoError(t, controlTx.Commit(ctx), "release runtime protection update control transaction")
	require.NoError(t, integrationdb.Await(t, updateDone, "runtime protection update"), "update runtime protection")
	require.NoError(t, integrationdb.Await(t, deleteDone, "machine pool deletion"),
		"delete machine pool after runtime protection update")

	machineRecord, err := fixture.store.Execution().GetMachine(ctx, testOrgID, machine.machineID)
	require.NoError(t, err, "load machine after pool deletion")
	require.Equal(t, executionstore.MachineLifecycleStateDeleting, machineRecord.LifecycleState,
		"machine lifecycle after serialized pool deletion")
}

func TestOrdinaryStaleBootstrapDeletionClearsProviderRuntimeMismatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "stale-bootstrap-marker", true)
	machineID := fixture.insertNeverConnectedMachine(t, ctx, "stale-bootstrap-marker")
	seedProviderRuntimeMismatchForTest(t, ctx, fixture.pool, machineID)
	_, err := fixture.pool.Exec(ctx, `
UPDATE machines
SET lifecycle_changed_at = statement_timestamp()
      - $1::bigint * interval '1 second',
    updated_at = statement_timestamp()
WHERE org_id = $2 AND id = $3
`, int64(executionstore.StaleMachineBootstrapAge/time.Second)+1, testOrgID, machineID)
	require.NoError(t, err, "age never-connected machine")
	machine, err := fixture.store.Execution().GetMachine(ctx, testOrgID, machineID)
	require.NoError(t, err, "get never-connected machine")
	claim, claimed, err := fixture.store.Execution().ClaimPoolMachineDeletion(ctx, executionstore.MachineDeletingInput{
		OrgID:                    testOrgID,
		MachineID:                machineID,
		LifecycleReasonCode:      "startup_or_daemon_bootstrap_failed",
		LifecycleReasonMessage:   "cleaning up machine because startup script or daemon bootstrap did not complete",
		ExpectedLifecycleVersion: machine.LifecycleVersion,
	})
	require.NoError(t, err, "claim stale-bootstrap deletion")
	require.True(t, claimed, "claim stale-bootstrap deletion")
	require.Equal(t, executionstore.MachineLifecycleState("deleting"), claim.Machine.LifecycleState,
		"claimed machine = %+v, want deleting", claim.Machine)
	assertProviderRuntimeMismatchClearedForTest(t, ctx, fixture.pool, machineID)
}

func TestProviderRuntimeInactivityGraceBlocksDueSelectionAndClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "fresh-inactivity", true)
	machine := fixture.insertInactiveMachine(t, ctx, "fresh-inactivity")

	candidate := fixture.discoveryCandidate(t, ctx, machine.machineID)
	if marked, err := fixture.store.Execution().MarkProviderRuntimeMismatch(ctx, candidate); err != nil || !marked {
		t.Fatalf("mark provider runtime mismatch = (%t, %v)", marked, err)
	}
	fixture.backdateMismatch(t, ctx, machine.machineID)
	_, err := fixture.pool.Exec(ctx, `
UPDATE machines
SET asleep_since = statement_timestamp(),
    updated_at = statement_timestamp()
WHERE org_id = $1 AND id = $2
`, testOrgID, machine.machineID)
	require.NoError(t, err, "start a fresh inactivity period")

	candidate = fixture.discoveryCandidate(t, ctx, machine.machineID)
	require.NotNil(t, candidate.ProviderRuntimeMismatchSince, "fresh-inactivity candidate = %+v, want retained old marker",
		candidate)
	grace := time.Minute
	due, err := fixture.store.Execution().ListDueProviderRuntimeMismatches(
		ctx,
		executionstore.ListDueProviderRuntimeMismatchesInput{
			ConfirmationGrace: time.Millisecond,
			InactivityGrace:   grace,
		},
	)
	require.NoError(t, err, "list due candidates with fresh inactivity")
	require.Len(t, due, 0, "fresh inactivity became due")
	if _, claimed, err := fixture.store.Execution().ClaimProviderRuntimeMismatchDeletion(
		ctx,
		executionstore.ClaimProviderRuntimeMismatchDeletionInput{
			Candidate:         candidate,
			ConfirmationGrace: time.Millisecond,
			InactivityGrace:   grace,
		},
	); err != nil || claimed {
		t.Fatalf("fresh-inactivity claim = (%t, %v), want false/nil", claimed, err)
	}
}

func TestProviderRuntimeConfirmationGraceBlocksDeletionClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "fresh-mismatch", true)
	machine := fixture.insertInactiveMachine(t, ctx, "fresh-mismatch")
	candidate := fixture.discoveryCandidate(t, ctx, machine.machineID)
	if marked, err := fixture.store.Execution().MarkProviderRuntimeMismatch(ctx, candidate); err != nil || !marked {
		t.Fatalf("mark provider runtime mismatch = (%t, %v)", marked, err)
	}
	candidate = fixture.discoveryCandidate(t, ctx, machine.machineID)
	if _, claimed, err := fixture.store.Execution().ClaimProviderRuntimeMismatchDeletion(
		ctx,
		executionstore.ClaimProviderRuntimeMismatchDeletionInput{
			Candidate:         candidate,
			ConfirmationGrace: time.Minute,
			InactivityGrace:   time.Millisecond,
		},
	); err != nil || claimed {
		t.Fatalf("fresh-mismatch claim = (%t, %v), want false/nil", claimed, err)
	}
}

func TestProviderRuntimeDeletionRejectsSupersededMismatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "superseded-mismatch", true)
	machine := fixture.insertInactiveMachine(t, ctx, "superseded-mismatch")
	stale := fixture.dueCandidate(t, ctx, machine.machineID)
	if result, err := fixture.store.Execution().ApplyProviderRuntimeInactiveObservation(ctx,
		stale); err != nil || !result.Applied {
		t.Fatalf("clear original mismatch = (%+v, %v)", result, err)
	}
	current := fixture.discoveryCandidate(t, ctx, machine.machineID)
	if marked, err := fixture.store.Execution().MarkProviderRuntimeMismatch(ctx, current); err != nil || !marked {
		t.Fatalf("mark replacement mismatch = (%t, %v)", marked, err)
	}
	if _, claimed, err := fixture.store.Execution().ClaimProviderRuntimeMismatchDeletion(ctx,
		providerRuntimeClaimInput(stale)); err != nil || claimed {
		t.Fatalf("superseded mismatch claim = (%t, %v), want false/nil", claimed, err)
	}
}

func TestProviderRuntimeClaimAndPoolDeletionSerializePoolBeforeMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "claim-delete-order", true)
	machine := fixture.insertInactiveMachine(t, ctx, "claim-delete-order")
	candidate := fixture.dueCandidate(t, ctx, machine.machineID)

	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	_, err := dbsqlc.New(controlTx).LockMachineForLifecycle(ctx,
		dbsqlc.LockMachineForLifecycleParams{OrgID: testOrgID, ID: machine.machineID})
	require.NoError(t, err, "lock machine before provider runtime claim")

	claimDone := integrationdb.RunAsync(func() (bool, error) {
		_, claimed, claimErr := fixture.store.Execution().ClaimProviderRuntimeMismatchDeletion(ctx,
			providerRuntimeClaimInput(candidate))
		return claimed, claimErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineForLifecycle", 1)

	deleteDone := integrationdb.RunAsyncError(func() error {
		_, deleteErr := fixture.store.Execution().IntegrationDeleteMachinePoolOnce(ctx, testOrgID,
			fixture.machinePool.ID)
		return deleteErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachinePoolForUpdate", 1)

	require.NoError(t, controlTx.Commit(ctx), "release provider runtime claim control transaction")
	claimResult := integrationdb.Await(t, claimDone, "provider runtime deletion claim")
	require.NoError(t, claimResult.Err, "provider runtime deletion claim")
	require.True(t, claimResult.Value, "provider runtime deletion claim")
	require.NoError(t, integrationdb.Await(t, deleteDone, "machine pool deletion"),
		"delete machine pool after provider runtime claim")
}

func TestProviderRuntimeMismatchDeletionClaimHandlesConcurrentChanges(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		wantClaimed bool
		mutate      func(context.Context, *testing.T, providerRuntimeStorageFixture, providerRuntimeMachine)
	}{
		{
			name:        "unrelated pool edit",
			wantClaimed: true,
			mutate: func(ctx context.Context, t *testing.T, fixture providerRuntimeStorageFixture, _ providerRuntimeMachine) {
				t.Helper()
				description := "changed while confirmation was in flight"
				_, err := fixture.store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
					OrgID:       testOrgID,
					ID:          fixture.machinePool.ID,
					Description: &description,
				})
				require.NoError(t, err, "update machine pool")
			},
		},
		{
			name: "daemon reconnect",
			mutate: func(
				ctx context.Context,
				t *testing.T,
				fixture providerRuntimeStorageFixture,
				machine providerRuntimeMachine,
			) {
				t.Helper()
				_, err := fixture.store.Execution().RegisterDaemonRuntimeWithReconciliation(
					ctx,
					executionstore.RegisterDaemonRuntimeInput{
						OrgID:            testOrgID,
						MachineID:        machine.machineID,
						DaemonTokenID:    machine.tokenID,
						DaemonInstanceID: uuid.New(),
						DaemonVersion:    "1.0.0",
						LeaseTimeout:     time.Minute,
					},
				)
				require.NoError(t, err, "reconnect daemon")
			},
		},
		{
			name: "new inactivity period",
			mutate: func(
				ctx context.Context,
				t *testing.T,
				fixture providerRuntimeStorageFixture,
				machine providerRuntimeMachine,
			) {
				t.Helper()
				_, err := fixture.pool.Exec(ctx, `
UPDATE machines
SET asleep_since = asleep_since + interval '1 second',
    updated_at = statement_timestamp()
WHERE org_id = $1 AND id = $2
`, testOrgID, machine.machineID)
				require.NoError(t, err, "start new inactivity period")
			},
		},
		{
			name: "credential rotation",
			mutate: func(ctx context.Context, t *testing.T, fixture providerRuntimeStorageFixture, _ providerRuntimeMachine) {
				t.Helper()
				_, _, err := fixture.store.Secrets().CreateSecretVersion(ctx, secretstore.CreateSecretVersionInput{
					OrgID:    testOrgID,
					SecretID: fixture.secretID,
					Material: secrets.GenericMaterial{Value: "rotated-provider-token"},
					Actor:    userPrincipal(fixture.adminID),
				})
				require.NoError(t, err, "rotate provider credential")
			},
		},
		{
			name: "provider configuration change",
			mutate: func(ctx context.Context, t *testing.T, fixture providerRuntimeStorageFixture, _ providerRuntimeMachine) {
				t.Helper()
				_, err := fixture.store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
					OrgID:          testOrgID,
					ID:             fixture.machinePool.ID,
					ProviderConfig: json.RawMessage(`{"scope":"changed"}`),
				})
				require.NoError(t, err, "update provider configuration")
			},
		},
		{
			name: "protection disabled",
			mutate: func(ctx context.Context, t *testing.T, fixture providerRuntimeStorageFixture, _ providerRuntimeMachine) {
				t.Helper()
				_, err := fixture.store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
					OrgID:                    testOrgID,
					ID:                       fixture.machinePool.ID,
					RuntimeProtectionEnabled: new(false),
				})
				require.NoError(t, err, "disable runtime protection")
			},
		},
		{
			name: "pool deleted",
			mutate: func(ctx context.Context, t *testing.T, fixture providerRuntimeStorageFixture, _ providerRuntimeMachine) {
				t.Helper()
				_, err := fixture.store.Execution().DeleteMachinePool(ctx, testOrgID, fixture.machinePool.ID)
				require.NoError(t, err, "delete machine pool")
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newProviderRuntimeStorageFixture(t, ctx, "claim-"+test.name, true)
			machine := fixture.insertInactiveMachine(t, ctx, "target")
			candidate := fixture.dueCandidate(t, ctx, machine.machineID)
			test.mutate(ctx, t, fixture, machine)

			if _, claimed, err := fixture.store.Execution().ClaimProviderRuntimeMismatchDeletion(ctx,
				providerRuntimeClaimInput(candidate)); err != nil || claimed != test.wantClaimed {
				t.Fatalf("provider runtime claim = (%t, %v), want claimed=%t", claimed, err, test.wantClaimed)
			}
		})
	}
}

func TestProviderRuntimeMismatchDeletionClaimIsSingleWriter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "claim-single-writer", true)
	machine := fixture.insertInactiveMachine(t, ctx, "target")
	candidate := fixture.dueCandidate(t, ctx, machine.machineID)

	type result struct {
		claimed bool
		err     error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			_, claimed, err := fixture.store.Execution().ClaimProviderRuntimeMismatchDeletion(context.Background(),
				providerRuntimeClaimInput(candidate))
			results <- result{claimed: claimed, err: err}
		}()
	}
	claimed := 0
	for range 2 {
		result := <-results
		require.NoError(t, result.err, "concurrent provider runtime claim")
		if result.claimed {
			claimed++
		}
	}
	require.Equal(t, 1, claimed, "successful concurrent claims")
	deleting, err := fixture.store.Execution().GetMachine(ctx, testOrgID, machine.machineID)
	require.NoError(t, err, "get claimed mismatch machine")
	_, err = fixture.pool.Exec(ctx, `
UPDATE machines
SET next_reconcile_after = statement_timestamp() - interval '1 second',
    updated_at = statement_timestamp()
WHERE org_id = $1 AND id = $2
`, testOrgID, machine.machineID)
	require.NoError(t, err, "expire mismatch deletion claim lease")
	if _, retried, err := fixture.store.Execution().ClaimPoolMachineDeletion(ctx, executionstore.MachineDeletingInput{
		OrgID:                    testOrgID,
		MachineID:                machine.machineID,
		ExpectedLifecycleVersion: deleting.LifecycleVersion,
	}); err != nil || !retried {
		t.Fatalf("recover abandoned mismatch deletion claim = (%t, %v)", retried, err)
	}
	_, err = fixture.store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
		OrgID:                    testOrgID,
		ID:                       fixture.machinePool.ID,
		RuntimeProtectionEnabled: new(false),
	})
	require.NoError(t, err, "disable protection after forced deletion claim")
	var mismatchSince *time.Time
	require.NoError(t, fixture.pool.QueryRow(ctx,
		`SELECT provider_runtime_mismatch_since FROM machines WHERE org_id = $1 AND id = $2`, testOrgID,
		machine.machineID).Scan(&mismatchSince), "load retained forced-deletion marker")
	require.NotNil(t, mismatchSince, "pool protection toggle erased the forced-deletion incident marker")
	require.Len(t, listDueProviderRuntimeCandidatesForTest(t, ctx, fixture.store, time.Millisecond), 0,
		"claimed deleting machine remained in due index query")
}

func TestMachineWakeDeadlineProtectsQueuedWork(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProviderRuntimeStorageFixture(t, ctx, "wake-deadline-work", true)
	machine := fixture.insertInactiveMachine(t, ctx, "wake-deadline-work")
	processFixture, processID, toolCallID := fixture.createQueuedProcess(t, ctx, machine, "wake-deadline-work")
	process, err := fixture.store.Execution().GetProcess(ctx, testProjectID, processFixture.AgentID, processID)
	require.NoError(t, err, "get queued process")
	if disposition, err := fixture.store.Execution().BeginMachineWake(ctx, testOrgID, machine.machineID,
		fixture.machinePool.ID, time.Minute); err != nil || disposition != executionstore.MachineWakeReady {
		t.Fatalf("begin machine wake = (%v, %v), want ready", disposition, err)
	}
	workQuery := dbsqlc.New(fixture.pool)
	queuedDuringWake, err := workQuery.ListExpirableQueuedProcessToolCallsForMachine(
		ctx,
		dbsqlc.ListExpirableQueuedProcessToolCallsForMachineParams{
			QueueTimeoutSeconds:            int32(executionstore.ProcessQueueTimeout / time.Second),
			OrgID:                          testOrgID,
			MachineID:                      machine.machineID,
			MachineUnreachableGraceSeconds: 0,
			LimitCount:                     1,
		},
	)
	require.NoError(t, err, "queued work listed during wake")
	require.Len(t, queuedDuringWake, 0, "queued work listed during wake")
	if failed, err := fixture.store.Execution().FailQueuedProcessAfterWakeFailure(ctx, process); err != nil || failed {
		t.Fatalf("direct expiry during wake = (%t, %v), want false/nil", failed, err)
	}
	if expired, err := fixture.store.Execution().ExpireProcessToolCallsForAllProjects(ctx,
		0); err != nil || expired != 0 {
		t.Fatalf("maintenance expiry during wake = (%d, %v), want 0/nil", expired, err)
	}
	_, err = fixture.pool.Exec(ctx, `
UPDATE machines
SET wake_attempt_expires_at = statement_timestamp() - interval '1 millisecond'
WHERE org_id = $1 AND id = $2
`, testOrgID, machine.machineID)
	require.NoError(t, err, "expire wake deadline")
	queuedAfterWake, err := workQuery.ListExpirableQueuedProcessToolCallsForMachine(
		ctx,
		dbsqlc.ListExpirableQueuedProcessToolCallsForMachineParams{
			QueueTimeoutSeconds:            int32(executionstore.ProcessQueueTimeout / time.Second),
			OrgID:                          testOrgID,
			MachineID:                      machine.machineID,
			MachineUnreachableGraceSeconds: 0,
			LimitCount:                     1,
		},
	)
	require.NoError(t, err, "queued work listed after wake")
	require.Len(t, queuedAfterWake, 1, "queued work listed after wake")
	if expired, err := fixture.store.Execution().ExpireProcessToolCallsForAllProjects(ctx,
		0); err != nil || expired != 1 {
		t.Fatalf("maintenance expiry after wake = (%d, %v), want 1/nil", expired, err)
	}
	process, err = fixture.store.Execution().GetProcess(ctx, testProjectID, processFixture.AgentID, processID)
	require.NoError(t, err, "get expired process")
	require.Equal(t, executionstore.ProcessStateFailed, process.State, "expired process")
	require.Equal(t, executionstore.ProcessToolReasonMachineUnreachable, process.StateReasonCode, "expired process")
	toolCall, err := fixture.store.Execution().GetToolCall(ctx, testProjectID, processFixture.AgentID, toolCallID)
	require.NoError(t, err, "get expired tool call")
	assertCompletedToolCallWithResult(t, fixture.store, processFixture.AgentID, toolCall,
		executionstore.ProcessToolReasonMachineUnreachable)
}

func TestRuntimeProtectionAndUnreachableExpiryConverge(t *testing.T) {
	t.Parallel()
	for _, runtimeProtectionFirst := range []bool{false, true} {
		name := "unreachable_first"
		if runtimeProtectionFirst {
			name = "runtime_protection_first"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newProviderRuntimeStorageFixture(t, ctx, "work-outcome-"+name, true)
			machine := fixture.insertInactiveMachine(t, ctx, "work-outcome-"+name)
			processFixture, processID, toolCallID := fixture.createQueuedProcess(t, ctx, machine, "work-outcome-"+name)
			candidate := fixture.dueCandidate(t, ctx, machine.machineID)

			claimRuntimeProtection := func() {
				t.Helper()
				claim, claimed, err := fixture.store.Execution().ClaimProviderRuntimeMismatchDeletion(ctx,
					providerRuntimeClaimInput(candidate))
				require.NoError(t, err, "claim provider runtime deletion")
				require.True(t, claimed, "claim provider runtime deletion")
				if claim.Machine.LifecycleState != executionstore.MachineLifecycleStateDeleting ||
					claim.Machine.LifecycleReasonCode != "provider_runtime_mismatch" {
					t.Fatalf("claimed machine = %+v, want deleting/provider_runtime_mismatch", claim.Machine)
				}
			}
			expireUnreachable := func(want int64) {
				t.Helper()
				expired, err := fixture.store.Execution().ExpireProcessToolCallsForAllProjects(ctx, 0)
				require.NoError(t, err, "expire machine-unreachable work")
				require.Equal(t, want, expired, "expire machine-unreachable work")
			}

			if runtimeProtectionFirst {
				claimRuntimeProtection()
				expireUnreachable(0)
			} else {
				expireUnreachable(1)
				claimRuntimeProtection()
			}

			process, err := fixture.store.Execution().GetProcess(ctx, testProjectID, processFixture.AgentID, processID)
			require.NoError(t, err, "get terminal process")
			require.Equal(t, executionstore.ProcessStateFailed, process.State, "terminal process")
			require.Equal(t, executionstore.ProcessToolReasonMachineUnreachable, process.StateReasonCode, "terminal process")
			toolCall, err := fixture.store.Execution().GetToolCall(ctx, testProjectID, processFixture.AgentID,
				toolCallID)
			require.NoError(t, err, "get terminal tool call")
			assertCompletedToolCallWithResult(t, fixture.store, processFixture.AgentID, toolCall,
				executionstore.ProcessToolReasonMachineUnreachable)
			var resultCount int
			require.NoError(t, fixture.pool.QueryRow(ctx,
				`SELECT count(*) FROM tool_call_results WHERE tool_call_id = $1`,
				toolCallID).Scan(&resultCount), "count terminal tool results")
			require.Equal(t, 1, resultCount, "terminal tool results")
		})
	}
}

type providerRuntimeStorageFixture struct {
	pool          *pgxpool.Pool
	store         *Store
	machinePool   executionstore.MachinePoolRecord
	secretID      uuid.UUID
	adminID       uuid.UUID
	providerToken string
}

type providerRuntimeMachine struct {
	machineID uuid.UUID
	tokenID   uuid.UUID
	runtimeID uuid.UUID
}

func newProviderRuntimeStorageFixture(
	t *testing.T,
	ctx context.Context,
	seed string,
	protected bool,
) providerRuntimeStorageFixture {
	t.Helper()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	admin := createSecretTestUser(t, ctx, store, "runtime protection "+seed, "admin")
	providerToken := "provider-token-" + uuid.NewString()
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "runtime-protection-" + uuid.NewString(),
		Material:  secrets.GenericMaterial{Value: providerToken},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create provider credential")
	machinePool := createProviderRuntimeMachinePoolForTest(t, ctx, store, secret.ID, seed, protected)
	return providerRuntimeStorageFixture{
		pool:          pool,
		store:         store,
		machinePool:   machinePool,
		secretID:      secret.ID,
		adminID:       admin.ID,
		providerToken: providerToken,
	}
}

func createProviderRuntimeMachinePoolForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	secretID uuid.UUID,
	seed string,
	protected bool,
) executionstore.MachinePoolRecord {
	t.Helper()
	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:                    testOrgID,
				Name:                     "Runtime protection " + seed,
				Provider:                 "test.provider",
				ProviderConfig:           json.RawMessage(`{"scope":"test"}`),
				ProviderAuthSecretID:     secretID,
				RuntimeProtectionEnabled: protected,
				MaxTotalMachines:         100,
			},
			storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             1,
				DefaultMachineMemoryMB:        1024,
				DefaultMachineEnv:             json.RawMessage(`{}`),
				DefaultMachineProviderOptions: json.RawMessage(`{}`),
			},
		),
	))
	require.NoError(t, err, "create runtime protection pool")
	return machinePool
}

func (f providerRuntimeStorageFixture) insertInactiveMachine(
	t *testing.T,
	ctx context.Context,
	seed string,
) providerRuntimeMachine {
	t.Helper()
	machineID := uuid.New()
	tokenID := uuid.New()
	runtimeID := uuid.New()
	daemonInstanceID := uuid.New()
	var inactiveSince time.Time
	require.NoError(t, f.pool.QueryRow(
		ctx,
		`SELECT statement_timestamp() - interval '10 minutes'`,
	).Scan(&inactiveSince), "read database-owned inactive timestamp")
	_, err := f.pool.Exec(ctx, `
INSERT INTO machines(
    id, org_id, machine_pool_id, source_kind, display_name, provider,
    lifecycle_state, lifecycle_changed_at, active_started_at, provider_resource_id,
    provider_provision_attempted_at, cpu, memory_mb, cwd, env, secret_env,
    provider_options, metadata, created_at, updated_at
) VALUES (
    $1, $2, $3, 'pool', $4, $5,
    'active', $6, $6, $7, $6, 1, 1024, '', '{}'::jsonb, '{}'::jsonb,
    '{}'::jsonb, '{}'::jsonb, $6, $6
)
`,
		machineID,
		testOrgID,
		f.machinePool.ID,
		"runtime-machine-"+seed,
		f.machinePool.Provider,
		inactiveSince.Add(-time.Minute),
		"runtime-resource-"+uuid.NewString(),
	)
	require.NoError(t, err, "insert runtime protection machine")
	_, err = f.pool.Exec(ctx, `
INSERT INTO machine_daemon_tokens(
    id, org_id, machine_id, name, token_hash, created_at
) VALUES ($1, $2, $3, 'runtime-protection', $4, $5)
`, tokenID, testOrgID, machineID, "runtime-token-"+uuid.NewString(), inactiveSince.Add(-time.Minute))
	require.NoError(t, err, "insert runtime protection daemon token")
	_, err = f.pool.Exec(ctx, `
INSERT INTO daemon_runtimes(
    id, org_id, machine_id, daemon_token_id, daemon_instance_id,
    daemon_version, state, state_reason_code, created_at, last_seen_at,
    lease_expires_at, ended_at, updated_at
) VALUES (
    $1, $2, $3, $4, $5, '1.0.0', 'ended', 'daemon_sleep',
    $6, $6, $7, $7, $7
)
`,
		runtimeID,
		testOrgID,
		machineID,
		tokenID,
		daemonInstanceID,
		inactiveSince.Add(-time.Minute),
		inactiveSince,
	)
	require.NoError(t, err, "insert inactive daemon runtime")
	_, err = f.pool.Exec(ctx, `
UPDATE machines
SET current_daemon_runtime_id = $1,
    asleep_since = $2,
    last_observed_at = $2,
    updated_at = $2
WHERE org_id = $3 AND id = $4
`, runtimeID, inactiveSince, testOrgID, machineID)
	require.NoError(t, err, "attach inactive daemon runtime")
	return providerRuntimeMachine{machineID: machineID, tokenID: tokenID, runtimeID: runtimeID}
}

func (f providerRuntimeStorageFixture) createQueuedProcess(
	t *testing.T,
	ctx context.Context,
	machine providerRuntimeMachine,
	seed string,
) (processDaemonFixture, uuid.UUID, uuid.UUID) {
	t.Helper()
	processFixture := f.createProcessFixture(t, ctx, machine, seed)
	toolCallID := createToolCallForProcessTest(t, ctx, processFixture, seed, "run_command")
	process, err := startProcessForTest(
		ctx,
		f.store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       processFixture.AgentID,
			ToolCallID:    toolCallID,
			RuntimeLockID: processFixture.Lock.ID,
		},
		executionstore.CreateProcessInput{
			ExecutionSpec:         processcmd.ForShell("sleep 3600", "sh", ""),
			AgentMachineBindingID: processFixture.BindingID,
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err, "start queued process")
	return processFixture, process.ID, toolCallID
}

func (f providerRuntimeStorageFixture) createProcessFixture(
	t *testing.T,
	ctx context.Context,
	machine providerRuntimeMachine,
	seed string,
) processDaemonFixture {
	t.Helper()
	poolGrant := mustGrantMachinePool(t, ctx, f.store, f.machinePool.ID, "runtime-protection-work-"+uuid.NewString())
	machineGrant, err := f.store.q.UpsertProjectMachineGrant(ctx, dbsqlc.UpsertProjectMachineGrantParams{
		OrgID:                     testOrgID,
		ProjectID:                 testProjectID,
		MachineID:                 machine.machineID,
		SourceKind:                string(executionstore.ProjectMachineGrantSourceKindPool),
		ProjectMachinePoolGrantID: &poolGrant.ID,
		Description:               poolGrant.Description,
		Metadata:                  json.RawMessage(`{}`),
	})
	require.NoError(t, err, "create generated machine grant")
	user := mustCreateProjectOperatorUser(t, ctx, f.store, "runtime-protection-"+uuid.NewString()+"@example.com",
		"Runtime Protection Tester")
	agentID := mustCreateAgent(t, ctx, f.store)
	binding, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		f.store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               agentID,
			ProjectMachineGrantID: machineGrant.ID,
			BindingKind:           executionstore.MachineBindingKindPool,
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err, "bind agent to pool machine")
	lock, err := f.store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agentID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire agent runtime lock")
	processFixture := processDaemonFixture{
		Store:     f.store,
		OrgID:     testOrgID,
		AgentID:   agentID,
		MachineID: machine.machineID,
		BindingID: binding.ID,
		TokenID:   machine.tokenID,
		UserID:    user.ID,
		Lock:      lock,
		GrantID:   machineGrant.ID,
		Now:       time.Now().UTC(),
	}
	return processFixture
}

func (f providerRuntimeStorageFixture) insertNeverConnectedMachine(
	t *testing.T,
	ctx context.Context,
	seed string,
) uuid.UUID {
	t.Helper()
	machineID := uuid.New()
	now := time.Now().UTC()
	_, err := f.pool.Exec(ctx, `
INSERT INTO machines(
    id, org_id, machine_pool_id, source_kind, display_name, provider,
    lifecycle_state, lifecycle_changed_at, active_started_at, provider_resource_id,
    provider_provision_attempted_at, cpu, memory_mb, cwd, env, secret_env,
    provider_options, metadata, created_at, updated_at
) VALUES (
    $1, $2, $3, 'pool', $4, $5,
    'active', $6, $6, $7, $6, 1, 1024, '', '{}'::jsonb, '{}'::jsonb,
    '{}'::jsonb, '{}'::jsonb, $6, $6
)
`,
		machineID,
		testOrgID,
		f.machinePool.ID,
		"never-connected-"+seed,
		f.machinePool.Provider,
		now,
		"never-connected-resource-"+uuid.NewString(),
	)
	require.NoError(t, err, "insert never-connected pool machine")
	return machineID
}

func (f providerRuntimeStorageFixture) insertInactiveBYOMachine(
	t *testing.T,
	ctx context.Context,
	seed string,
) uuid.UUID {
	t.Helper()
	machine, err := f.store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "provider runtime byo " + seed,
		IdempotencyKey: "provider-runtime-byo-" + seed,
	})
	require.NoError(t, err, "create BYO runtime exclusion machine")
	token, err := f.store.Execution().CreateBYOMachineDaemonToken(ctx, executionstore.CreateBYOMachineDaemonTokenInput{
		OrgID:     testOrgID,
		MachineID: machine.ID,
		Name:      "provider-runtime-byo",
	})
	require.NoError(t, err, "create BYO runtime exclusion token")
	runtime, err := f.store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            testOrgID,
		MachineID:        machine.ID,
		DaemonTokenID:    token.Record.ID,
		DaemonInstanceID: uuid.New(),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     time.Minute,
	})
	require.NoError(t, err, "register BYO runtime exclusion daemon")
	expireDaemonRuntimeLeaseForTest(t, ctx, f.store, testOrgID, machine.ID, runtime.ID)
	return machine.ID
}

func (f providerRuntimeStorageFixture) backdateMismatch(
	t *testing.T,
	ctx context.Context,
	machineID uuid.UUID,
) {
	t.Helper()
	tag, err := f.pool.Exec(ctx, `
UPDATE machines
SET provider_runtime_mismatch_since = statement_timestamp() - interval '5 minutes'
WHERE org_id = $1 AND id = $2 AND provider_runtime_mismatch_since IS NOT NULL
`, testOrgID, machineID)
	require.NoError(t, err, "backdate provider runtime mismatch")
	require.Equal(t, int64(1), tag.RowsAffected(), "backdate provider runtime mismatch rows")
}

func (f providerRuntimeStorageFixture) dueCandidate(
	t *testing.T,
	ctx context.Context,
	machineID uuid.UUID,
) executionstore.ProviderRuntimeCandidate {
	t.Helper()
	candidate := f.discoveryCandidate(t, ctx, machineID)
	if candidate.ProviderRuntimeMismatchSince == nil {
		if marked, err := f.store.Execution().MarkProviderRuntimeMismatch(ctx, candidate); err != nil || !marked {
			t.Fatalf("mark provider runtime mismatch = (%t, %v)", marked, err)
		}
		f.backdateMismatch(t, ctx, machineID)
	}
	for _, current := range listDueProviderRuntimeCandidatesForTest(t, ctx, f.store, time.Millisecond) {
		if current.MachineID == machineID {
			return current
		}
	}
	t.Fatalf("machine %s was not a due provider runtime candidate", machineID)
	return executionstore.ProviderRuntimeCandidate{}
}

func (f providerRuntimeStorageFixture) discoveryCandidate(
	t *testing.T,
	ctx context.Context,
	machineID uuid.UUID,
) executionstore.ProviderRuntimeCandidate {
	t.Helper()
	candidates, err := f.store.Execution().ListProviderRuntimeDiscoveryCandidates(ctx,
		executionstore.ListProviderRuntimeCandidatesInput{})
	require.NoError(t, err, "list provider runtime discovery candidate")
	var candidate executionstore.ProviderRuntimeCandidate
	for _, current := range candidates {
		if current.MachineID == machineID {
			candidate = current
			break
		}
	}
	require.NotEqual(t, uuid.Nil, candidate.MachineID, "machine %s was not a provider runtime discovery candidate",
		machineID)
	return candidate
}

func listDueProviderRuntimeCandidatesForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	grace time.Duration,
) []executionstore.ProviderRuntimeCandidate {
	t.Helper()
	candidates, err := store.Execution().ListDueProviderRuntimeMismatches(ctx,
		executionstore.ListDueProviderRuntimeMismatchesInput{ConfirmationGrace: grace, InactivityGrace: grace})
	require.NoError(t, err, "list due provider runtime mismatches")
	return candidates
}

func providerRuntimeClaimInput(
	candidate executionstore.ProviderRuntimeCandidate,
) executionstore.ClaimProviderRuntimeMismatchDeletionInput {
	return executionstore.ClaimProviderRuntimeMismatchDeletionInput{
		Candidate:         candidate,
		ConfirmationGrace: time.Millisecond,
		InactivityGrace:   time.Millisecond,
	}
}

func seedProviderRuntimeMismatchForTest(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	machineIDs ...uuid.UUID,
) {
	t.Helper()
	for _, machineID := range machineIDs {
		tag, err := pool.Exec(ctx, `
UPDATE machines
SET provider_runtime_mismatch_since = statement_timestamp(),
    updated_at = statement_timestamp()
WHERE org_id = $1 AND id = $2
`, testOrgID, machineID)
		require.NoError(t, err, "seed provider runtime mismatch for %s", machineID)
		require.Equal(t, int64(1), tag.RowsAffected(), "seed provider runtime mismatch rows for %s", machineID)
	}
}

func assertProviderRuntimeMismatchClearedForTest(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	machineIDs ...uuid.UUID,
) {
	t.Helper()
	for _, machineID := range machineIDs {
		var mismatchSince *time.Time
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT provider_runtime_mismatch_since FROM machines WHERE org_id = $1 AND id = $2`, testOrgID,
			machineID).Scan(&mismatchSince), "load provider runtime mismatch for %s", machineID)
		if mismatchSince != nil {
			t.Fatalf("provider runtime mismatch for %s was not cleared: %s", machineID, *mismatchSince)
		}
	}
}
