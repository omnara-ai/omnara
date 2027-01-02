package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/errutil"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/harness/kernel"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/observability/metrics"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

type AgentWorkExecutor interface {
	ExecuteModelWork(context.Context, kernel.ModelWorkExecution) error
	ExecuteToolWork(context.Context, kernel.ToolWorkExecution) error
}

type Store interface {
	ClaimNextAgentWork(
		context.Context,
		executionstore.ClaimNextAgentWorkInput,
	) (executionstore.ClaimedAgentWork, bool, error)
	ReleaseAgentRuntimeLock(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error
	RenewAgentRuntimeLock(
		context.Context,
		uuid.UUID,
		uuid.UUID,
		uuid.UUID,
		time.Duration,
	) (executionstore.AgentRuntimeLockRenewal, error)
}

type Worker struct {
	metrics                  *metrics.WorkerRecorder
	modelCallMetrics         *metrics.ModelCallRecorder
	store                    Store
	executor                 AgentWorkExecutor
	log                      *slog.Logger
	workerProcessID          uuid.UUID
	controlSubscriber        notifications.WorkerControlSubscriber
	runtimeLockLeaseDuration time.Duration
	capacity                 int
	claimConcurrency         int
	executionFailures        atomic.Int64
	asyncToolLimiter         *tools.AsyncExecutionLimiter
	activeMu                 sync.Mutex
	active                   map[uuid.UUID]*activeRuntime
	retained                 sync.WaitGroup
}

type Options struct {
	Metrics                  *metrics.WorkerRecorder
	ModelCallMetrics         *metrics.ModelCallRecorder
	Log                      *slog.Logger
	RuntimeLockLeaseDuration time.Duration
	Capacity                 int
	ClaimConcurrency         int
	AsyncToolCapacity        int
	ControlSubscriber        notifications.WorkerControlSubscriber
}

type activeRuntime struct {
	completion      executionstore.StepCompletion
	agentID         uuid.UUID
	cancel          context.CancelFunc
	cancelRequested atomic.Bool
	renewalFailed   atomic.Bool
}

const (
	defaultAsyncToolCapacity = 32
	defaultClaimConcurrency  = 4
	minIdleClaimDelay        = 50 * time.Millisecond
	maxIdleClaimDelay        = time.Second
	initialRunLoopRetryDelay = 250 * time.Millisecond
	maxRunLoopRetryDelay     = 30 * time.Second
)

var errRuntimeCancelRequested = errors.New("runtime cancel requested")

func NewWorker(store Store, executor AgentWorkExecutor, opts Options) *Worker {
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	if opts.RuntimeLockLeaseDuration <= 0 {
		opts.RuntimeLockLeaseDuration = executionpolicy.DefaultLeaseDuration
	}
	if opts.Capacity <= 0 {
		opts.Capacity = 4
	}
	if opts.ClaimConcurrency <= 0 {
		opts.ClaimConcurrency = defaultClaimConcurrency
	}
	if opts.AsyncToolCapacity <= 0 {
		opts.AsyncToolCapacity = defaultAsyncToolCapacity
	}
	return &Worker{
		metrics:                  opts.Metrics,
		modelCallMetrics:         opts.ModelCallMetrics,
		store:                    store,
		executor:                 executor,
		log:                      log,
		workerProcessID:          uuid.New(),
		controlSubscriber:        opts.ControlSubscriber,
		runtimeLockLeaseDuration: opts.RuntimeLockLeaseDuration,
		capacity:                 opts.Capacity,
		claimConcurrency:         min(opts.ClaimConcurrency, opts.Capacity),
		asyncToolLimiter:         tools.NewAsyncExecutionLimiter(opts.AsyncToolCapacity),
		active:                   make(map[uuid.UUID]*activeRuntime),
	}
}

func (w *Worker) Run(ctx context.Context, drain <-chan struct{}) error {
	ctx = logpkg.WithLogger(ctx, w.log)
	controlSubscription, err := w.subscribeWorkerControl(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = controlSubscription.Unsubscribe() }()
	claimCtx, stopClaiming := context.WithCancel(ctx)
	defer stopClaiming()
	slots := make(chan struct{}, w.capacity)
	w.metrics.RecordSlots(w.capacity, func() int { return len(slots) })
	var claimers, executions sync.WaitGroup
	for range w.claimConcurrency {
		claimers.Add(1)
		go func() {
			defer claimers.Done()
			w.claimLoop(claimCtx, ctx, slots, &executions)
		}()
	}
	select {
	case <-drain:
	case <-ctx.Done():
	}
	stopClaiming()
	claimers.Wait()
	executions.Wait()
	w.retained.Wait()
	return ctx.Err()
}

func (w *Worker) subscribeWorkerControl(ctx context.Context) (notifications.Subscription, error) {
	if w.controlSubscriber == nil {
		return nil, errors.New("worker control subscriber is required")
	}
	return w.controlSubscriber.SubscribeWorkerControl(ctx, w.workerProcessID, w.handleWorkerControl)
}

func (w *Worker) claimLoop(
	claimCtx, executionCtx context.Context,
	slots chan struct{},
	executions *sync.WaitGroup,
) {
	idleDelay := minIdleClaimDelay
	failures := 0
	for {
		select {
		case slots <- struct{}{}:
		case <-claimCtx.Done():
			return
		}
		if claimCtx.Err() != nil {
			<-slots
			return
		}
		loopCtx, event := logent.WorkerLoop(executionCtx, w.workerProcessID)
		now := time.Now().UTC()
		claim, handled, err := w.claimNext(logpkg.WithEvent(claimCtx, event))
		if err == nil && handled && claim.Kind != executionstore.AgentWorkNone {
			failures = 0
			idleDelay = minIdleClaimDelay
			executions.Add(1)
			go func() {
				defer executions.Done()
				defer func() { <-slots }()
				err := w.executeClaimedWorkRecovering(loopCtx, claim, now)
				w.finishLoop(executionCtx, loopCtx, event, true, err)
				w.throttleAfterExecution(claimCtx, err)
			}()
			continue
		}
		<-slots
		w.finishLoop(claimCtx, loopCtx, event, handled, err)
		if claimCtx.Err() != nil {
			return
		}
		var delay time.Duration
		var deferred *executionstore.ClaimDeferredError
		switch {
		case errors.As(err, &deferred):
			failures = 0
			idleDelay = minIdleClaimDelay
			continue
		case isRecoverableRunOnceError(err):
			failures = 0
			idleDelay = minIdleClaimDelay
			delay = initialRunLoopRetryDelay
		case err != nil:
			delay = runLoopRetryDelay(failures)
			failures++
		case handled:
			failures = 0
			idleDelay = minIdleClaimDelay
			continue
		default:
			failures = 0
			delay = idleDelay
			idleDelay = min(idleDelay*2, maxIdleClaimDelay)
		}
		if !waitForDelay(claimCtx, delay) {
			return
		}
	}
}

func (w *Worker) finishLoop(ctx, loopCtx context.Context, event *logpkg.Event, worked bool, err error) {
	logent.WorkerLoopResult(loopCtx, worked, err)
	recoverable := isRecoverableRunOnceError(err)
	if recoverable {
		logent.WorkerLoopRecoverableTurnRace(loopCtx, err)
	}
	if err != nil && !recoverable && !(ctx.Err() != nil && errutil.OnlyMatches(err, context.Canceled)) {
		logpkg.Error(loopCtx, err)
	}
	event.Done(loopCtx)
}

func (w *Worker) throttleAfterExecution(ctx context.Context, err error) {
	switch {
	case err == nil || ctx.Err() != nil:
		w.executionFailures.Store(0)
	case isRecoverableRunOnceError(err):
		w.executionFailures.Store(0)
		waitForDelay(ctx, initialRunLoopRetryDelay)
	default:
		waitForDelay(ctx, runLoopRetryDelay(int(w.executionFailures.Add(1)-1)))
	}
}

func (w *Worker) claimNext(ctx context.Context) (claim executionstore.ClaimedAgentWork, handled bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			claim, handled, err = executionstore.ClaimedAgentWork{}, false, panicError("worker claim", recovered)
		}
	}()
	claim, handled, err = w.store.ClaimNextAgentWork(
		ctx,
		executionstore.ClaimNextAgentWorkInput{
			DatabaseTools:   tools.PlanDatabaseTool,
			WorkerProcessID: w.workerProcessID,
			LeaseDuration:   w.runtimeLockLeaseDuration,
		},
	)
	var deferred *executionstore.ClaimDeferredError
	if errors.As(err, &deferred) {
		w.metrics.RecordClaimDeferral()
		w.log.ErrorContext(ctx, "agent claim deferred", "project_id", deferred.ProjectID,
			"agent_id", deferred.AgentID, "error", deferred.Cause)
	}
	if errors.Is(err, storeerr.ErrNoClaimableAgentWakeup) {
		return executionstore.ClaimedAgentWork{}, false, nil
	}
	if err != nil {
		return executionstore.ClaimedAgentWork{}, false, err
	}
	return claim, handled, nil
}

