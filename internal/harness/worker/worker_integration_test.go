//go:build integration

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/harness/kernel"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/integrationredis"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/omnara-ai/omnara/internal/webaccess"
	"github.com/stretchr/testify/require"
)

var (
	workerTestOrgID     = workerTestID("org_test")
	workerTestProjectID = workerTestID("project_test")
	workerTestUserID    = workerTestID("user_test")
)

func workerTestID(seed string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("omnara-worker-integration:"+seed))
}

func workerTestUserPrincipal(userID uuid.UUID) identitystore.PrincipalRecord {
	return identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: userID}
}

func workerTestActorParams(t *testing.T) *executionstore.ActorParams {
	t.Helper()
	params, err := executionstore.OmnaraActorParams(workerTestOrgID, workerTestUserPrincipal(workerTestUserID))
	require.NoError(t, err, "omnara actor params")
	return params
}

func workerTestKeyWrapper(t *testing.T) secrets.KeyWrapper {
	t.Helper()
	wrapper, err := secrets.NewLocalKeyWrapper("worker-test-key",
		map[string][]byte{"worker-test-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "create worker test key wrapper")
	return wrapper
}

func workerControlBus(t *testing.T) (*notifications.RedisBus, *notifications.RoutedPublisher) {
	t.Helper()
	redisClient := integrationredis.OpenClient(t)
	bus, err := notifications.NewRedisBus(redisClient, nil)
	require.NoError(t, err, "create worker control bus")
	presence, err := notifications.NewRedisPresenceStore(redisClient)
	require.NoError(t, err, "create presence store")
	publisher, err := notifications.NewRoutedPublisher(
		notifications.RoutedPublisherPorts{
			DaemonWakeups:       bus,
			AgentEventWakeups:   bus,
			ToolCallUpdates:     bus,
			WorkerControls:      bus,
			EventWebhookWakeups: bus,
		},
		presence,
		nil,
		nil,
	)
	require.NoError(t, err, "create routed publisher")
	t.Cleanup(publisher.Close)
	return bus, publisher
}

type captureTurnExecutor struct {
	modelWorkOnlyExecutor
	started chan kernel.ModelWorkExecution
	block   bool
	done    chan error
}

type cancelOnceTurnExecutor struct {
	modelWorkOnlyExecutor
	started chan kernel.ModelWorkExecution
	calls   int
}

type completedTurnExecution struct {
	execution kernel.ModelWorkExecution
	err       error
}

type concurrentTurnExecutor struct {
	modelWorkOnlyExecutor
	started   chan kernel.ModelWorkExecution
	completed chan completedTurnExecution
}

func newCaptureTurnExecutor(block bool) *captureTurnExecutor {
	return &captureTurnExecutor{started: make(chan kernel.ModelWorkExecution, 1), block: block, done: make(chan error, 1)}
}

func newConcurrentTurnExecutor(capacity int) *concurrentTurnExecutor {
	return &concurrentTurnExecutor{
		started:   make(chan kernel.ModelWorkExecution, capacity),
		completed: make(chan completedTurnExecution, capacity),
	}
}

func (e *captureTurnExecutor) ExecuteModelWork(ctx context.Context, input kernel.ModelWorkExecution) error {
	e.started <- input
	if !e.block {
		e.done <- nil
		return nil
	}
	<-ctx.Done()
	err := ctx.Err()
	e.done <- err
	return err
}

func (e *cancelOnceTurnExecutor) ExecuteModelWork(ctx context.Context, input kernel.ModelWorkExecution) error {
	e.started <- input
	e.calls++
	if e.calls == 1 {
		return context.Canceled
	}
	<-ctx.Done()
	return ctx.Err()
}

func (e *concurrentTurnExecutor) ExecuteModelWork(ctx context.Context, input kernel.ModelWorkExecution) error {
	e.started <- input
	<-ctx.Done()
	err := ctx.Err()
	e.completed <- completedTurnExecution{execution: input, err: err}
	return err
}

func TestWorkerRunOnceAdmitsOneQueuedInputAndLeavesBacklogRunnable(t *testing.T) {
	ctx := context.Background()
	pool := openWorkerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	now := time.Date(2026, 5, 16, 19, 0, 0, 0, time.UTC)
	agentID, userID := createWorkerAgentWithUser(t, ctx, store, now)
	firstID := createWorkerInput(t, ctx, store, agentID, userID, "first", now.Add(time.Second))
	secondID := createWorkerInput(t, ctx, store, agentID, userID, "second", now.Add(2*time.Second))

	executor := newCaptureTurnExecutor(false)
	worker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 1,
	})
	worked, err := worker.RunOnce(ctx)
	require.NoError(t, err, "worker run once")
	require.True(t, worked, "worker should claim queued agent work")
	execution := <-executor.started
	require.Equal(t, agentID, execution.AgentID, "worker execution seed mismatch: %+v", execution)
	require.NotEqual(t, uuid.Nil, execution.TurnID, "worker execution seed mismatch: %+v", execution)
	require.Len(t, execution.InputIDs, 1, "worker should admit one ordinary queued input")
	require.Equal(t, firstID, execution.InputIDs[0], "worker should admit one ordinary queued input")
	assertAgentInputAdmitted(t, ctx, pool, agentID, firstID)
	assertAgentInputQueued(t, ctx, pool, agentID, secondID)
	assertTurnInputs(t, ctx, pool, agentID, execution.TurnID, []uuid.UUID{firstID})
	waitNoRuntimeLock(t, ctx, pool, agentID)
	assertWorkerWakeup(t, ctx, pool, agentID)
}

func TestWorkerRunOnceBatchesSteeringInputsAndReleasesRuntime(t *testing.T) {
	ctx := context.Background()
	pool := openWorkerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	now := time.Date(2026, 5, 16, 19, 30, 0, 0, time.UTC)
	agentID, userID := createWorkerAgentWithUser(t, ctx, store, now)
	firstID := createWorkerInputWithDeliveryMode(t, ctx, store, agentID, userID, "first",
		executionstore.DeliveryModeSteering, now.Add(time.Second))
	secondID := createWorkerInputWithDeliveryMode(t, ctx, store, agentID, userID, "second",
		executionstore.DeliveryModeSteering, now.Add(2*time.Second))

	executor := newCaptureTurnExecutor(false)
	worker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 1,
	})
	worked, err := worker.RunOnce(ctx)
	require.NoError(t, err, "worker run once")
	require.True(t, worked, "worker should claim steering agent work")
	execution := <-executor.started
	require.Equal(t, agentID, execution.AgentID, "worker execution seed mismatch: %+v", execution)
	require.NotEqual(t, uuid.Nil, execution.TurnID, "worker execution seed mismatch: %+v", execution)
	if len(execution.InputIDs) != 2 || execution.InputIDs[0] != firstID || execution.InputIDs[1] != secondID {
		t.Fatalf("worker should batch steering inputs in order, got %+v", execution.InputIDs)
	}
	assertAgentInputAdmitted(t, ctx, pool, agentID, firstID)
	assertAgentInputAdmitted(t, ctx, pool, agentID, secondID)
	assertTurnInputs(t, ctx, pool, agentID, execution.TurnID, []uuid.UUID{firstID, secondID})
	waitNoRuntimeLock(t, ctx, pool, agentID)
	assertWorkerWakeup(t, ctx, pool, agentID)
}

func TestWorkerRunOnceClaimsWakeupFromAnyProject(t *testing.T) {
	ctx := context.Background()
	pool := openWorkerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	now := time.Date(2026, 5, 16, 19, 45, 0, 0, time.UTC)
	otherProjectID := workerTestID("project_other")
	createWorkerProject(t, ctx, pool, otherProjectID, "Other Project", "idem-worker-other-project", now)
	agentID, userID := createWorkerAgentWithProject(t, ctx, store, otherProjectID, now)
	inputID := createWorkerInputWithProject(t, ctx, store, otherProjectID, agentID, userID, "other project input",
		now.Add(time.Second))

	executor := newCaptureTurnExecutor(false)
	worker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 1,
	})
	worked, err := worker.RunOnce(ctx)
	require.NoError(t, err, "worker run once")
	require.True(t, worked, "global worker should claim queued agent work from any project")
	execution := <-executor.started
	if execution.OrgID != workerTestOrgID || execution.ProjectID != otherProjectID || execution.AgentID != agentID {
		t.Fatalf("worker execution project/agent mismatch: %+v", execution)
	}
	require.Len(t, execution.InputIDs, 1, "worker should admit other-project input")
	require.Equal(t, inputID, execution.InputIDs[0], "worker should admit other-project input")
}

