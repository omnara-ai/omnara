//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

type runtimeLockLeaseFixture struct {
	Pool    *pgxpool.Pool
	Store   *Store
	AgentID uuid.UUID
}

type postCommitPublisherFunc func()

func (publish postCommitPublisherFunc) PublishPostCommit(context.Context, notifications.PostCommitIntent) {
	publish()
}

func newRuntimeLockLeaseFixture(t *testing.T, ctx context.Context) runtimeLockLeaseFixture {
	t.Helper()
	pool, store := newSeededIntegrationStore(t, ctx)
	configID := mustCreateAgentConfig(t, ctx, store, testProjectID)
	agent, err := store.Execution().CreateAgentFixture(ctx,
		executionstore.AgentFixtureInput{ProjectID: testProjectID, CurrentConfigID: configID})
	require.NoError(t, err, "create runtime-lock lease agent")
	return runtimeLockLeaseFixture{Pool: pool, Store: store, AgentID: agent.ID}
}

func (f runtimeLockLeaseFixture) acquire(
	t *testing.T,
	ctx context.Context,
	workerProcessID uuid.UUID,
	leaseDuration time.Duration,
) executionstore.AgentRuntimeLockRecord {
	t.Helper()
	return f.acquireForAgent(t, ctx, f.AgentID, workerProcessID, leaseDuration)
}

func (f runtimeLockLeaseFixture) acquireForAgent(
	t *testing.T,
	ctx context.Context,
	agentID, workerProcessID uuid.UUID,
	leaseDuration time.Duration,
) executionstore.AgentRuntimeLockRecord {
	t.Helper()
	lock, err := f.Store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agentID, workerProcessID,
		leaseDuration)
	require.NoError(t, err, "acquire agent runtime lock")
	return lock
}

func TestAgentRuntimeLockAcquisitionStoresDatabaseOwnedLease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newRuntimeLockLeaseFixture(t, ctx)
	leaseDuration := 37 * time.Second

	var databaseBefore time.Time
	require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&databaseBefore),
		"read database time before acquisition")
	lock := fixture.acquire(t, ctx, testWorkerProcessID, leaseDuration)
	var databaseAfter time.Time
	require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&databaseAfter),
		"read database time after acquisition")

	require.True(t, lock.StartedAt.Equal(lock.RenewedAt), "acquisition timestamps differ: started=%s renewed=%s",
		lock.StartedAt, lock.RenewedAt)
	require.False(t, lock.StartedAt.Before(databaseBefore), "acquisition timestamp %s outside database window [%s, %s]",
		lock.StartedAt, databaseBefore, databaseAfter)
	require.False(t, lock.StartedAt.After(databaseAfter), "acquisition timestamp %s outside database window [%s, %s]",
		lock.StartedAt, databaseBefore, databaseAfter)
	require.Equal(t, leaseDuration, lock.LeaseExpiresAt.Sub(lock.RenewedAt), "stored lease duration")
	require.Equal(t, testWorkerProcessID, lock.WorkerProcessID, "worker process id")
}

func TestAgentRuntimeLockMutationsRejectWrongProject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newRuntimeLockLeaseFixture(t, ctx)
	wrongProjectID := seedAdditionalProjectForTest(t, ctx, fixture.Pool, "runtime_lock_wrong_scope")
	lock := fixture.acquire(t, ctx, testWorkerProcessID, time.Minute)

	if _, err := fixture.Store.Execution().RenewAgentRuntimeLock(ctx, wrongProjectID, fixture.AgentID, lock.ID,
		time.Minute); !errors.Is(err, storeerr.ErrRuntimeLockInactive) {
		t.Fatalf("wrong-project renewal error = %v, want runtime lock inactive", err)
	}
	_,
		err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{ProjectID: wrongProjectID,
		AgentID: fixture.AgentID})
	require.Error(t, err, "wrong-project cancellation succeeded")
	require.Error(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, wrongProjectID, fixture.AgentID,
		lock.ID), "wrong-project release unexpectedly succeeded")

	var cancelRequested bool
	require.NoError(t, fixture.Pool.QueryRow(ctx,
		`SELECT cancel_requested_at IS NOT NULL FROM agent_runtime_locks WHERE id = $1`,
		lock.ID).Scan(&cancelRequested), "load runtime lock after wrong-project mutations")
	require.False(t, cancelRequested, "wrong-project mutation requested runtime cancellation")
	_, err = fixture.Store.Execution().RenewAgentRuntimeLock(ctx, testProjectID, fixture.AgentID, lock.ID, time.Minute)
	require.NoError(t, err, "correct-project renewal after rejected mutations")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		lock.ID), "correct-project release after rejected mutations")
}