func (w *Worker) executeClaimedWorkRecovering(
	ctx context.Context,
	claim executionstore.ClaimedAgentWork,
	now time.Time,
) (err error) {
	defer w.metrics.StartExecution()()
	defer func() {
		if recovered := recover(); recovered != nil {
			err = panicError("worker iteration", recovered)
		}
	}()
	return w.executeClaimedWork(ctx, claim, now)
}

func (w *Worker) executeClaimedWork(
	ctx context.Context,
	claim executionstore.ClaimedAgentWork,
	now time.Time,
) error {
	if claim.StepDisposition == executionstore.StepFinished {
		return nil
	}
	runtime := claim.RuntimeLock
	projectID, agentID := claim.ProjectID, claim.AgentID
	logent.AgentWorkScope(ctx, claim.OrgID, claim.ProjectID, claim.AgentID)
	logent.RuntimeLock(ctx, runtime)
	ctx = route.WithModelCallMetrics(ctx, w.modelCallMetrics)
	leaseBudgetStartedAt := claim.LocalLeaseBudgetStartedAt
	turnCtx, active, stopRenewal, err := w.startRuntimeRenewal(
		ctx,
		projectID,
		agentID,
		runtime,
		leaseBudgetStartedAt,
	)
	if err != nil {
		finalizeCtx, cancelFinalize := w.finalizeContext(ctx)
		defer cancelFinalize()
		if releaseErr := w.releaseRuntime(finalizeCtx, projectID, agentID, claim.RootAgentID,
			runtime.ID); releaseErr != nil && !errors.Is(releaseErr, storeerr.ErrRuntimeLockInactive) {
			return releaseErr
		}
		if errors.Is(err, errRuntimeCancelRequested) {
			return nil
		}
		return err
	}
	if claim.Kind == executionstore.AgentWorkModel && claim.Model.AdmittedInputTurn.Turn.ID != uuid.Nil {
		logent.AdmittedAgentInputTurn(ctx, claim.Model.AdmittedInputTurn)
	}
	asyncScope := tools.NewAsyncExecutionScope(w.asyncToolLimiter)
	executionCtx := tools.WithAsyncExecutionScope(turnCtx, asyncScope)
	disposition, err := w.executeWorkStep(executionCtx, claim, now, &active.completion)
	asyncScope.Seal()
	if asyncScope.Started() {
		w.retainRuntimeUntilAsyncCompletion(ctx, projectID, agentID, claim.RootAgentID, runtime.ID, asyncScope, stopRenewal)
		return runtimeExecutionError(err, active)
	}
	if disposition == executionstore.StepFinished || disposition == executionstore.StepTransferred {
		stopRenewal()
		return err
	}
	if err == nil {
		err = turnCtx.Err()
	}
	stopRenewal()
	finalizeCtx, cancelFinalize := w.finalizeContext(ctx)
	defer cancelFinalize()
	err = runtimeExecutionError(err, active)
	if releaseErr := w.releaseRuntime(finalizeCtx, projectID, agentID, claim.RootAgentID, runtime.ID); releaseErr != nil &&
		err == nil {
		err = releaseErr
	}
	return err
}