func TestWorkerRunOnceDoesNotDoubleClaimActiveAgent(t *testing.T) {
	ctx := context.Background()
	pool := openWorkerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	now := time.Date(2026, 5, 16, 19, 45, 0, 0, time.UTC)
	agentID, userID := createWorkerAgentWithUser(t, ctx, store, now)
	createWorkerInput(t, ctx, store, agentID, userID, "single active worker", now.Add(time.Second))

	firstExecutor := newCaptureTurnExecutor(true)
	firstWorker := NewWorker(store.Execution(), firstExecutor, Options{
		RuntimeLockLeaseDuration: 30 * time.Second,
		Capacity:                 1,
	})
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	firstDone := make(chan error, 1)
	go func() {
		worked, err := firstWorker.RunOnce(firstCtx)
		if !worked && err == nil {
			err = errors.New("first worker did not claim work")
		}
		firstDone <- err
	}()

	select {
	case <-firstExecutor.started:
	case err := <-firstDone:
		t.Fatalf("first worker returned before starting active turn: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatalf("first worker did not start active turn")
	}
	require.Equal(t, 1, runtimeLockCount(t, ctx, pool, agentID), "runtime lock count while first worker is active")

	secondExecutor := newCaptureTurnExecutor(false)
	secondWorker := NewWorker(store.Execution(), secondExecutor, Options{
		RuntimeLockLeaseDuration: 30 * time.Second,
		Capacity:                 1,
	})
	worked, err := secondWorker.RunOnce(ctx)
	require.NoError(t, err, "second worker run once while runtime is active")
	require.False(t, worked, "second worker should not claim an agent with an active runtime lock")
	select {
	case execution := <-secondExecutor.started:
		t.Fatalf("second worker executed turn while first runtime lock was active: %+v", execution)
	default:
	}
	require.Equal(t, 1, runtimeLockCount(t, ctx, pool, agentID), "runtime lock count after blocked second worker")

	cancelFirst()
	select {
	case err := <-firstExecutor.done:
		require.ErrorIs(t, err, context.Canceled, "first executor should observe cancellation, got %v", err)
	case <-time.After(5 * time.Second):
		t.Fatalf("first executor did not stop after cancellation")
	}
	select {
	case err := <-firstDone:
		require.ErrorIs(t, err, context.Canceled, "first worker should return context cancellation, got %v", err)
	case <-time.After(5 * time.Second):
		t.Fatalf("first worker did not return after cancellation")
	}
	waitNoRuntimeLock(t, ctx, pool, agentID)
	assertWorkerWakeup(t, ctx, pool, agentID)
}

func TestWorkerCancelControlCancelsActiveTurnAndDeletesWakeup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := openWorkerIntegrationDB(t, ctx)
	bus, publisher := workerControlBus(t)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)),
		storage.WithPostCommitPublisher(publisher))
	now := time.Date(2026, 5, 16, 20, 0, 0, 0, time.UTC)
	agentID, userID := createWorkerAgentWithUser(t, ctx, store, now)
	createWorkerInput(t, ctx, store, agentID, userID, "cancel me", now.Add(time.Second))

	executor := newCaptureTurnExecutor(true)
	worker := NewWorker(store.Execution(), executor,
		Options{RuntimeLockLeaseDuration: 30 * time.Second, Capacity: 1, ControlSubscriber: bus})
	errs := make(chan error, 1)
	go func() {
		err := worker.Run(ctx, nil)
		if err != nil && !errors.Is(err, context.Canceled) {
			errs <- err
			return
		}
		errs <- nil
	}()

	var execution kernel.ModelWorkExecution
	select {
	case execution = <-executor.started:
	case <-time.After(5 * time.Second):
		t.Fatalf("worker did not start active turn")
	}
	require.NotEqual(t, uuid.Nil, execution.RuntimeLockID, "worker execution missing runtime lock: %+v", execution)
	require.NotEqual(t, uuid.Nil, execution.TurnID, "worker execution missing turn: %+v", execution)
	steeringID := createWorkerInputWithDeliveryMode(t, context.Background(), store, agentID, userID,
		"steer canceled run", "steering", now.Add(1500*time.Millisecond))
	cancelResult, err := store.Execution().CancelAgent(context.Background(), executionstore.CancelAgentInput{
		ProjectID: workerTestProjectID,
		AgentID:   agentID,
		Actor:     workerTestActorParams(t),
	})
	require.NoError(t, err, "cancel agent")
	require.Equal(t, "agent_input", string(cancelResult.Event.Kind),
		"cancel should append typed control agent_input event, got %+v", cancelResult.Event)
	require.True(t, cancelResult.RuntimeCancelRequested, "cancel should request owning runtime cancellation")
	require.True(t, cancelResult.Affected, "cancel should report affected")
	select {
	case err := <-executor.done:
		require.ErrorIs(t, err, context.Canceled, "executor should observe context cancellation, got %v", err)
	case <-time.After(5 * time.Second):
		t.Fatalf("active turn was not canceled")
	}
	waitNoRuntimeLock(t, context.Background(), pool, agentID)
	waitNoWorkerWakeup(t, context.Background(), pool, agentID)
	assertAgentInputCanceled(t, context.Background(), pool, agentID, steeringID)
	cancel()
	require.NoError(t, <-errs, "worker run returned error")

	nextID := createWorkerInput(t, context.Background(), store, agentID, userID, "continue after cancel",
		now.Add(3*time.Second))
	nextExecutor := newCaptureTurnExecutor(false)
	nextWorker := NewWorker(store.Execution(), nextExecutor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 1,
	})
	worked, err := nextWorker.RunOnce(context.Background())
	require.NoError(t, err, "worker run after cancel")
	require.True(t, worked, "worker should claim new input after cancel")
	nextExecution := <-nextExecutor.started
	if nextExecution.AgentID != agentID || nextExecution.TurnID == uuid.Nil ||
		nextExecution.TurnID == execution.TurnID {
		t.Fatalf("new input should open a new turn after cancel, got first=%s next=%+v", execution.TurnID, nextExecution)
	}
	require.Len(t, nextExecution.InputIDs, 1, "new turn should admit only post-cancel input")
	require.Equal(t, nextID, nextExecution.InputIDs[0], "new turn should admit only post-cancel input")
	assertAgentInputAdmitted(t, context.Background(), pool, agentID, nextID)
	assertTurnInputs(t, context.Background(), pool, agentID, nextExecution.TurnID, []uuid.UUID{nextID})
}

func TestWorkerCancelBeforeInitialRenewalCompletesCleanly(t *testing.T) {
	ctx := context.Background()
	pool := openWorkerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	now := time.Date(2026, 5, 16, 20, 1, 0, 0, time.UTC)
	agentID, userID := createWorkerAgentWithUser(t, ctx, store, now)
	createWorkerInput(t, ctx, store, agentID, userID, "cancel before initial renewal", now.Add(time.Second))

	executor := newCaptureTurnExecutor(false)
	worker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 30 * time.Second,
		Capacity:                 1,
	})
	claim, worked, err := store.Execution().ClaimNextAgentWork(ctx, executionstore.ClaimNextAgentWorkInput{
		WorkerProcessID: worker.workerProcessID,
		LeaseDuration:   worker.runtimeLockLeaseDuration,
	})
	require.NoError(t, err, "claim agent work")
	require.True(t, worked, "claim = %+v", claim)
	require.Equal(t, executionstore.AgentWorkModel, claim.Kind, "claim = %+v", claim)

	cancelResult, err := store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: workerTestProjectID,
		AgentID:   agentID,
		Actor:     workerTestActorParams(t),
	})
	require.NoError(t, err, "cancel agent")
	require.True(t, cancelResult.RuntimeCancelRequested,
		"cancel should mark the claimed runtime before its initial renewal")
	require.True(t, cancelResult.Affected, "cancel should report affected")

	claim.LocalLeaseBudgetStartedAt = time.Now().Add(-worker.runtimeLockLeaseDuration)
	require.NoError(t, worker.executeClaimedWork(ctx, claim, now.Add(2*time.Second)), "execute canceled claim")
	select {
	case execution := <-executor.started:
		t.Fatalf("executor started after cancellation won the initial renewal: %+v", execution)
	default:
	}
	waitNoRuntimeLock(t, ctx, pool, agentID)
	waitNoWorkerWakeup(t, ctx, pool, agentID)
}