func TestAgentRuntimeLockReaperReconcilesIdleAgentWithoutWakeup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newRuntimeLockLeaseFixture(t, ctx)
	lock := fixture.acquire(t, ctx, testWorkerProcessID, time.Minute)
	expireAgentRuntimeLockForTest(t, ctx, fixture.Store, lock.ID)
	require.NoError(t, fixture.Store.Execution().DeleteAgentWakeup(ctx, testProjectID, fixture.AgentID),
		"clear agent wakeup before reap")

	reaped, err := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
	require.NoError(t, err, "reap expired runtime lock")
	require.Equal(t, int64(1), reaped, "reaped runtime locks")
	var wakeupCount int
	require.NoError(t, fixture.Pool.QueryRow(
		ctx,
		`SELECT count(*)
FROM agent_wakeups wake
JOIN agents agent ON agent.id = wake.agent_id
WHERE agent.project_id = $1 AND wake.agent_id = $2`,
		testProjectID,
		fixture.AgentID,
	).Scan(&wakeupCount), "count wakeups after runtime-lock reap")
	require.Equal(t, 0, wakeupCount, "wakeups after idle runtime-lock reap")
}

func TestAgentRuntimeLockReaperContinuesAfterCandidateFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newRuntimeLockLeaseFixture(t, ctx)
	failedLock := fixture.acquire(t, ctx, testWorkerProcessID, time.Minute)
	laterAgentID := mustCreateAgent(t, ctx, fixture.Store)
	laterLock := fixture.acquireForAgent(t, ctx, laterAgentID, testID("runtime_lock_reap_later_worker"), time.Minute)
	for _, agentID := range []uuid.UUID{fixture.AgentID, laterAgentID} {
		require.NoError(t, fixture.Store.Execution().DeleteAgentWakeup(ctx, testProjectID, agentID),
			"clear agent wakeup before reap")
	}
	_, err := fixture.Pool.Exec(
		ctx,
		`UPDATE agent_runtime_locks
SET started_at = statement_timestamp() - interval '4 minutes',
    renewed_at = statement_timestamp() - interval '3 minutes',
    lease_expires_at = statement_timestamp() - CASE
      WHEN id = $1 THEN interval '2 minutes'
      ELSE interval '1 minute'
    END
WHERE id IN ($1, $2)`,
		failedLock.ID,
		laterLock.ID,
	)
	require.NoError(t, err, "expire runtime locks in deterministic order")
	_, err = fixture.Pool.Exec(ctx, `
CREATE TABLE runtime_lock_reap_test_commit_failures (agent_id uuid PRIMARY KEY);
CREATE FUNCTION fail_runtime_lock_reap_commit()
RETURNS trigger
LANGUAGE plpgsql
AS $function$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM runtime_lock_reap_test_commit_failures failure
        WHERE failure.agent_id = OLD.agent_id
    ) THEN
        RAISE EXCEPTION 'injected runtime lock reap commit failure';
    END IF;
    RETURN OLD;
END
$function$;
CREATE CONSTRAINT TRIGGER runtime_lock_reap_commit_failure
AFTER DELETE ON agent_runtime_locks
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION fail_runtime_lock_reap_commit();
`)
	require.NoError(t, err, "install runtime-lock reap commit failure")
	_, err = fixture.Pool.Exec(ctx, `INSERT INTO runtime_lock_reap_test_commit_failures(agent_id) VALUES ($1)`,
		fixture.AgentID)
	require.NoError(t, err, "seed runtime-lock reap commit failure")

	reapCtx, cancelReap := context.WithCancel(ctx)
	defer cancelReap()
	fixture.Store = newIntegrationStore(fixture.Pool,
		storage.WithPostCommitPublisher(postCommitPublisherFunc(cancelReap)))
	reaped, reapErr := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(reapCtx, 100)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, reapErr, &pgErr, "runtime-lock reap error")
	require.Equal(t, "injected runtime lock reap commit failure", pgErr.Message, "runtime-lock reap error")
	require.NotErrorIs(t, reapErr, context.Canceled, "runtime-lock reap error includes shutdown cancellation: %v", reapErr)
	require.Equal(t, int64(1), reaped, "reaped runtime locks")
	var failedExists, laterExists bool
	require.NoError(t, fixture.Pool.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM agent_runtime_locks WHERE id = $1),
                EXISTS (SELECT 1 FROM agent_runtime_locks WHERE id = $2)`,
		failedLock.ID,
		laterLock.ID,
	).Scan(&failedExists, &laterExists), "load runtime locks after isolated failure")
	require.True(t, failedExists, "runtime locks after isolated failure")
	require.False(t, laterExists, "runtime locks after isolated failure")
}

func TestAgentRuntimeLockReaperUsesStoredDeadline(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newRuntimeLockLeaseFixture(t, ctx)
	lock := fixture.acquire(t, ctx, testWorkerProcessID, executionpolicy.MaximumLeaseDuration)

	reaped, err := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
	require.NoError(t, err, "reap before stored deadline")
	require.Equal(t, int64(0), reaped, "reaped")
	require.NoError(t, fixture.Store.Execution().EnsureRuntimeLockActive(ctx, testProjectID, fixture.AgentID,
		lock.ID), "runtime lock inactive before stored deadline")

	expireAgentRuntimeLockForTest(t, ctx, fixture.Store, lock.ID)
	reaped, err = fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
	require.NoError(t, err, "reap after stored deadline")
	require.Equal(t, int64(1), reaped, "reaped")
	require.ErrorIs(t, fixture.Store.Execution().EnsureRuntimeLockActive(ctx, testProjectID, fixture.AgentID,
		lock.ID), storeerr.ErrRuntimeLockInactive, "old runtime lock active after reap")
}

func TestAgentRuntimeLockRenewalBudgetIncludesRuntimeLockWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newRuntimeLockLeaseFixture(t, ctx)
	leaseDuration := 47 * time.Second
	lock := fixture.acquire(t, ctx, testWorkerProcessID, leaseDuration)
	lockTx, err := fixture.Pool.Begin(ctx)
	require.NoError(t, err, "begin runtime lock holder")
	defer func() { _ = lockTx.Rollback(ctx) }()
	_, err = lockTx.Exec(ctx, `SELECT id FROM agent_runtime_locks WHERE id = $1 FOR UPDATE`, lock.ID)
	require.NoError(t, err, "lock runtime row")

	type renewalResult struct {
		renewal executionstore.AgentRuntimeLockRenewal
		err     error
	}
	renewed := make(chan renewalResult, 1)
	go func() {
		renewedLock, renewErr := fixture.Store.Execution().RenewAgentRuntimeLock(context.Background(), testProjectID,
			fixture.AgentID, lock.ID, leaseDuration)
		renewed <- renewalResult{renewal: renewedLock, err: renewErr}
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.Pool, "RenewExecutionRuntime", 1)
	var releasedAfter time.Time
	require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&releasedAfter),
		"read database time before runtime unlock")
	unlockStartedAt := time.Now()
	require.NoError(t, lockTx.Commit(ctx), "release runtime row")

	result := <-renewed
	if result.err != nil {
		t.Fatalf("renew after runtime unlock: %v", result.err)
	}
	if !result.renewal.LocalLeaseBudgetStartedAt.Before(unlockStartedAt) {
		t.Fatalf(
			"local lease budget did not include the row-lock wait: started=%s marker=%s",
			result.renewal.LocalLeaseBudgetStartedAt,
			unlockStartedAt,
		)
	}
	renewedLock := result.renewal.RuntimeLock
	if renewedLock.RenewedAt.After(releasedAfter) {
		t.Fatalf(
			"renewal did not use statement start time: renewed=%s marker=%s",
			renewedLock.RenewedAt,
			releasedAfter,
		)
	}
	if got := renewedLock.LeaseExpiresAt.Sub(renewedLock.RenewedAt); got != leaseDuration {
		t.Fatalf("renewed lease duration = %s, want full %s", got, leaseDuration)
	}
}

func TestAgentRuntimeLockReaperSkipsContendedAgent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newRuntimeLockLeaseFixture(t, ctx)
	lock := fixture.acquire(t, ctx, testWorkerProcessID, time.Minute)
	expireAgentRuntimeLockForTest(t, ctx, fixture.Store, lock.ID)

	agentTx, err := fixture.Pool.Begin(ctx)
	require.NoError(t, err, "begin agent lock holder")
	defer func() { _ = agentTx.Rollback(ctx) }()
	_, err = agentTx.Exec(ctx, `SELECT id FROM agents WHERE project_id = $1 AND id = $2 FOR UPDATE`, testProjectID,
		fixture.AgentID)
	require.NoError(t, err, "lock agent row")

	reapCtx, cancelReap := context.WithTimeout(ctx, 2*time.Second)
	reaped, err := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(reapCtx, 100)
	cancelReap()
	require.NoError(t, err, "reap with contended agent")
	require.Equal(t, int64(0), reaped, "reaped")
	var lockExists bool
	require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_runtime_locks WHERE id = $1)`,
		lock.ID).Scan(&lockExists), "check contended runtime lock")
	require.True(t, lockExists, "contended runtime lock disappeared")
	require.NoError(t, agentTx.Commit(ctx), "release agent row")

	reaped, err = fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
	require.NoError(t, err, "reap after agent contention cleared")
	require.Equal(t, int64(1), reaped, "reaped")
}