func (w *Worker) retainRuntimeUntilAsyncCompletion(
	ctx context.Context,
	projectID, agentID, rootID, runtimeLockID uuid.UUID,
	scope *tools.AsyncExecutionScope,
	stopRenewal func(),
) {
	w.retained.Add(1)
	go func() {
		defer w.retained.Done()
		defer w.recoverPanic(
			"retained agent runtime cleanup panicked",
			"agent_id",
			agentID,
		)
		<-scope.Done()
		stopRenewal()
		finalizeCtx, cancelFinalize := w.finalizeContext(ctx)
		defer cancelFinalize()
		if err := scope.Err(); err != nil {
			logpkg.Error(finalizeCtx, err)
		}
		if err := w.releaseRuntime(finalizeCtx, projectID, agentID, rootID, runtimeLockID); err != nil &&
			!errors.Is(err, storeerr.ErrRuntimeLockInactive) {
			logpkg.Error(finalizeCtx, err)
		}
	}()
}

func (w *Worker) executeWork(ctx context.Context, claim executionstore.ClaimedAgentWork, now time.Time) error {
	_, err := w.executeWorkStep(ctx, claim, now, nil)
	return err
}

func (w *Worker) executeWorkStep(
	ctx context.Context, claim executionstore.ClaimedAgentWork, now time.Time, completion *executionstore.StepCompletion,
) (disposition executionstore.StepDisposition, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = panicError("agent work", recovered)
		}
	}()
	switch claim.Kind {
	case executionstore.AgentWorkModel:
		input := kernel.ModelWorkExecution{
			Completion: completion,
			Prepared:   claim.Model.Prepared, RootAgentID: claim.RootAgentID,
			Kind:                     claim.Model.Kind,
			OrgID:                    claim.OrgID,
			ProjectID:                claim.ProjectID,
			AgentID:                  claim.AgentID,
			ModelCallContextID:       claim.Model.ModelCallContextID,
			SourceModelCallContextID: claim.Model.SourceModelCallContextID,
			SourceModelOutputID:      claim.Model.SourceModelOutputID,
			TurnID:                   claim.Model.TurnID,
			InputIDs:                 claim.Model.InputIDs,
			OpeningEventSequence:     claim.Model.OpeningEventSequence,
			RuntimeLockID:            claim.RuntimeLock.ID,
			Now:                      now,
		}
		if executor, ok := w.executor.(interface {
			ExecuteModelWorkStep(context.Context, kernel.ModelWorkExecution) (executionstore.StepDisposition, error)
		}); ok {
			return executor.ExecuteModelWorkStep(ctx, input)
		}
		return executionstore.StepRetained, w.executor.ExecuteModelWork(ctx, input)
	case executionstore.AgentWorkTool:
		input := kernel.ToolWorkExecution{
			RootAgentID:        claim.RootAgentID,
			Completion:         completion,
			Prepared:           claim.Tool.Prepared,
			ProjectID:          claim.ProjectID,
			AgentID:            claim.AgentID,
			TurnID:             claim.Tool.TurnID,
			ModelCallContextID: claim.Tool.ModelCallContextID,
			ModelOutputID:      claim.Tool.ModelOutputID,
			SourceEventID:      claim.Tool.SourceEventID,
			RuntimeLockID:      claim.RuntimeLock.ID,
			Now:                now,
		}
		if executor, ok := w.executor.(interface {
			ExecuteToolWorkStep(context.Context, kernel.ToolWorkExecution) (executionstore.StepDisposition, error)
		}); ok {
			return executor.ExecuteToolWorkStep(ctx, input)
		}
		return executionstore.StepRetained, w.executor.ExecuteToolWork(ctx, input)
	default:
		return executionstore.StepRetained, fmt.Errorf("unsupported agent work kind %d", claim.Kind)
	}
}