func TestWorkerConcurrentRuntimesShareRouteAndCancelIndependently(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := openWorkerIntegrationDB(t, ctx)
	bus, publisher := workerControlBus(t)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)),
		storage.WithPostCommitPublisher(publisher))
	now := time.Date(2026, 5, 16, 20, 2, 0, 0, time.UTC)
	secondProjectID := workerTestID("project_concurrent_runtime")
	createWorkerProject(t, ctx, pool, secondProjectID, "Concurrent Runtime Project",
		"idem-worker-concurrent-runtime-project", now)
	firstAgentID, firstUserID := createWorkerAgentWithUser(t, ctx, store, now)
	secondAgentID, secondUserID := createWorkerAgentWithProject(t, ctx, store, secondProjectID,
		now.Add(time.Millisecond))
	createWorkerInput(t, ctx, store, firstAgentID, firstUserID, "first concurrent turn", now.Add(time.Second))
	createWorkerInputWithProject(t, ctx, store, secondProjectID, secondAgentID, secondUserID, "second concurrent turn",
		now.Add(2*time.Second))

	executor := newConcurrentTurnExecutor(2)
	worker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 2,
		ControlSubscriber:        bus,
	})
	runDone := make(chan error, 1)
	go func() {
		err := worker.Run(ctx, nil)
		if errors.Is(err, context.Canceled) {
			err = nil
		}
		runDone <- err
	}()

	executions := make(map[uuid.UUID]kernel.ModelWorkExecution, 2)
	for len(executions) < 2 {
		select {
		case execution := <-executor.started:
			executions[execution.AgentID] = execution
		case err := <-runDone:
			t.Fatalf("worker stopped before both turns started: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatalf("worker started %d concurrent turns, want 2", len(executions))
		}
	}
	firstExecution, firstStarted := executions[firstAgentID]
	secondExecution, secondStarted := executions[secondAgentID]
	if !firstStarted || !secondStarted {
		t.Fatalf("worker executions = %+v, want agents %s and %s", executions, firstAgentID, secondAgentID)
	}
	require.NotEqual(t, secondExecution.RuntimeLockID, firstExecution.RuntimeLockID,
		"concurrent executions share runtime lock")
	var firstRouteID, secondRouteID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
SELECT runtime_lock.worker_process_id
FROM agent_runtime_locks runtime_lock
JOIN agents agent ON agent.id = runtime_lock.agent_id
WHERE agent.project_id = $1 AND runtime_lock.agent_id = $2 AND runtime_lock.id = $3
`, workerTestProjectID, firstAgentID, firstExecution.RuntimeLockID).Scan(&firstRouteID), "query first runtime route")
	require.NoError(t, pool.QueryRow(ctx, `
SELECT runtime_lock.worker_process_id
FROM agent_runtime_locks runtime_lock
JOIN agents agent ON agent.id = runtime_lock.agent_id
WHERE agent.project_id = $1 AND runtime_lock.agent_id = $2 AND runtime_lock.id = $3
`, secondProjectID, secondAgentID, secondExecution.RuntimeLockID).Scan(&secondRouteID), "query second runtime route")
	require.Equal(t, worker.workerProcessID, firstRouteID, "runtime routes")
	require.Equal(t, worker.workerProcessID, secondRouteID, "runtime routes")

	cancelResult, err := store.Execution().CancelAgent(context.Background(), executionstore.CancelAgentInput{
		ProjectID: workerTestProjectID,
		AgentID:   firstAgentID,
		Actor:     workerTestActorParams(t),
	})
	require.NoError(t, err, "cancel first concurrent agent")
	require.True(t, cancelResult.RuntimeCancelRequested, "cancel did not target the first active runtime")
	select {
	case completed := <-executor.completed:
		if completed.execution.AgentID != firstAgentID || !errors.Is(completed.err, context.Canceled) {
			t.Fatalf("canceled execution = %+v, want first agent context cancellation", completed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first concurrent execution was not canceled")
	}
	waitNoRuntimeLock(t, context.Background(), pool, firstAgentID)
	renewalAt := runtimeLockRenewedAt(t, context.Background(), pool, secondProjectID, secondAgentID)
	waitRuntimeLockRenewalAfter(t, context.Background(), pool, secondProjectID, secondAgentID, renewalAt)
	select {
	case completed := <-executor.completed:
		t.Fatalf("second concurrent execution stopped after first cancellation: %+v", completed)
	default:
	}

	cancel()
	select {
	case completed := <-executor.completed:
		if completed.execution.AgentID != secondAgentID || !errors.Is(completed.err, context.Canceled) {
			t.Fatalf("execution stopped during worker shutdown = %+v, want second agent", completed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second concurrent execution did not stop during worker shutdown")
	}
	select {
	case err := <-runDone:
		require.NoError(t, err, "worker run returned error")
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop")
	}
}

func TestWorkerRunContinuesAfterUnexpectedTurnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := openWorkerIntegrationDB(t, ctx)
	bus, _ := workerControlBus(t)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	now := time.Date(2026, 5, 16, 20, 3, 0, 0, time.UTC)
	agentID, userID := createWorkerAgentWithUser(t, ctx, store, now)
	createWorkerInput(t, ctx, store, agentID, userID, "cancel unexpectedly", now.Add(time.Second))

	executor := &cancelOnceTurnExecutor{started: make(chan kernel.ModelWorkExecution, 2)}
	worker := NewWorker(store.Execution(), executor,
		Options{RuntimeLockLeaseDuration: 30 * time.Second, Capacity: 1, ControlSubscriber: bus})
	runDone := make(chan error, 1)
	go func() { runDone <- worker.Run(ctx, nil) }()

	for attempt := 1; attempt <= 2; attempt++ {
		select {
		case execution := <-executor.started:
			require.Equal(t, agentID, execution.AgentID, "attempt %d", attempt)
		case <-time.After(5 * time.Second):
			t.Fatalf("worker did not start attempt %d", attempt)
		}
	}
	select {
	case err := <-runDone:
		t.Fatalf("worker stopped after agent-local cancellation: %v", err)
	default:
	}
	cancel()
	select {
	case err := <-runDone:
		require.ErrorIs(t, err, context.Canceled, "worker shutdown error = %v, want context cancellation", err)
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop after cancellation")
	}
	waitNoRuntimeLock(t, context.Background(), pool, agentID)
}

func TestWorkerCancelFallsBackToRenewalWithoutControlDelivery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := openWorkerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	now := time.Date(2026, 5, 16, 20, 5, 0, 0, time.UTC)
	agentID, userID := createWorkerAgentWithUser(t, ctx, store, now)
	createWorkerInput(t, ctx, store, agentID, userID, "cancel by renewal", now.Add(time.Second))

	executor := newCaptureTurnExecutor(true)
	worker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 1,
	})
	runDone := make(chan error, 1)
	go func() {
		worked, err := worker.RunOnce(ctx)
		if err == nil && !worked {
			err = errors.New("worker did not claim active turn")
		}
		runDone <- err
	}()

	var execution kernel.ModelWorkExecution
	select {
	case execution = <-executor.started:
	case <-time.After(5 * time.Second):
		t.Fatalf("worker did not start active turn")
	}
	require.NotEqual(t, uuid.Nil, execution.RuntimeLockID, "worker execution missing runtime lock: %+v", execution)

	cancelResult, err := store.Execution().CancelAgent(context.Background(), executionstore.CancelAgentInput{
		ProjectID: workerTestProjectID,
		AgentID:   agentID,
		Actor:     workerTestActorParams(t),
	})
	require.NoError(t, err, "cancel agent")
	require.Equal(t, "agent_input", string(cancelResult.Event.Kind),
		"cancel should append typed control agent_input event, got %+v", cancelResult.Event)
	require.True(t, cancelResult.RuntimeCancelRequested, "cancel should mark active runtime cancel_requested_at")
	require.True(t, cancelResult.Affected, "cancel should report affected")

	select {
	case err := <-executor.done:
		require.ErrorIs(t, err, context.Canceled, "executor should observe renewal-driven cancellation, got %v", err)
	case <-time.After(10 * time.Second):
		t.Fatalf("active turn was not canceled by renewal fallback")
	}
	select {
	case err := <-runDone:
		require.NoError(t, err, "worker run once returned error after renewal cancel fallback")
	case <-time.After(10 * time.Second):
		t.Fatalf("worker run once did not return after renewal cancel fallback")
	}
	waitNoRuntimeLock(t, context.Background(), pool, agentID)
	waitNoWorkerWakeup(t, context.Background(), pool, agentID)
}

func TestWorkerRunOnceUsesRealKernelExecutor(t *testing.T) {
	ctx := context.Background()
	pool := openWorkerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	now := time.Date(2026, 5, 16, 21, 0, 0, 0, time.UTC)
	agentID, userID := createWorkerAgentWithUser(t, ctx, store, now)
	inputID := createWorkerInput(t, ctx, store, agentID, userID, "use the real kernel path", now.Add(time.Second))

	modelClient := fixedModelClient{
		providerModelSlug: "worker-kernel-test",
		text:              "kernel path complete",
		usage: model.Usage{
			InputTokens:         modelenvelope.Reported(11),
			UncachedInputTokens: modelenvelope.Reported(4),
			OutputTokens:        modelenvelope.Reported(7),
			CacheReadTokens:     modelenvelope.Reported(3),
			CacheWriteTokens:    modelenvelope.Reported(4),
			ReasoningTokens:     modelenvelope.Reported(2),
		},
	}
	executor := kernel.AgentExecutor{
		Store: store,
		ContextBuilder: modelcontext.Builder{
			Store: modelcontext.NewStore(store.Execution(), store.Artifacts(), store.Integrations()),
		},
		ModelResolver: liveWorkerTestModelResolver(store, modelClient),
		Now:           func() time.Time { return now.Add(2 * time.Second) },
	}
	worker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 1,
	})
	worked, err := worker.RunOnce(ctx)
	require.NoError(t, err, "worker real kernel run once")
	require.True(t, worked, "worker should claim queued kernel work")
	assertAgentInputAdmitted(t, ctx, pool, agentID, inputID)
	waitNoRuntimeLock(t, ctx, pool, agentID)
	waitNoWorkerWakeup(t, ctx, pool, agentID)
	outputID := assertAssistantEventRecorded(t, ctx, pool, agentID, "kernel path complete")
	assertCompletedModelContext(t, ctx, pool, agentID, outputID)
	assertModelOutputUsage(t, ctx, pool, agentID, outputID, 11, 4, 3, 4, 7, 2, 18)
}

func TestWorkerKernelPermissionApprovalUnlocksStructuredQuestionTool(t *testing.T) {
	ctx := context.Background()
	pool := openWorkerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	now := time.Date(2026, 5, 16, 23, 0, 0, 0, time.UTC)
	agentID, userID := createWorkerAgentWithToolPermissions(t, ctx, store, now,
		map[string]string{"ask_question": toolpermission.ModeAlwaysAsk})
	inputID := createWorkerInput(t, ctx, store, agentID, userID, "ask with approval then continue", now.Add(time.Second))

	modelClient := &sequenceModelClient{providerModelSlug: "worker-kernel-test", responses: []model.Response{
		{
			ID:         "resp_worker_permission_question_tool",
			StopReason: model.StopReasonToolUse,
			Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
				{
					ID:   "call_permission_question",
					Name: "ask_question",
					Input: workerQuestionInput(interactionform.Question{
						Prompt:  "Ship?",
						Options: []interactionform.Option{{Label: "Yes"}, {Label: "No"}},
					}),
				},
			}),
		},
		{
			ID:         "resp_worker_permission_question_final",
			Content:    []model.ResponsePart{{Type: "text", Text: "allowed question answered and continued"}},
			StopReason: model.StopReasonEndTurn,
		},
	}}
	executor := kernel.AgentExecutor{
		Store: store,
		ContextBuilder: modelcontext.Builder{
			Store: modelcontext.NewStore(store.Execution(), store.Artifacts(), store.Integrations()),
		},
		ModelResolver: liveWorkerTestModelResolver(store, modelClient),
		Now:           func() time.Time { return now.Add(2 * time.Second) },
	}
	worker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 1,
	})
	requireWorkerClaim(t, ctx, worker, "persist permission-gated question output")
	assertAgentInputAdmitted(t, ctx, pool, agentID, inputID)
	requireWorkerClaim(t, ctx, worker, "prepare question permission")
	approval := assertOpenInteraction(t, ctx, store, agentID, "permission")
	waitNoRuntimeLock(t, ctx, pool, agentID)
	_, err := store.Execution().ResolveAgentInteraction(ctx, executionstore.ResolveAgentInteractionInput{
		ProjectID:  workerTestProjectID,
		AgentID:    agentID,
		ID:         approval.ID,
		Resolution: workerPermissionResolution(toolpermission.AllowOptionIndex, ""),
		Actor:      workerTestActorParams(t),
	})
	require.NoError(t, err, "allow permission interaction")

	requireWorkerClaim(t, ctx, worker, "dispatch authorized question")
	question := assertOpenInteraction(t, ctx, store, agentID, "question")
	waitNoRuntimeLock(t, ctx, pool, agentID)
	_, err = store.Execution().ResolveAgentInteraction(ctx, executionstore.ResolveAgentInteractionInput{
		ProjectID:  workerTestProjectID,
		AgentID:    agentID,
		ID:         question.ID,
		Resolution: workerQuestionResolution(interactionform.Answer{OptionIndices: []int{0}}),
		Actor:      workerTestActorParams(t),
	})
	require.NoError(t, err, "answer structured question")

	requireWorkerClaim(t, ctx, worker, "continue after authorized question result")
	toolCalls, err := storagetest.ListCompletedToolCallsForTurn(ctx, store, workerTestProjectID, agentID, approval.TurnID)
	require.NoError(t, err, "list completed permission tool calls")
	if len(toolCalls) != 1 || toolCalls[0].Name != "ask_question" || toolCalls[0].State != "completed" {
		t.Fatalf("allowed and answered question should complete ask_question tool call, got %+v", toolCalls)
	}
	outputID := assertAssistantEventRecorded(t, ctx, pool, agentID, "allowed question answered and continued")
	assertCompletedModelContext(t, ctx, pool, agentID, outputID)
	waitNoRuntimeLock(t, ctx, pool, agentID)
	waitNoWorkerWakeup(t, ctx, pool, agentID)
}

func TestWorkerKernelPermissionDenialCompletesToolResult(t *testing.T) {
	ctx := context.Background()
	pool := openWorkerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	now := time.Date(2026, 5, 16, 23, 15, 0, 0, time.UTC)
	agentID, userID := createWorkerAgentWithToolPermissions(t, ctx, store, now,
		map[string]string{"ask_question": toolpermission.ModeAlwaysAsk})
	createWorkerInput(t, ctx, store, agentID, userID, "ask with permission denial", now.Add(time.Second))

	modelClient := &sequenceModelClient{providerModelSlug: "worker-kernel-test", responses: []model.Response{
		{
			ID:         "resp_worker_permission_denied_tool",
			StopReason: model.StopReasonToolUse,
			Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
				{
					ID:   "call_permission_denied_question",
					Name: "ask_question",
					Input: workerQuestionInput(interactionform.Question{
						Prompt:  "Ship?",
						Options: []interactionform.Option{{Label: "Yes"}, {Label: "No"}},
					}),
				},
			}),
		},
		{
			ID:         "resp_worker_permission_denied_final",
			Content:    []model.ResponsePart{{Type: "text", Text: "permission denied and continued"}},
			StopReason: model.StopReasonEndTurn,
		},
	}}
	executor := kernel.AgentExecutor{
		Store: store,
		ContextBuilder: modelcontext.Builder{
			Store: modelcontext.NewStore(store.Execution(), store.Artifacts(), store.Integrations()),
		},
		ModelResolver: liveWorkerTestModelResolver(store, modelClient),
		Now:           func() time.Time { return now.Add(2 * time.Second) },
	}
	worker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 1,
	})
	requireWorkerClaim(t, ctx, worker, "persist permission-denied question output")
	requireWorkerClaim(t, ctx, worker, "prepare denied question permission")
	approval := assertOpenInteraction(t, ctx, store, agentID, "permission")
	waitNoRuntimeLock(t, ctx, pool, agentID)
	_, err := store.Execution().ResolveAgentInteraction(ctx, executionstore.ResolveAgentInteractionInput{
		ProjectID:  workerTestProjectID,
		AgentID:    agentID,
		ID:         approval.ID,
		Resolution: workerPermissionResolution(toolpermission.DenyOptionIndex, "not allowed"),
		Actor:      workerTestActorParams(t),
	})
	require.NoError(t, err, "deny permission interaction")

	requireWorkerClaim(t, ctx, worker, "continue after permission denial")
	assertNoOpenInteractions(t, ctx, store, agentID)
	assertCompletedToolCall(t, ctx, pool, agentID, "ask_question", "denied")
	assertDeniedToolResultShape(t, ctx, pool, agentID, "ask_question", "not allowed", approval.ID)
	outputID := assertAssistantEventRecorded(t, ctx, pool, agentID, "permission denied and continued")
	assertCompletedModelContext(t, ctx, pool, agentID, outputID)
	waitNoRuntimeLock(t, ctx, pool, agentID)
	waitNoWorkerWakeup(t, ctx, pool, agentID)
}

func TestWorkerKernelMachineToolWithoutBindingFailsBeforeApproval(t *testing.T) {
	ctx := context.Background()
	pool := openWorkerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	now := time.Date(2026, 5, 17, 0, 30, 0, 0, time.UTC)
	agentID, userID := createWorkerAgentWithTools(t, ctx, store, now, "run_command")
	createWorkerInput(t, ctx, store, agentID, userID, "run command without machine", now.Add(time.Second))

	modelClient := &sequenceModelClient{providerModelSlug: "worker-kernel-test", responses: []model.Response{
		{
			ID:         "resp_worker_no_machine_command",
			StopReason: model.StopReasonToolUse,
			Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
				{ID: "call_no_machine_command", Name: "run_command", Input: json.RawMessage(`{"command":"echo hi"}`)},
			}),
		},
		{
			ID:         "resp_worker_no_machine_final",
			Content:    []model.ResponsePart{{Type: "text", Text: "saw missing machine"}},
			StopReason: model.StopReasonEndTurn,
		},
	}}
	executor := kernel.AgentExecutor{
		Store: store,
		ContextBuilder: modelcontext.Builder{
			Store: modelcontext.NewStore(store.Execution(), store.Artifacts(), store.Integrations()),
		},
		ModelResolver: liveWorkerTestModelResolver(store, modelClient),
		Now:           func() time.Time { return now.Add(2 * time.Second) },
	}
	worker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 1,
	})
	requireWorkerClaim(t, ctx, worker, "persist no-machine command output")
	requireWorkerClaim(t, ctx, worker, "fail no-machine command")
	requireWorkerClaim(t, ctx, worker, "continue after no-machine failure")
	assertNoOpenInteractions(t, ctx, store, agentID)
	assertNoMachineToolCallFailed(t, ctx, pool, agentID)
	assertAssistantEventRecorded(t, ctx, pool, agentID, "saw missing machine")
	waitNoRuntimeLock(t, ctx, pool, agentID)
	waitNoWorkerWakeup(t, ctx, pool, agentID)
}

func TestWorkerKernelDeniedMachineToolDoesNotRequireBinding(t *testing.T) {
	ctx := context.Background()
	pool := openWorkerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	now := time.Date(2026, 5, 17, 0, 35, 0, 0, time.UTC)
	agentID, userID := createWorkerAgentWithToolPermissions(t, ctx, store, now,
		map[string]string{"run_command": toolpermission.ModeAlwaysDeny})
	createWorkerInput(t, ctx, store, agentID, userID, "try denied command without machine", now.Add(time.Second))

	modelClient := &sequenceModelClient{providerModelSlug: "worker-kernel-test", responses: []model.Response{
		{
			ID:         "resp_worker_denied_no_machine_command",
			StopReason: model.StopReasonToolUse,
			Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
				{ID: "call_denied_no_machine_command", Name: "run_command", Input: json.RawMessage(`{"command":"echo hi"}`)},
			}),
		},
		{
			ID:         "resp_worker_denied_no_machine_final",
			Content:    []model.ResponsePart{{Type: "text", Text: "policy denied"}},
			StopReason: model.StopReasonEndTurn,
		},
	}}
	executor := kernel.AgentExecutor{
		Store: store,
		ContextBuilder: modelcontext.Builder{
			Store: modelcontext.NewStore(store.Execution(), store.Artifacts(), store.Integrations()),
		},
		ModelResolver: liveWorkerTestModelResolver(store, modelClient),
		Now:           func() time.Time { return now.Add(2 * time.Second) },
	}
	worker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 1,
	})
	requireWorkerClaim(t, ctx, worker, "persist denied command output")
	requireWorkerClaim(t, ctx, worker, "deny command")
	requireWorkerClaim(t, ctx, worker, "continue after command denial")
	assertNoOpenInteractions(t, ctx, store, agentID)
	assertCompletedToolCall(t, ctx, pool, agentID, "run_command", "denied")
	assertDeniedToolResultShape(t, ctx, pool, agentID, "run_command",
		"agent config permission mode denied this tool call", uuid.Nil)
	assertAssistantEventRecorded(t, ctx, pool, agentID, "policy denied")
	waitNoRuntimeLock(t, ctx, pool, agentID)
	waitNoWorkerWakeup(t, ctx, pool, agentID)
}

func TestWorkerKernelPermissionApprovalStartsMachineRunCommand(t *testing.T) {
	ctx := context.Background()
	pool := openWorkerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	now := time.Date(2026, 5, 17, 0, 40, 0, 0, time.UTC)
	machine := createWorkerExecutableMachine(t, ctx, store, now)
	agentID, userID := createWorkerAgentWithToolPermissionsAndMachine(t, ctx, store, now,
		map[string]string{"run_command": toolpermission.ModeAlwaysAsk}, machine.DisplayName)
	createWorkerInput(t, ctx, store, agentID, userID, "run approved command", now.Add(time.Second))

	modelClient := &sequenceModelClient{providerModelSlug: "worker-kernel-test", responses: []model.Response{
		{
			ID:         "resp_worker_permission_machine_command",
			StopReason: model.StopReasonToolUse,
			Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
				{ID: "call_permission_machine_command", Name: "run_command", Input: json.RawMessage(`{"command":"echo hi"}`)},
			}),
		},
	}}
	executor := kernel.AgentExecutor{
		Store: store,
		ContextBuilder: modelcontext.Builder{
			Store: modelcontext.NewStore(store.Execution(), store.Artifacts(), store.Integrations()),
		},
		ModelResolver: liveWorkerTestModelResolver(store, modelClient),
		Now:           func() time.Time { return now.Add(2 * time.Second) },
	}
	worker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 1,
	})
	requireWorkerClaim(t, ctx, worker, "persist permission-gated command output")
	requireWorkerClaim(t, ctx, worker, "prepare command permission")
	approval := assertOpenInteraction(t, ctx, store, agentID, "permission")
	waitNoRuntimeLock(t, ctx, pool, agentID)
	_, err := store.Execution().ResolveAgentInteraction(ctx, executionstore.ResolveAgentInteractionInput{
		ProjectID:  workerTestProjectID,
		AgentID:    agentID,
		ID:         approval.ID,
		Resolution: workerPermissionResolution(toolpermission.AllowOptionIndex, ""),
		Actor:      workerTestActorParams(t),
	})
	require.NoError(t, err, "allow run_command permission interaction")

	requireWorkerClaim(t, ctx, worker, "dispatch authorized command")
	assertNoOpenInteractions(t, ctx, store, agentID)
	assertStartingProcessForTool(t, ctx, pool, agentID, "run_command")
	assertWaitingToolCall(t, ctx, pool, agentID, "run_command")
	waitNoRuntimeLock(t, ctx, pool, agentID)
	waitNoWorkerWakeup(t, ctx, pool, agentID)
}

func TestWorkerKernelStructuredInteractionFormResolvesAtomically(t *testing.T) {
	ctx := context.Background()
	pool := openWorkerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	now := time.Date(2026, 5, 17, 0, 0, 0, 0, time.UTC)
	agentID, userID := createWorkerAgentWithTools(t, ctx, store, now, "ask_question")
	createWorkerInput(t, ctx, store, agentID, userID, "ask two questions then continue", now.Add(time.Second))

	modelClient := &sequenceModelClient{providerModelSlug: "worker-kernel-test", responses: []model.Response{
		{
			ID:         "resp_worker_multi_question_tool",
			StopReason: model.StopReasonToolUse,
			Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
				{
					ID:   "call_multi_question",
					Name: "ask_question",
					Input: workerQuestionInput(
						interactionform.Question{Prompt: "First?", Options: []interactionform.Option{{Label: "One"}}},
						interactionform.Question{Prompt: "Second?", Options: []interactionform.Option{{Label: "Two"}}},
					),
				},
			}),
		},
		{
			ID:         "resp_worker_multi_question_final",
			Content:    []model.ResponsePart{{Type: "text", Text: "both answers continued the turn"}},
			StopReason: model.StopReasonEndTurn,
		},
	}}
	executor := kernel.AgentExecutor{
		Store: store,
		ContextBuilder: modelcontext.Builder{
			Store: modelcontext.NewStore(store.Execution(), store.Artifacts(), store.Integrations()),
		},
		ModelResolver: liveWorkerTestModelResolver(store, modelClient),
		Now:           func() time.Time { return now.Add(2 * time.Second) },
	}
	worker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 1,
	})
	requireWorkerClaim(t, ctx, worker, "persist multi-question output")
	requireWorkerClaim(t, ctx, worker, "dispatch multi-question tool")
	question := assertOpenInteraction(t, ctx, store, agentID, "question")
	waitNoRuntimeLock(t, ctx, pool, agentID)
	_, err := store.Execution().ResolveAgentInteraction(ctx, executionstore.ResolveAgentInteractionInput{
		ProjectID: workerTestProjectID,
		AgentID:   agentID,
		ID:        question.ID,
		Resolution: workerQuestionResolution(interactionform.Answer{OptionIndices: []int{0}},
			interactionform.Answer{OptionIndices: []int{0}}),
		Actor: workerTestActorParams(t),
	})
	require.NoError(t, err, "answer structured interaction form")

	requireWorkerClaim(t, ctx, worker, "continue after interaction form result")
	outputID := assertAssistantEventRecorded(t, ctx, pool, agentID, "both answers continued the turn")
	assertCompletedModelContext(t, ctx, pool, agentID, outputID)
	assertStructuredQuestionResultAnswers(t, ctx, pool, agentID, "call_multi_question", []string{"One", "Two"})
	waitNoRuntimeLock(t, ctx, pool, agentID)
	waitNoWorkerWakeup(t, ctx, pool, agentID)
}

func TestWorkerKernelMultipleToolCallsWaitForAllInteractions(t *testing.T) {
	ctx := context.Background()
	pool := openWorkerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	now := time.Date(2026, 5, 17, 0, 30, 0, 0, time.UTC)
	agentID, userID := createWorkerAgentWithTools(t, ctx, store, now, "ask_question")
	createWorkerInput(t, ctx, store, agentID, userID, "ask two tool calls then continue", now.Add(time.Second))

	modelClient := &sequenceModelClient{providerModelSlug: "worker-kernel-test", responses: []model.Response{
		{
			ID:         "resp_worker_two_question_tools",
			StopReason: model.StopReasonToolUse,
			Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
				{
					ID:   "call_first_question",
					Name: "ask_question",
					Input: workerQuestionInput(
						interactionform.Question{Prompt: "First?", Options: []interactionform.Option{{Label: "One"}}},
					),
				},
				{
					ID:   "call_second_question",
					Name: "ask_question",
					Input: workerQuestionInput(
						interactionform.Question{Prompt: "Second?", Options: []interactionform.Option{{Label: "Two"}}},
					),
				},
			}),
		},
		{
			ID:         "resp_worker_two_question_final",
			Content:    []model.ResponsePart{{Type: "text", Text: "two tool calls answered and continued"}},
			StopReason: model.StopReasonEndTurn,
		},
	}}
	executor := kernel.AgentExecutor{
		Store: store,
		ContextBuilder: modelcontext.Builder{
			Store: modelcontext.NewStore(store.Execution(), store.Artifacts(), store.Integrations()),
		},
		ModelResolver: liveWorkerTestModelResolver(store, modelClient),
		Now:           func() time.Time { return now.Add(2 * time.Second) },
	}
	worker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 1,
	})
	requireWorkerClaim(t, ctx, worker, "persist sibling question outputs")
	requireWorkerClaim(t, ctx, worker, "dispatch sibling question tools")
	questions := assertOpenInteractions(t, ctx, store, agentID, "question", 2)
	waitNoRuntimeLock(t, ctx, pool, agentID)
	_, err := store.Execution().ResolveAgentInteraction(ctx, executionstore.ResolveAgentInteractionInput{
		ProjectID:  workerTestProjectID,
		AgentID:    agentID,
		ID:         questions[0].ID,
		Resolution: workerQuestionResolution(interactionform.Answer{OptionIndices: []int{0}}),
		Actor:      workerTestActorParams(t),
	})
	require.NoError(t, err, "answer first tool question")

	_, err = worker.RunOnce(ctx)
	require.NoError(t, err, "check work while sibling question remains")
	require.Equal(t, 1, modelClient.calls, "model calls after one tool call answer")
	assertOpenInteractions(t, ctx, store, agentID, "question", 1)
	_, err = store.Execution().ResolveAgentInteraction(ctx, executionstore.ResolveAgentInteractionInput{
		ProjectID:  workerTestProjectID,
		AgentID:    agentID,
		ID:         questions[1].ID,
		Resolution: workerQuestionResolution(interactionform.Answer{OptionIndices: []int{0}}),
		Actor:      workerTestActorParams(t),
	})
	require.NoError(t, err, "answer second tool question")

	requireWorkerClaim(t, ctx, worker, "continue after sibling question results")
	assertCompletedToolCallCount(t, ctx, pool, agentID, "ask_question", "completed", 2)
	outputID := assertAssistantEventRecorded(t, ctx, pool, agentID, "two tool calls answered and continued")
	assertCompletedModelContext(t, ctx, pool, agentID, outputID)
	waitNoRuntimeLock(t, ctx, pool, agentID)
	waitNoWorkerWakeup(t, ctx, pool, agentID)
}

func requireWorkerClaim(t *testing.T, ctx context.Context, worker *Worker, label string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		worked, err := worker.RunOnce(ctx)
		require.NoError(t, err, "%s", label)
		if worked {
			return
		}
		require.False(t, time.Now().After(deadline), "%s: worker did not claim work", label)
		select {
		case <-ctx.Done():
			t.Fatalf("%s: context ended waiting for work: %v", label, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

type fixedModelClient struct {
	providerModelSlug string
	text              string
	usage             model.Usage
}

func (c fixedModelClient) RequestedProviderModelSlug() string { return c.providerModelSlug }

func (c fixedModelClient) APIFormat() modelprotocol.APIFormat {
	return modelprotocol.APIFormatOpenAIResponses
}

func (c fixedModelClient) ModelAPIVariant() modelprotocol.APIVariant {
	return modelprotocol.APIVariantDefault
}

func (c fixedModelClient) Capabilities() model.Capabilities { return workerTestModelCapabilities() }

func (c fixedModelClient) Prepare(_ context.Context, input model.PrepareInput) (model.PreparedRequest, error) {
	return model.PreparedRequest{
		Body: mustWorkerJSON(map[string]any{"model": c.providerModelSlug, "messages": input.Context.Messages}),
	}, nil
}

func (c fixedModelClient) Respond(_ context.Context, _ model.Request) (model.Response, error) {
	return model.Response{
		ID:         "resp_worker_kernel",
		Content:    []model.ResponsePart{{Type: "text", Text: c.text}},
		StopReason: model.StopReasonEndTurn,
		Usage:      c.usage,
	}, nil
}

type sequenceModelClient struct {
	providerModelSlug string
	responses         []model.Response
	calls             int
}

func (c *sequenceModelClient) RequestedProviderModelSlug() string { return c.providerModelSlug }

func (c *sequenceModelClient) APIFormat() modelprotocol.APIFormat {
	return modelprotocol.APIFormatOpenAIResponses
}

func (c *sequenceModelClient) ModelAPIVariant() modelprotocol.APIVariant {
	return modelprotocol.APIVariantDefault
}

func (c *sequenceModelClient) Capabilities() model.Capabilities { return workerTestModelCapabilities() }

func (c *sequenceModelClient) Prepare(_ context.Context, input model.PrepareInput) (model.PreparedRequest, error) {
	return model.PreparedRequest{
		Body: mustWorkerJSON(map[string]any{
			"model":        c.providerModelSlug,
			"messages":     input.Context.Messages,
			"tools":        input.Context.ToolSpecs,
			"tool_results": input.Context.ToolResults,
		}),
	}, nil
}

func (c *sequenceModelClient) Respond(_ context.Context, _ model.Request) (model.Response, error) {
	if c.calls >= len(c.responses) {
		return model.Response{}, errors.New("unexpected extra model call")
	}
	response := c.responses[c.calls]
	c.calls++
	return response, nil
}

func workerTestModelCapabilities() model.Capabilities {
	supportsTools := true
	return model.Capabilities{
		ContextWindowTokens: 128000,
		MaxOutputTokens:     new(8192),
		SupportsTools:       &supportsTools,
	}
}

func openWorkerIntegrationDB(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	pool := integrationdb.OpenMigratedPool(t, ctx, "../../../migrations")
	seedWorkerIntegrationDB(t, ctx, pool)
	return pool
}

func seedWorkerIntegrationDB(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	now := time.Date(2026, 4, 27, 0, 0, 0, 0, time.UTC)
	_, err := pool.Exec(ctx, `
		INSERT INTO users(id, display_name, created_at, updated_at)
		VALUES ($1, 'Worker Test User', $2, $2)
		ON CONFLICT (id) DO NOTHING
	`, workerTestUserID, now)
	require.NoError(t, err, "seed user")
	_, err = pool.Exec(ctx, `
		INSERT INTO orgs(id, name, idempotency_key, created_at, updated_at)
		VALUES ($1, 'Test Org', 'idem-test-org', $2, $2)
		ON CONFLICT (id) DO NOTHING
	`, workerTestOrgID, now)
	require.NoError(t, err, "seed org")
	workerTestMembershipID := workerTestID("org_membership_test")
	_, err = pool.Exec(ctx, `
		INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at)
		VALUES ($1, $2, 'Test Project', 'idem-test-project', $3, $3)
		ON CONFLICT (id) DO NOTHING
	`, workerTestProjectID, workerTestOrgID, now)
	require.NoError(t, err, "seed project")
	_, err = pool.Exec(ctx, `
		INSERT INTO user_emails(user_id, email, normalized_email, verified_at, is_primary, created_at, updated_at)
		VALUES ($1, 'worker-test@example.com', 'worker-test@example.com', $2, true, $2, $2)
		ON CONFLICT (user_id, normalized_email) DO NOTHING
	`, workerTestUserID, now)
	require.NoError(t, err, "seed user email")
	_, err = pool.Exec(ctx, `
		INSERT INTO org_memberships(id, org_id, user_id, role, created_at)
		VALUES ($1, $2, $3, 'admin', $4)
		ON CONFLICT (id) DO NOTHING
	`, workerTestMembershipID, workerTestOrgID, workerTestUserID, now)
	require.NoError(t, err, "seed org membership")
	_, err = pool.Exec(ctx, `
		INSERT INTO project_memberships(org_id, project_id, org_membership_id, role, created_at)
		VALUES ($1, $2, $3, 'operator', $4)
		ON CONFLICT (project_id, org_membership_id) DO NOTHING
	`, workerTestOrgID, workerTestProjectID, workerTestMembershipID, now)
	require.NoError(t, err, "seed project membership")
}

func createWorkerProject(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	projectID uuid.UUID,
	name string,
	idempotencyKey string,
	now time.Time,
) {
	t.Helper()
	_, err := pool.Exec(ctx, `
		INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $5)
		ON CONFLICT (id) DO NOTHING
	`, projectID, workerTestOrgID, name, idempotencyKey, now)
	require.NoError(t, err, "seed project %s", projectID)
	_, err = pool.Exec(ctx, `
		INSERT INTO project_memberships(org_id, project_id, org_membership_id, role, created_at)
		VALUES ($1, $2, $3, 'operator', $4)
		ON CONFLICT (project_id, org_membership_id) DO NOTHING
	`, workerTestOrgID, projectID, workerTestID("org_membership_test"), now)
	require.NoError(t, err, "seed project membership %s", projectID)
}

func createWorkerAgentWithUser(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	now time.Time,
) (uuid.UUID, uuid.UUID) {
	return createWorkerAgentWithTools(t, ctx, store, now)
}

func createWorkerAgentWithTools(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	now time.Time,
	tools ...string,
) (uuid.UUID, uuid.UUID) {
	permissions := make(map[string]string, len(tools))
	for _, name := range tools {
		permissions[name] = toolpermission.ModeAlwaysAllow
	}
	return createWorkerAgentWithToolPermissions(t, ctx, store, now, permissions)
}

func createWorkerAgentWithToolPermissions(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	now time.Time,
	permissionModes map[string]string,
) (uuid.UUID, uuid.UUID) {
	return createWorkerAgentWithToolPermissionsForProject(t, ctx, store, workerTestProjectID, now, permissionModes)
}

func createWorkerAgentWithToolPermissionsAndMachine(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	now time.Time,
	permissionModes map[string]string,
	machineName string,
) (uuid.UUID, uuid.UUID) {
	t.Helper()
	sourceYAML := "instruction: Help the user make progress.\nmodel:\n  provider_config: openai-prod\n  " +
		"name: worker-kernel-test\nmachine_sources:\n  - machine_name: " + machineName +
		"\n    cwd: /work\n"
	if len(permissionModes) > 0 {
		sourceYAML += "tools:\n"
		names := make([]string, 0, len(permissionModes))
		for name := range permissionModes {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			sourceYAML += "  " + name + ":\n    permission:\n      mode: " +
				permissionModes[name] + "\n      parameters: {}\n"
		}
	}
	return createWorkerAgentFromSource(t, ctx, store, workerTestProjectID, now, sourceYAML)
}

func createWorkerAgentWithProject(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	projectID uuid.UUID,
	now time.Time,
) (uuid.UUID, uuid.UUID) {
	return createWorkerAgentWithToolPermissionsForProject(t, ctx, store, projectID, now, nil)
}

func createWorkerAgentWithToolPermissionsForProject(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	projectID uuid.UUID,
	now time.Time,
	permissionModes map[string]string,
) (uuid.UUID, uuid.UUID) {
	t.Helper()
	sourceYAML := "instruction: Help the user make progress.\n" +
		"model:\n" +
		"  provider_config: openai-prod\n" +
		"  name: worker-kernel-test\n"
	if len(permissionModes) > 0 {
		sourceYAML += "tools:\n"
		names := make([]string, 0, len(permissionModes))
		for name := range permissionModes {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			sourceYAML += "  " + name + ":\n    permission:\n      mode: " +
				permissionModes[name] + "\n      parameters: {}\n"
		}
	}
	return createWorkerAgentFromSource(t, ctx, store, projectID, now, sourceYAML)
}

func createWorkerAgentFromSource(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	projectID uuid.UUID,
	now time.Time,
	sourceYAML string,
) (uuid.UUID, uuid.UUID) {
	t.Helper()
	compiled := compileWorkerAgentYAMLResolved(t, ctx, store, projectID, sourceYAML)
	config, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               projectID,
		Source:                  sourceYAML,
		SourceFormat:            "yaml",
		ConfiguredModelID:       parseWorkerConfiguredModelID(t, compiled),
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.NoError(t, err, "create worker test config")
	profile, err := store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
		ProjectID:       projectID,
		Name:            "Worker Kernel Test",
		CurrentConfigID: config.ID,
		IdempotencyKey:  "agent-" + now.Format(time.RFC3339Nano),
	})
	require.NoError(t, err, "create worker test agent")
	launch, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      projectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     workerTestUserPrincipal(workerTestUserID),
		IdempotencyKey: "launch-" + now.Format(time.RFC3339Nano),
	})
	require.NoError(t, err, "create agent")
	return launch.Agent.ID, workerTestUserID
}

func compileWorkerAgentYAMLResolved(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	projectID uuid.UUID,
	sourceYAML string,
) agentconfig.Result {
	t.Helper()
	source, err := agentconfig.ParseSource(agentconfig.SourceFormatYAML, []byte(sourceYAML))
	require.NoError(t, err, "parse worker test agent source")
	provider := storagefixture.EnsureModelProvider(t, ctx, store.Models(), store.Secrets(),
		storagefixture.ModelProviderInput{
			OrgID: workerTestOrgID, UserID: workerTestUserID, Name: source.Model.ProviderConfig,
		})
	configuredModel := storagefixture.EnsureModelAccess(t, ctx, store.Models(), projectID,
		storagefixture.DefaultModelInput(workerTestOrgID, provider.ID, source.Model.Name))
	compiled, err := agentconfig.Compile(agentconfig.SourceFormatYAML, []byte(sourceYAML), agentconfig.CompileOptions{
		ResolveModelSelection: func(
			providerConfigName string,
			configuredModelName string,
		) (agentconfig.ResolvedModelSelection, error) {
			return resolvedWorkerAgentConfigModel(configuredModel), nil
		},
		ResolveMachineName: func(machineName string) (uuid.UUID, error) {
			machineID, err := store.Execution().ResolveAgentConfigMachineName(ctx, projectID, machineName)
			if err != nil {
				return uuid.Nil, err
			}
			return machineID, nil
		},
	})
	require.NoError(t, err, "compile resolved worker test agent")
	return compiled
}

func resolvedWorkerAgentConfigModel(
	configuredModel modelstore.ConfiguredModelRecord,
) agentconfig.ResolvedModelSelection {
	supportsTools := configuredModel.SupportsTools
	return agentconfig.ResolvedModelSelection{ConfiguredModelID: configuredModel.ID, SupportsTools: &supportsTools}
}

func parseWorkerConfiguredModelID(t *testing.T, compiled agentconfig.Result) uuid.UUID {
	t.Helper()
	return compiled.Compiled.Model.ConfiguredModelID
}

func createWorkerInput(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	agentID, userID uuid.UUID,
	text string,
	now time.Time,
) uuid.UUID {
	t.Helper()
	return createWorkerInputWithDeliveryMode(t, ctx, store, agentID, userID, text, executionstore.DeliveryModeQueued, now)
}

func createWorkerInputWithProject(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	projectID, agentID, userID uuid.UUID,
	text string,
	now time.Time,
) uuid.UUID {
	t.Helper()
	return createWorkerInputWithProjectAndDeliveryMode(t, ctx, store, projectID, agentID, userID, text,
		executionstore.DeliveryModeQueued, now)
}

func createWorkerInputWithDeliveryMode(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	agentID, userID uuid.UUID,
	text string,
	deliveryMode executionstore.AgentInputDeliveryMode,
	now time.Time,
) uuid.UUID {
	t.Helper()
	return createWorkerInputWithProjectAndDeliveryMode(t, ctx, store, workerTestProjectID, agentID, userID, text,
		deliveryMode, now)
}

func createWorkerInputWithProjectAndDeliveryMode(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	projectID, agentID, userID uuid.UUID,
	text string,
	deliveryMode executionstore.AgentInputDeliveryMode,
	now time.Time,
) uuid.UUID {
	t.Helper()
	producer, err := executionstore.OmnaraActorParams(workerTestOrgID, workerTestUserPrincipal(userID))
	require.NoError(t, err, "omnara actor params")
	input, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      projectID,
		AgentID:        agentID,
		Actor:          producer,
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"` + text + `"}]`),
		DeliveryMode:   deliveryMode,
		IdempotencyKey: "input-" + agentID.String() + "-" + text,
	})
	require.NoError(t, err, "create input %s", text)
	return input.ID
}