func TestAgentRuntimeLockReaperSkipsContendedRuntimeAndContinues(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newRuntimeLockLeaseFixture(t, ctx)
	firstLock := fixture.acquire(t, ctx, testWorkerProcessID, time.Minute)
	secondAgentID := mustCreateAgent(t, ctx, fixture.Store)
	secondLock := fixture.acquireForAgent(t, ctx, secondAgentID, testID("runtime_lock_reap_second_worker"), time.Minute)
	_, err := fixture.Pool.Exec(
		ctx,
		`UPDATE agent_runtime_locks
SET started_at = statement_timestamp() - interval '4 minutes',
    renewed_at = statement_timestamp() - interval '3 minutes',
    lease_expires_at = statement_timestamp() - CASE
      WHEN id = $1 THEN interval '2 minutes'
      ELSE interval '1 minute'
    END
WHERE id IN ($1, $2)`,
		firstLock.ID,
		secondLock.ID,
	)
	require.NoError(t, err, "expire runtime locks in deterministic order")

	runtimeTx, err := fixture.Pool.Begin(ctx)
	require.NoError(t, err, "begin runtime-lock holder")
	defer func() { _ = runtimeTx.Rollback(ctx) }()
	_, err = runtimeTx.Exec(ctx, `SELECT id FROM agent_runtime_locks WHERE id = $1 FOR UPDATE`, firstLock.ID)
	require.NoError(t, err, "lock first runtime row")

	reapCtx, cancelReap := context.WithTimeout(ctx, 2*time.Second)
	reaped, err := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(reapCtx, 100)
	cancelReap()
	require.NoError(t, err, "reap with contended runtime")
	require.Equal(t, int64(1), reaped, "reaped")
	var firstExists, secondExists bool
	require.NoError(t, fixture.Pool.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM agent_runtime_locks WHERE id = $1),
                EXISTS (SELECT 1 FROM agent_runtime_locks WHERE id = $2)`,
		firstLock.ID,
		secondLock.ID,
	).Scan(&firstExists, &secondExists), "load runtime locks after contended reap")
	require.True(t, firstExists, "runtime locks after contended reap")
	require.False(t, secondExists, "runtime locks after contended reap")
	require.NoError(t, runtimeTx.Commit(ctx), "release first runtime row")
	reaped, err = fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
	require.NoError(t, err, "reap after runtime contention cleared")
	require.Equal(t, int64(1), reaped, "reaped")
}

func TestAgentRuntimeLockRenewalWinningReaperRacePreservesLease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newRuntimeLockLeaseFixture(t, ctx)
	lock := fixture.acquire(t, ctx, testWorkerProcessID, time.Minute)
	expireAgentRuntimeLockForTest(t, ctx, fixture.Store, lock.ID)

	renewalTx, err := fixture.Store.Execution().IntegrationBeginUnit(ctx)
	require.NoError(t, err, "begin renewal transaction")
	defer func() { _ = renewalTx.Rollback(ctx) }()
	renewal, err := executionstore.IntegrationRenewAgentRuntimeLockTx(ctx, renewalTx, testProjectID, fixture.AgentID,
		lock.ID, time.Minute)
	require.NoError(t, err, "renew runtime lock in transaction")
	require.True(t, renewal.RuntimeLock.LeaseExpiresAt.After(renewal.RuntimeLock.RenewedAt),
		"renewal stored invalid lease: %+v", renewal)

	reapCtx, cancelReap := context.WithTimeout(ctx, 2*time.Second)
	reaped, reapErr := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(reapCtx, 100)
	cancelReap()
	require.NoError(t, reapErr, "reaper while renewal owns runtime row")
	require.Equal(t, int64(0), reaped, "reaper deleted")
	require.NoError(t, renewalTx.Commit(ctx, "renewal race"), "commit winning renewal")
	require.NoError(t, fixture.Store.Execution().EnsureRuntimeLockActive(ctx, testProjectID, fixture.AgentID,
		lock.ID), "renewal-winning runtime lock was deleted")
}

func TestAgentRuntimeLockReaperWinningRaceFencesOldWorker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newRuntimeLockLeaseFixture(t, ctx)
	oldWorkerID := testID("runtime_lock_reaper_old_worker")
	lock := fixture.acquire(t, ctx, oldWorkerID, time.Minute)
	expireAgentRuntimeLockForTest(t, ctx, fixture.Store, lock.ID)
	require.ErrorIs(t, fixture.Store.Execution().EnsureRuntimeLockActive(ctx, testProjectID, fixture.AgentID,
		lock.ID), storeerr.ErrRuntimeLockInactive, "expired runtime lock active before reap")
	oldOwnedWrite := toolCallFixtureInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		SourceEventID:      testID("runtime_lock_reaper_old_source_event"),
		ModelCallContextID: testID("runtime_lock_reaper_old_model_context"),
		RuntimeLockID:      lock.ID,
		ProviderCallID:     "runtime-lock-reaper-old-worker",
		Name:               "read_process",
		Input:              json.RawMessage(`{}`),
	}
	if _, err := insertToolCallForTest(ctx, fixture.Store,
		oldOwnedWrite); !errors.Is(err, storeerr.ErrRuntimeLockInactive) {
		t.Fatalf("expired runtime-lock write before reap = %v, want inactive runtime lock", err)
	}

	reapTx, err := fixture.Store.Execution().IntegrationBeginUnit(ctx)
	require.NoError(t, err, "begin reaper transaction")
	defer func() { _ = reapTx.Rollback(ctx) }()
	reaped, err := executionstore.IntegrationReapExpiredAgentRuntimeLockTx(ctx, reapTx, testProjectID, fixture.AgentID,
		lock.ID)
	require.NoError(t, err, "reap expired runtime lock in transaction")
	require.True(t, reaped, "expired runtime lock was not reaped")

	renewalDone := make(chan error, 1)
	go func() {
		_, renewalErr := fixture.Store.Execution().RenewAgentRuntimeLock(context.Background(), testProjectID,
			fixture.AgentID, lock.ID, time.Minute)
		renewalDone <- renewalErr
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.Pool, "RenewExecutionRuntime", 1)
	if err := reapTx.Commit(ctx, "commit winning reaper"); err != nil {
		t.Fatalf("commit winning reaper: %v", err)
	}
	if err := <-renewalDone; !errors.Is(err, storeerr.ErrRuntimeLockInactive) {
		t.Fatalf("old worker renewal after reap = %v, want inactive runtime lock", err)
	}

	replacementWorkerID := testID("runtime_lock_reaper_replacement_worker")
	replacement := fixture.acquire(t, ctx, replacementWorkerID, time.Minute)
	require.NotEqual(t, lock.ID, replacement.ID, "replacement reused old runtime-lock ID: old=%+v replacement=%+v", lock,
		replacement)
	require.Equal(t, replacementWorkerID, replacement.WorkerProcessID, "replacement routing id")
	_, err = insertToolCallForTest(ctx, fixture.Store, oldOwnedWrite)
	require.ErrorIs(t, err, storeerr.ErrRuntimeLockInactive, "old worker tool-call write after replacement")
}

func TestConcurrentRuntimeLockReapersApplyRecoveryOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newRuntimeLockLeaseFixture(t, ctx)
	lock := fixture.acquire(t, ctx, testWorkerProcessID, time.Minute)
	expireAgentRuntimeLockForTest(t, ctx, fixture.Store, lock.ID)
	require.NoError(t, fixture.Store.Execution().DeleteAgentWakeup(ctx, testProjectID, fixture.AgentID),
		"clear agent wakeup before reap")

	reapTx, err := fixture.Store.Execution().IntegrationBeginUnit(ctx)
	require.NoError(t, err, "begin winning reaper")
	defer func() { _ = reapTx.Rollback(ctx) }()
	won, err := executionstore.IntegrationReapExpiredAgentRuntimeLockTx(ctx, reapTx, testProjectID, fixture.AgentID,
		lock.ID)
	require.NoError(t, err, "reap expired runtime in winning transaction")
	require.True(t, won, "winning reaper did not apply recovery")

	reapCtx, cancelReap := context.WithTimeout(ctx, 2*time.Second)
	contending, contendErr := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(reapCtx, 100)
	cancelReap()
	require.NoError(t, contendErr, "contending reaper count")
	require.Equal(t, int64(0), contending, "contending reaper count")
	require.NoError(t, reapTx.Commit(ctx, "commit winning reaper"), "commit winning reaper")
	var runtimeExists bool
	require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_runtime_locks WHERE id = $1)`,
		lock.ID).Scan(&runtimeExists), "load runtime after concurrent reapers")
	require.False(t, runtimeExists, "winning reaper did not delete runtime lock")
}