func (w *Worker) handleWorkerControl(_ context.Context, message notifications.WorkerControl) {
	defer w.recoverPanic("worker control handler panicked")
	switch message.Kind {
	case notifications.WorkerControlKindCancel:
		if message.Cancel == nil {
			return
		}
		w.handleWorkerControlCancel(*message.Cancel)
	}
}

func (w *Worker) handleWorkerControlCancel(message notifications.WorkerControlCancel) {
	if message.RuntimeLockID == uuid.Nil {
		return
	}
	w.activeMu.Lock()
	active, ok := w.active[message.RuntimeLockID]
	w.activeMu.Unlock()
	if ok && message.AgentID == active.agentID {
		active.cancelRequested.Store(true)
		active.cancel()
	}
}

func (w *Worker) registerActiveRuntime(
	agentID uuid.UUID,
	runtime executionstore.AgentRuntimeLockRecord,
	cancel context.CancelFunc,
) (*activeRuntime, func()) {
	active := &activeRuntime{agentID: agentID, cancel: cancel}
	w.activeMu.Lock()
	w.active[runtime.ID] = active
	w.activeMu.Unlock()
	return active, func() {
		w.activeMu.Lock()
		delete(w.active, runtime.ID)
		w.activeMu.Unlock()
	}
}

func (w *Worker) finalizeContext(parent context.Context) (context.Context, context.CancelFunc) {
	timeout := w.runtimeLockLeaseDuration / 3
	if timeout < 5*time.Second {
		timeout = 5 * time.Second
	}
	if timeout > 30*time.Second {
		timeout = 30 * time.Second
	}
	return context.WithTimeout(context.WithoutCancel(parent), timeout)
}