func createWorkerExecutableMachine(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	now time.Time,
) executionstore.MachineRecord {
	t.Helper()
	machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          workerTestOrgID,
		DisplayName:    "worker-test-machine",
		IdempotencyKey: "worker-test-machine-" + now.Format(time.RFC3339Nano),
	})
	require.NoError(t, err, "create worker machine")
	_, _, err = store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          workerTestOrgID,
		ProjectID:      workerTestProjectID,
		MachineID:      machine.ID,
		IdempotencyKey: "worker-test-grant-" + now.Format(time.RFC3339Nano),
	})
	require.NoError(t, err, "grant worker machine")
	token, err := store.Execution().CreateBYOMachineDaemonToken(ctx, executionstore.CreateBYOMachineDaemonTokenInput{
		OrgID:     workerTestOrgID,
		MachineID: machine.ID,
		Name:      "worker test daemon",
	})
	require.NoError(t, err, "create worker daemon token")
	_, err = store.Execution().RegisterDaemonRuntimeWithReconciliation(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            workerTestOrgID,
		MachineID:        machine.ID,
		DaemonTokenID:    token.Record.ID,
		DaemonInstanceID: workerTestID("daemon-worker-runtime"),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     time.Hour,
	})
	require.NoError(t, err, "register worker daemon runtime")
	return machine
}