func TestRuntimeRenewalAutocommitAndKnownRootRelease(t *testing.T) {
	ctx := t.Context()
	fixture := newRuntimeLockLeaseFixture(t, ctx)
	lock := fixture.acquire(t, ctx, testWorkerProcessID, time.Minute)
	_, err := fixture.Pool.Exec(ctx,
		`UPDATE agent_runtime_locks SET cancel_requested_at=statement_timestamp() WHERE id=$1`, lock.ID)
	require.NoError(t, err)
	var scopes atomic.Int64
	trace := &integrationdb.QueryTrace{OnQuery: func(sql string) {
		if strings.Contains(sql, "name: LoadExecutionScope ") {
			scopes.Add(1)
		}
	}}
	config := fixture.Pool.Config()
	config.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	defer pool.Close()
	counted := storage.NewStore(pool)
	before := time.Now()
	renewal, err := counted.Execution().RenewAgentRuntimeLock(ctx, testProjectID, fixture.AgentID, lock.ID, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, renewal.RuntimeLock.CancelRequestedAt)
	require.False(t, renewal.LocalLeaseBudgetStartedAt.Before(before))
	require.EqualValues(t, 1, trace.Statements.Load())
	require.EqualValues(t, 1, trace.RoundTrips.Load())
	require.Zero(t, trace.Begins.Load())
	require.Zero(t, trace.Commits.Load())
	require.NoError(t, counted.Execution().ReleaseAgentRuntimeLockForStep(ctx, testProjectID,
		fixture.AgentID, fixture.AgentID, lock.ID))
	require.Zero(t, scopes.Load())
}