func (w *Worker) startRuntimeRenewal(
	ctx context.Context,
	projectID, agentID uuid.UUID,
	runtime executionstore.AgentRuntimeLockRecord,
	leaseBudgetStartedAt time.Time,
) (context.Context, *activeRuntime, func(), error) {
	turnCtx, cancelTurn := context.WithCancel(ctx)
	active, unregister := w.registerActiveRuntime(
		agentID,
		runtime,
		cancelTurn,
	)
	renewalCutoff := runtimeRenewalCutoff(leaseBudgetStartedAt, w.runtimeLockLeaseDuration)
	if leaseBudgetStartedAt.IsZero() || !time.Now().Before(renewalCutoff) {
		var err error
		renewalCutoff, err = w.renewRuntimeUntil(
			turnCtx,
			projectID,
			agentID,
			runtime.ID,
			runtimeRenewalCutoff(time.Now(), w.runtimeLockLeaseDuration),
		)
		if err != nil {
			if errors.Is(err, errRuntimeCancelRequested) ||
				(errors.Is(err, context.Canceled) && active.cancelRequested.Load()) {
				err = errRuntimeCancelRequested
			}
			unregister()
			cancelTurn()
			return nil, nil, nil, err
		}
	}
	renewalCtx, cancelRenewal := context.WithCancel(turnCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer w.recoverRuntimeRenewalPanic(
			active,
			cancelTurn,
			agentID,
			runtime.ID,
		)
		for {
			delay := runtimeRenewalWait(renewalCutoff, w.runtimeLockLeaseDuration)
			timer := time.NewTimer(delay)
			select {
			case <-renewalCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}

			cutoff, err := w.renewRuntimeUntil(
				renewalCtx,
				projectID,
				agentID,
				runtime.ID,
				renewalCutoff,
			)
			if err == nil {
				renewalCutoff = cutoff
				continue
			}

			switch {
			case errors.Is(err, errRuntimeCancelRequested):
				active.cancelRequested.Store(true)
				cancelTurn()
				return
			case errors.Is(err, storeerr.ErrRuntimeLockInactive):
				active.completion.LeaseLost(func() { active.renewalFailed.Store(true); cancelTurn() })
				return
			case renewalCtx.Err() != nil:
				return
			}

			active.completion.LeaseLost(func() { active.renewalFailed.Store(true); cancelTurn() })
			return
		}
	}()
	return turnCtx, active, func() {
		cancelRenewal()
		cancelTurn()
		<-done
		unregister()
	}, nil
}

func (w *Worker) renewRuntimeUntil(
	ctx context.Context,
	projectID, agentID, runtimeID uuid.UUID,
	cutoff time.Time,
) (time.Time, error) {
	for attempt := 0; ; attempt++ {
		attemptCtx, cancelAttempt := context.WithDeadline(ctx, cutoff)
		renewal, err := w.renewRuntime(attemptCtx, projectID, agentID, runtimeID)
		cancelAttempt()
		if err == nil {
			return runtimeRenewalCutoff(renewal.LocalLeaseBudgetStartedAt, w.runtimeLockLeaseDuration), nil
		}
		if errors.Is(err, errRuntimeCancelRequested) ||
			errors.Is(err, storeerr.ErrRuntimeLockInactive) ||
			ctx.Err() != nil {
			return time.Time{}, err
		}

		logent.RuntimeRenewalFailed(ctx, err)
		remaining := time.Until(cutoff)
		if remaining <= 0 {
			return time.Time{}, err
		}
		delay := runtimeRenewalRetryDelay(attempt)
		if delay > remaining {
			delay = remaining
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return time.Time{}, ctx.Err()
		case <-timer.C:
		}
	}
}

func runtimeRenewalCutoff(grantedAt time.Time, leaseDuration time.Duration) time.Time {
	return grantedAt.Add(leaseDuration - leaseDuration/3)
}