func assertAgentInputQueued(t *testing.T, ctx context.Context, pool *pgxpool.Pool, agentID, inputID uuid.UUID) {
	t.Helper()
	var state string
	var admittedEventID *uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
SELECT state, admitted_event_id
FROM agent_inputs
WHERE project_id = $1 AND agent_id = $2 AND id = $3
`, workerTestProjectID, agentID, inputID).
		Scan(&state, &admittedEventID), "query agent input")
	require.Equal(t, "received", state, "agent input %s", inputID)
	require.Nil(t, admittedEventID, "agent input %s", inputID)
}

func mustWorkerJSON(value any) json.RawMessage {
	body, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return body
}

func workerQuestionInput(questions ...interactionform.Question) json.RawMessage {
	return mustWorkerJSON(map[string]any{"questions": questions})
}

func workerQuestionResolution(answers ...interactionform.Answer) interactionform.Resolution {
	return interactionform.Resolution{Answers: answers}
}

func workerPermissionResolution(
	optionIndex int,
	text string,
) interactionform.Resolution {
	return workerQuestionResolution(interactionform.Answer{OptionIndices: []int{optionIndex}, Text: text})
}

func assertAgentInputAdmitted(t *testing.T, ctx context.Context, pool *pgxpool.Pool, agentID, inputID uuid.UUID) {
	t.Helper()
	var state string
	var admittedEventID *uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
SELECT state, admitted_event_id
FROM agent_inputs
WHERE project_id = $1 AND agent_id = $2 AND id = $3
`, workerTestProjectID, agentID, inputID).
		Scan(&state, &admittedEventID), "query agent input")
	require.Equal(t, "resolved", state, "agent input %s", inputID)
	require.NotNil(t, admittedEventID, "agent input %s", inputID)
}

func assertAgentInputCanceled(t *testing.T, ctx context.Context, pool *pgxpool.Pool, agentID, inputID uuid.UUID) {
	t.Helper()
	var state string
	var canceledAt *time.Time
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT state, canceled_at FROM agent_inputs WHERE project_id = $1 AND agent_id = $2 AND id = $3`,
		workerTestProjectID, agentID, inputID).
		Scan(&state, &canceledAt), "query agent input")
	require.Equal(t, "canceled", state, "agent input %s", inputID)
	require.NotNil(t, canceledAt, "agent input %s", inputID)
}

func assertTurnInputs(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	agentID, turnID uuid.UUID,
	want []uuid.UUID,
) {
	t.Helper()
	rows, err := pool.Query(ctx, `
SELECT event.agent_input_id
FROM agent_events event
JOIN agent_inputs input ON input.agent_id = event.agent_id
  AND input.id = event.agent_input_id
  AND input.input_kind = 'content'
WHERE input.project_id = $1
  AND event.agent_id = $2
  AND event.turn_id = $3
  AND event.is_opening_event
  AND event.event_kind = 'agent_input'
  AND event.agent_input_id IS NOT NULL
ORDER BY event.sequence
`, workerTestProjectID, agentID, turnID)
	require.NoError(t, err, "query turn inputs")
	defer rows.Close()
	got := make([]uuid.UUID, 0, len(want))
	for rows.Next() {
		var inputID uuid.UUID
		require.NoError(t, rows.Scan(&inputID), "scan turn input")
		got = append(got, inputID)
	}
	require.NoError(t, rows.Err(), "turn inputs rows")
	require.Len(t, got, len(want), "turn input count want %v", want)
	for i := range want {
		require.Equal(t, want[i], got[i], "turn inputs got %v want %v", got, want)
	}
}

func waitNoRuntimeLock(t *testing.T, ctx context.Context, pool *pgxpool.Pool, agentID uuid.UUID) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		count := runtimeLockCount(t, ctx, pool, agentID)
		if count == 0 {
			return
		}
		require.False(t, time.Now().After(deadline), "runtime lock count for %s = %d, want 0", agentID, count)
		select {
		case <-ctx.Done():
			t.Fatalf("context ended waiting for runtime lock cleanup: %v", ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func runtimeLockCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, agentID uuid.UUID) int {
	t.Helper()
	var count int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_runtime_locks runtime_lock
JOIN agents agent ON agent.id = runtime_lock.agent_id
WHERE agent.project_id = $1 AND runtime_lock.agent_id = $2
`, workerTestProjectID, agentID).
		Scan(&count), "count runtime locks")
	return count
}

func runtimeLockRenewedAt(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	projectID uuid.UUID,
	agentID uuid.UUID,
) time.Time {
	t.Helper()
	var renewalAt time.Time
	require.NoError(t, pool.QueryRow(ctx, `
SELECT runtime_lock.renewed_at
FROM agent_runtime_locks runtime_lock
JOIN agents agent ON agent.id = runtime_lock.agent_id
WHERE agent.project_id = $1 AND runtime_lock.agent_id = $2
`, projectID, agentID).Scan(&renewalAt), "query runtime lock renewal")
	return renewalAt
}