func runtimeRenewalWait(cutoff time.Time, leaseDuration time.Duration) time.Duration {
	remaining := time.Until(cutoff)
	if remaining <= 0 {
		return 0
	}
	return runtimeRenewalDelay(leaseDuration, remaining/2)
}

func (w *Worker) renewRuntime(
	ctx context.Context,
	projectID, agentID, runtimeID uuid.UUID,
) (executionstore.AgentRuntimeLockRenewal, error) {
	renewal, err := w.store.RenewAgentRuntimeLock(
		ctx,
		projectID,
		agentID,
		runtimeID,
		w.runtimeLockLeaseDuration,
	)
	if err != nil {
		return executionstore.AgentRuntimeLockRenewal{}, err
	}
	if renewal.RuntimeLock.CancelRequestedAt != nil {
		return renewal, errRuntimeCancelRequested
	}
	return renewal, nil
}

func runtimeRenewalDelay(leaseDuration, maximum time.Duration) time.Duration {
	base := leaseDuration / 3
	jitter := base * 15 / 100
	lower := base - jitter
	upper := min(base+jitter, maximum)
	if upper <= lower {
		return upper
	}
	return lower + time.Duration(rand.Int64N(int64(upper-lower)+1))
}

func runtimeRenewalRetryDelay(attempt int) time.Duration {
	delay := 250 * time.Millisecond
	for range min(attempt, 5) {
		delay *= 2
	}
	if delay > 5*time.Second {
		delay = 5 * time.Second
	}
	jitter := delay * 15 / 100
	return delay - jitter + time.Duration(rand.Int64N(int64(2*jitter)+1))
}

func runLoopRetryDelay(failures int) time.Duration {
	delay := initialRunLoopRetryDelay
	for range min(failures, 7) {
		delay *= 2
	}
	if delay > maxRunLoopRetryDelay {
		delay = maxRunLoopRetryDelay
	}
	jitter := delay * 15 / 100
	return delay - jitter + time.Duration(rand.Int64N(int64(2*jitter)+1))
}

func waitForDelay(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func panicError(operation string, recovered any) error {
	return fmt.Errorf("%s panicked: %v\n%s", operation, recovered, debug.Stack())
}

func (w *Worker) recoverPanic(message string, attributes ...any) {
	recovered := recover()
	if recovered == nil {
		return
	}
	attributes = append(
		attributes,
		"error",
		recovered,
		"stack",
		string(debug.Stack()),
	)
	w.log.Error(message, attributes...)
}

func (w *Worker) recoverRuntimeRenewalPanic(
	active *activeRuntime,
	cancelTurn context.CancelFunc,
	agentID, runtimeID uuid.UUID,
) {
	recovered := recover()
	if recovered == nil {
		return
	}
	w.log.Error(
		"runtime lock renewal panicked",
		"agent_id",
		agentID,
		"runtime_lock_id",
		runtimeID,
		"error",
		recovered,
		"stack",
		string(debug.Stack()),
	)
	active.renewalFailed.Store(true)
	cancelTurn()
}

func isRecoverableRunOnceError(err error) bool {
	var deferred *executionstore.ClaimDeferredError
	return errors.As(err, &deferred) || errors.Is(err, storeerr.ErrAgentNotAdvanceable) ||
		errors.Is(err, storeerr.ErrDaemonRuntimeUnregistered) ||
		errors.Is(err, storeerr.ErrRuntimeLockInactive) ||
		errors.Is(err, storeerr.ErrStateTransitionConflict)
}

func runtimeExecutionError(err error, active *activeRuntime) error {
	if errors.Is(err, context.Canceled) && active.cancelRequested.Load() {
		return nil
	}
	if errors.Is(err, context.Canceled) && active.renewalFailed.Load() {
		return storeerr.ErrRuntimeLockInactive
	}
	return err
}

func (w *Worker) releaseRuntime(ctx context.Context, projectID, agentID, rootID, runtimeID uuid.UUID) error {
	if store, ok := w.store.(interface {
		ReleaseAgentRuntimeLockForStep(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) error
	}); ok {
		return store.ReleaseAgentRuntimeLockForStep(ctx, projectID, agentID, rootID, runtimeID)
	}
	return w.store.ReleaseAgentRuntimeLock(ctx, projectID, agentID, runtimeID)
}