func waitRuntimeLockRenewalAfter(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	projectID uuid.UUID,
	agentID uuid.UUID,
	previous time.Time,
) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if runtimeLockRenewedAt(t, ctx, pool, projectID, agentID).After(previous) {
			return
		}
		require.False(t, time.Now().After(deadline), "runtime lock renewal for %s did not advance after %s", agentID,
			previous)
		select {
		case <-ctx.Done():
			t.Fatalf("context ended waiting for runtime lock renewal: %v", ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func assertWorkerWakeup(t *testing.T, ctx context.Context, pool *pgxpool.Pool, agentID uuid.UUID) {
	t.Helper()
	var count int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_wakeups wake
JOIN agents agent ON agent.id = wake.agent_id
WHERE agent.project_id = $1 AND wake.agent_id = $2
`, workerTestProjectID, agentID).
		Scan(&count), "count worker wakeups")
	require.Equal(t, 1, count, "wakeup count for %s", agentID)
}

func waitNoWorkerWakeup(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	agentID uuid.UUID,
) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var count int
		require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_wakeups wake
JOIN agents agent ON agent.id = wake.agent_id
WHERE agent.project_id = $1 AND wake.agent_id = $2
`, workerTestProjectID, agentID).
			Scan(&count), "count agent wakeups")
		if count == 0 {
			return
		}
		require.False(t, time.Now().After(deadline), "wakeup count for %s = %d, want 0", agentID, count)
		select {
		case <-ctx.Done():
			t.Fatalf("context ended waiting for wakeup cleanup: %v", ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func assertAssistantEventRecorded(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	agentID uuid.UUID,
	wantText string,
) uuid.UUID {
	t.Helper()
	rows, err := pool.Query(ctx, `
SELECT DISTINCT output.id
FROM agent_events event
JOIN model_outputs output
  ON output.agent_id = event.agent_id
 AND output.id = event.model_output_id
JOIN content_blocks block
  ON block.agent_id = output.agent_id
 AND block.owner_model_output_id = output.id
JOIN agents agent ON agent.id = event.agent_id
WHERE agent.project_id = $1
  AND event.agent_id = $2
  AND event.event_kind = 'model_output'
  AND block.block_kind = 'text'
  AND block.text_content = $3`, workerTestProjectID, agentID, wantText)
	require.NoError(t, err, "query assistant message")
	defer rows.Close()
	var outputIDs []uuid.UUID
	for rows.Next() {
		var outputID uuid.UUID
		require.NoError(t, rows.Scan(&outputID), "scan assistant message output id")
		outputIDs = append(outputIDs, outputID)
	}
	require.NoError(t, rows.Err(), "iterate assistant message output ids")
	require.Len(t, outputIDs, 1, "assistant message output count with text %q", wantText)
	return outputIDs[0]
}

func assertCompletedModelContext(t *testing.T, ctx context.Context, pool *pgxpool.Pool, agentID, outputID uuid.UUID) {
	t.Helper()
	var state string
	var linkedModelOutputID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
SELECT context.state,
       output.id
FROM model_call_contexts context
JOIN model_outputs output
  ON output.agent_id = context.agent_id
 AND output.model_call_context_id = context.id
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND output.id = $3`,
		workerTestProjectID,
		agentID,
		outputID,
	).Scan(&state, &linkedModelOutputID), "query completed model context")
	require.Equal(t, "succeeded", state, "model context state")
	require.Equal(t, outputID, linkedModelOutputID, "completed model context output")
}

func assertModelOutputUsage(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	agentID, outputID uuid.UUID,
	inputTokens, uncachedInputTokens, cacheReadTokens, cacheWriteTokens, outputTokens, reasoningTokens, totalTokens int,
) {
	t.Helper()
	var gotInput, gotUncachedInput, gotCacheRead, gotCacheWrite, gotOutput, gotReasoning, gotTotal int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT coalesce(context.input_tokens_total, 0),
	       coalesce(context.uncached_input_tokens, 0),
	       coalesce(context.cache_read_input_tokens, 0),
	       coalesce(context.cache_write_input_tokens, 0),
	       coalesce(context.output_tokens_total, 0),
	       coalesce(context.reasoning_output_tokens, 0),
	       coalesce(context.input_tokens_total, 0) + coalesce(context.output_tokens_total, 0)
FROM model_outputs output
JOIN model_call_contexts context
  ON context.agent_id = output.agent_id
 AND context.id = output.model_call_context_id
WHERE context.project_id = $1
  AND output.agent_id = $2
  AND output.id = $3
`,
		workerTestProjectID,
		agentID,
		outputID,
	).Scan(&gotInput, &gotUncachedInput, &gotCacheRead, &gotCacheWrite, &gotOutput, &gotReasoning,
		&gotTotal), "query model output usage")
	if gotInput != inputTokens || gotUncachedInput != uncachedInputTokens || gotCacheRead != cacheReadTokens ||
		gotCacheWrite != cacheWriteTokens ||
		gotOutput != outputTokens ||
		gotReasoning != reasoningTokens ||
		gotTotal != totalTokens {
		const usageMismatchFormat = "model output usage = input:%d uncached:%d cache_read:%d cache_write:%d " +
			"output:%d reasoning:%d total:%d, want input:%d uncached:%d cache_read:%d cache_write:%d " +
			"output:%d reasoning:%d total:%d"
		t.Fatalf(usageMismatchFormat, gotInput, gotUncachedInput, gotCacheRead, gotCacheWrite, gotOutput, gotReasoning,
			gotTotal, inputTokens, uncachedInputTokens, cacheReadTokens, cacheWriteTokens, outputTokens,
			reasoningTokens, totalTokens)
	}
}

func assertCompletedToolCall(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	agentID uuid.UUID,
	name, state string,
) {
	t.Helper()
	assertCompletedToolCallCount(t, ctx, pool, agentID, name, state, 1)
}

func assertCompletedToolCallCount(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	agentID uuid.UUID,
	name, state string,
	want int,
) {
	t.Helper()
	outcome := "succeeded"
	if state == "denied" {
		outcome = "denied"
	}
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*)
	FROM tool_call_read_projection tc
	JOIN tool_call_results result ON result.agent_id = tc.agent_id
  AND result.tool_call_id = tc.id
WHERE tc.project_id = $1
	  AND tc.agent_id = $2
	  AND tc.name = $3
	  AND tc.state = 'completed'
	  AND result.completed_at IS NOT NULL
	  AND result.outcome = $4
`, workerTestProjectID, agentID, name, outcome).Scan(&count), "query completed tool call")
	require.Equal(t, want, count, "completed %s tool calls in state %s", name, state)
}

func assertWaitingToolCall(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	agentID uuid.UUID,
	name string,
) {
	t.Helper()
	var count int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*)
FROM tool_call_read_projection call
WHERE call.project_id = $1
  AND call.agent_id = $2
  AND call.name = $3
  AND call.state = 'waiting'
`, workerTestProjectID, agentID, name).Scan(&count), "query waiting tool call")
	require.Equal(t, 1, count, "waiting %s", name)
}

func assertDeniedToolResultShape(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	agentID uuid.UUID,
	toolName, reason string,
	interactionID uuid.UUID,
) {
	t.Helper()
	var body json.RawMessage
	require.NoError(t, pool.QueryRow(ctx, `
SELECT block.structured_data
FROM tool_call_read_projection tc
JOIN tool_call_results result ON result.agent_id = tc.agent_id
  AND result.tool_call_id = tc.id
JOIN content_blocks block ON block.agent_id = result.agent_id
  AND block.owner_tool_call_result_id = result.id
  AND block.block_kind = 'structured_data'
WHERE tc.project_id = $1
  AND tc.agent_id = $2
	  AND tc.name = $3
	  AND tc.state = 'completed'
	  AND result.outcome = 'denied'
	ORDER BY result.completed_at DESC, block.ordinal
LIMIT 1
`, workerTestProjectID, agentID, toolName).Scan(&body), "query denied tool result")
	if interactionID != uuid.Nil && strings.Contains(string(body), interactionID.String()) ||
		strings.Contains(string(body), agentID.String()) ||
		strings.Contains(string(body), workerTestProjectID.String()) {
		t.Fatalf("denied tool result leaked internal ids: %s", body)
	}
	var decoded map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &decoded), "decode denied tool result %s", body)
	if len(decoded) != 1 || string(decoded["reason"]) != strconv.Quote(reason) {
		t.Fatalf("denied tool result = %s, want exactly the model-visible reason", body)
	}
}

func assertStructuredQuestionResultAnswers(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	agentID uuid.UUID,
	providerCallID string,
	answers []string,
) {
	t.Helper()
	var raw json.RawMessage
	require.NoError(t, pool.QueryRow(ctx, `
SELECT block.structured_data
FROM tool_call_read_projection tc
JOIN tool_call_results result ON result.agent_id = tc.agent_id
  AND result.tool_call_id = tc.id
JOIN content_blocks block ON block.agent_id = result.agent_id
  AND block.owner_tool_call_result_id = result.id
  AND block.block_kind = 'structured_data'
WHERE tc.project_id = $1
  AND tc.agent_id = $2
	  AND tc.provider_call_id = $3
	  AND tc.name = 'ask_question'
ORDER BY block.ordinal
LIMIT 1
	`, workerTestProjectID, agentID, providerCallID).Scan(&raw), "query structured question result output")
	var decoded struct {
		Answers []struct {
			QuestionIndex   int `json:"question_index"`
			SelectedOptions []struct {
				OptionIndex int    `json:"option_index"`
				Label       string `json:"label"`
			} `json:"selected_options"`
		} `json:"answers"`
	}
	require.NoError(t, json.Unmarshal(raw, &decoded), "decode structured question result output %s", raw)
	require.Len(t, decoded.Answers, len(answers), "structured question answers want %v", answers)
	for i, want := range answers {
		selected := decoded.Answers[i].SelectedOptions
		if decoded.Answers[i].QuestionIndex != i ||
			len(selected) != 1 ||
			selected[0].OptionIndex != 0 ||
			selected[0].Label != want {
			t.Fatalf("structured question answer %d = %v, want %q; output=%s", i, decoded.Answers[i].SelectedOptions,
				want, raw)
		}
	}
}

func assertNoMachineToolCallFailed(t *testing.T, ctx context.Context, pool *pgxpool.Pool, agentID uuid.UUID) {
	t.Helper()
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*)
FROM tool_call_read_projection tc
JOIN tool_call_results result ON result.agent_id = tc.agent_id
  AND result.tool_call_id = tc.id
JOIN content_blocks block ON block.agent_id = result.agent_id
  AND block.owner_tool_call_result_id = result.id
  AND block.block_kind = 'structured_data'
WHERE tc.project_id = $1
  AND tc.agent_id = $2
	  AND tc.name = 'run_command'
	  AND tc.state = 'completed'
	  AND block.structured_data->>'error_code' = 'no_active_agent_machine_binding'
`, workerTestProjectID, agentID).Scan(&count), "query no-machine tool call")
	require.Equal(t, 1, count, "no-machine failed run_command tool count")
}

func assertStartingProcessForTool(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	agentID uuid.UUID,
	toolName string,
) {
	t.Helper()
	var count int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*)
FROM processes process
JOIN tool_calls tool_call ON tool_call.agent_id = process.agent_id
  AND tool_call.id = process.tool_call_id
WHERE process.project_id = $1
  AND process.agent_id = $2
  AND tool_call.name = $3
  AND process.state IN ('queued', 'starting')
`, workerTestProjectID, agentID, toolName).
		Scan(&count), "query queued/starting process")
	require.Equal(t, 1, count, "queued/starting %s", toolName)
}

func assertOpenInteraction(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	agentID uuid.UUID,
	kind executionstore.AgentInteractionKind,
) executionstore.AgentInteractionRecord {
	t.Helper()
	records := assertOpenInteractions(t, ctx, store, agentID, kind, 1)
	return records[0]
}

func assertOpenInteractions(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	agentID uuid.UUID,
	kind executionstore.AgentInteractionKind,
	count int,
) []executionstore.AgentInteractionRecord {
	t.Helper()
	page, err := store.Execution().ListAgentInteractionsForAgent(ctx, executionstore.ListAgentInteractionsForAgentInput{
		ProjectID: workerTestProjectID,
		AgentID:   agentID,
		State:     executionstore.AgentInteractionStateOpen,
		Limit:     100,
	})
	require.NoError(t, err, "list open interactions")
	filtered := make([]executionstore.AgentInteractionRecord, 0, len(page.Interactions))
	for _, record := range page.Interactions {
		if record.InteractionKind == kind {
			filtered = append(filtered, record)
		}
	}
	require.Len(t, filtered, count, "expected open %s interactions, got all=%+v", kind, page.Interactions)
	return filtered
}

func assertNoOpenInteractions(t *testing.T, ctx context.Context, store *storage.Store, agentID uuid.UUID) {
	t.Helper()
	page, err := store.Execution().ListAgentInteractionsForAgent(ctx, executionstore.ListAgentInteractionsForAgentInput{
		ProjectID: workerTestProjectID,
		AgentID:   agentID,
		State:     executionstore.AgentInteractionStateOpen,
		Limit:     100,
	})
	require.NoError(t, err, "list open interactions")
	require.Len(t, page.Interactions, 0, "expected no open interactions")
}

type workerResolutionFaultTx struct {
	pgx.Tx
	armed     *atomic.Bool
	lost      *atomic.Bool
	resolving chan context.Context
	proceed   <-chan struct{}
}

func (tx workerResolutionFaultTx) Commit(ctx context.Context) error {
	if err := tx.Tx.Commit(ctx); err != nil {
		return err
	}
	if tx.armed.CompareAndSwap(true, false) {
		tx.lost.Store(true)
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (tx workerResolutionFaultTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if tx.lost.CompareAndSwap(true, false) {
		tx.resolving <- ctx
		select {
		case <-ctx.Done():
			return workerResolutionErrorRow{err: ctx.Err()}
		case <-tx.proceed:
		}
	}
	return tx.Tx.QueryRow(ctx, sql, args...)
}

type workerResolutionErrorRow struct{ err error }

func (r workerResolutionErrorRow) Scan(...any) error { return r.err }

func TestWorkerShutdownPreservesIndependentResolutionTimeout(t *testing.T) {
	for _, mode := range []string{"resolved", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			pool := openWorkerIntegrationDB(t, ctx)
			store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
			now := time.Date(2026, 5, 16, 21, 30, 0, 0, time.UTC)
			agentID, userID := createWorkerAgentWithUser(t, ctx, store, now)
			createWorkerInput(t, ctx, store, agentID, userID, "finish during shutdown", now.Add(time.Second))
			modelClient := drainingModelClient{
				fixedModelClient: fixedModelClient{providerModelSlug: "worker-kernel-test", text: "committed before shutdown"},
				responding:       make(chan struct{}, 1), release: make(chan struct{}),
			}
			var armed, lost atomic.Bool
			resolving := make(chan context.Context, 1)
			proceed := make(chan struct{})
			store.Execution().IntegrationWrapTransactions(func(tx pgx.Tx) pgx.Tx {
				return workerResolutionFaultTx{Tx: tx, armed: &armed, lost: &lost, resolving: resolving, proceed: proceed}
			})
			worker := NewWorker(store.Execution(), kernel.AgentExecutor{
				Store: store, ModelResolver: liveWorkerTestModelResolver(store, modelClient),
			}, Options{RuntimeLockLeaseDuration: 15 * time.Second, Capacity: 1, ControlSubscriber: noopControlSubscriber{}})
			executionCtx, cancelExecution := context.WithCancel(ctx)
			defer cancelExecution()
			drain := make(chan struct{})
			done := make(chan error, 1)
			go func() { done <- worker.Run(executionCtx, drain) }()
			select {
			case <-modelClient.responding:
			case <-time.After(3 * time.Second):
				t.Fatal("worker did not start model execution")
			}
			armed.Store(true)
			close(modelClient.release)
			var resolutionCtx context.Context
			select {
			case resolutionCtx = <-resolving:
			case <-time.After(3 * time.Second):
				t.Fatal("worker did not reach automatic store resolution")
			}
			close(drain)
			require.NoError(t, resolutionCtx.Err())
			deadline, bounded := resolutionCtx.Deadline()
			require.True(t, bounded)
			require.WithinDuration(t, time.Now().Add(10*time.Second), deadline, time.Second)
			select {
			case <-done:
				t.Fatal("worker exited with unresolved completion")
			case <-time.After(25 * time.Millisecond):
			}
			cancelExecution()
			require.NoError(t, resolutionCtx.Err())
			if mode == "resolved" {
				close(proceed)
			}
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(15 * time.Second):
				t.Fatal("resolution exceeded its cleanup timeout")
			}
			if mode == "timeout" {
				require.ErrorIs(t, resolutionCtx.Err(), context.DeadlineExceeded)
			}
			outputID := assertAssistantEventRecorded(t, ctx, pool, agentID, "committed before shutdown")
			assertCompletedModelContext(t, ctx, pool, agentID, outputID)
			waitNoRuntimeLock(t, ctx, pool, agentID)
		})
	}
}

type leaseLossSearch struct {
	started chan context.Context
}

func (s *leaseLossSearch) Search(ctx context.Context, _ webaccess.SearchRequest) (webaccess.SearchResponse, error) {
	s.started <- ctx
	<-ctx.Done()
	return webaccess.SearchResponse{}, ctx.Err()
}

type blockedFollowupTrace struct {
	armed   atomic.Bool
	blocked chan struct{}
	unblock <-chan struct{}
}

func (tr *blockedFollowupTrace) TraceQueryStart(
	ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData,
) context.Context {
	if strings.Contains(data.SQL, "name: ListActiveProcesses ") && tr.armed.CompareAndSwap(true, false) {
		close(tr.blocked)
		<-tr.unblock
	}
	return ctx
}

func (*blockedFollowupTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type exhaustedToolRenewalStore struct {
	*executionstore.Store
	mode      string
	blocked   <-chan struct{}
	exhausted chan struct{}
}

func (s *exhaustedToolRenewalStore) ClaimNextAgentWork(
	ctx context.Context, input executionstore.ClaimNextAgentWorkInput,
) (executionstore.ClaimedAgentWork, bool, error) {
	claim, found, err := s.Store.ClaimNextAgentWork(ctx, input)
	claim.LocalLeaseBudgetStartedAt = time.Now().Add(-9 * time.Second)
	return claim, found, err
}

func (s *exhaustedToolRenewalStore) RenewAgentRuntimeLock(
	ctx context.Context, _, _, _ uuid.UUID, _ time.Duration,
) (executionstore.AgentRuntimeLockRenewal, error) {
	defer close(s.exhausted)
	<-s.blocked
	if s.mode == "inactive" {
		return executionstore.AgentRuntimeLockRenewal{}, storeerr.ErrRuntimeLockInactive
	}
	<-ctx.Done()
	return executionstore.AgentRuntimeLockRenewal{}, ctx.Err()
}

func TestWorkerLeaseLossCancelsAsyncToolDuringBlockedFollowup(t *testing.T) {
	for _, mode := range []string{"timeout", "inactive"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			pool := openWorkerIntegrationDB(t, ctx)
			blocked, unblock := make(chan struct{}), make(chan struct{})
			defer close(unblock)
			trace := &blockedFollowupTrace{blocked: blocked, unblock: unblock}
			config := pool.Config()
			config.ConnConfig.Tracer = trace
			tracedPool, err := pgxpool.NewWithConfig(ctx, config)
			require.NoError(t, err)
			t.Cleanup(tracedPool.Close)
			store := storage.NewStore(tracedPool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
			now := time.Now()
			agentID, userID := createWorkerAgentWithTools(t, ctx, store, now, "web_search", "list_processes")
			createWorkerInput(t, ctx, store, agentID, userID, "search then list processes", now)
			client := &sequenceModelClient{providerModelSlug: "worker-kernel-test", responses: []model.Response{{
				ID: "async-followup", StopReason: model.StopReasonToolUse,
				Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
					{ID: "async", Name: "web_search", Input: json.RawMessage(`{"query":"test"}`)},
					{ID: "followup", Name: "list_processes", Input: json.RawMessage(`{}`)},
				}),
			}}}
			search := &leaseLossSearch{started: make(chan context.Context, 1)}
			executor := kernel.AgentExecutor{Store: store, ModelResolver: liveWorkerTestModelResolver(store, client),
				ToolExecutor: tools.Executor{Store: store, WebSearch: search}}
			modelWorker := NewWorker(store.Execution(), executor, Options{RuntimeLockLeaseDuration: time.Minute, Capacity: 1})
			worked, err := modelWorker.RunOnce(ctx)
			require.NoError(t, err)
			require.True(t, worked)
			trace.armed.Store(true)
			renewal := &exhaustedToolRenewalStore{Store: store.Execution(), mode: mode,
				blocked: blocked, exhausted: make(chan struct{})}
			worker := NewWorker(renewal, executor, Options{RuntimeLockLeaseDuration: 15 * time.Second, Capacity: 1})
			done := integrationdb.RunAsyncError(func() error { _, err := worker.RunOnce(ctx); return err })
			var asyncCtx context.Context
			select {
			case asyncCtx = <-search.started:
			case err := <-done:
				t.Fatalf("worker returned before async tool started: %v", err)
			case <-time.After(15 * time.Second):
				t.Fatal("async tool did not start")
			}
			select {
			case <-renewal.exhausted:
			case <-time.After(15 * time.Second):
				t.Fatal("renewal did not run out while the follow-up dispatch was blocked")
			}
			select {
			case <-asyncCtx.Done():
			case <-time.After(250 * time.Millisecond):
				t.Fatal("lease loss did not promptly cancel the running async tool")
			}
			select {
			case <-done:
				t.Fatal("follow-up dispatch returned before its barrier was released")
			default:
			}
			unblock <- struct{}{}
			require.Error(t, integrationdb.Await(t, done, "worker after lease loss"))
			worker.retained.Wait()
		})
	}
}

type drainingModelClient struct {
	fixedModelClient
	responding chan struct{}
	release    chan struct{}
}

func (c drainingModelClient) Respond(ctx context.Context, request model.Request) (model.Response, error) {
	select {
	case c.responding <- struct{}{}:
	default:
	}
	select {
	case <-c.release:
		return c.fixedModelClient.Respond(ctx, request)
	case <-ctx.Done():
		return model.Response{}, ctx.Err()
	}
}

func (c fixedModelClient) Project(ctx context.Context, input model.PrepareInput) (model.PreparedRequest, error) {
	return c.Prepare(ctx, input)
}

func (c *sequenceModelClient) Project(ctx context.Context, input model.PrepareInput) (model.PreparedRequest, error) {
	return c.Prepare(ctx, input)
}
