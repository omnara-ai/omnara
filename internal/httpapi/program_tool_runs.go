package httpapi

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

const (
	defaultProgramToolCapacity     = 64
	defaultProgramToolPendingLimit = 1024
	programToolRecoveryInterval    = 10 * time.Second
	programToolRecoveryBatch       = 64
	// programToolShutdownGrace is how long shutdown lets running calls finish before
	// canceling them, which can leave an external action's outcome unknown.
	programToolShutdownGrace = 5 * time.Second
)

type programToolRun struct {
	done chan struct{}
	stop context.CancelFunc
}

var stoppedProgramToolRun = func() *programToolRun {
	run := &programToolRun{done: make(chan struct{}), stop: func() {}}
	close(run.done)
	return run
}()

type programToolRuns struct {
	mu      sync.Mutex
	closing bool
	// shutdown is closed with closing, waking runs that are waiting for capacity.
	shutdown chan struct{}
	running  sync.WaitGroup
	active   map[uuid.UUID]*programToolRun
	slots    chan struct{}
	pending  chan struct{}
}

func (r *programToolRuns) admit() bool {
	if r.closed() {
		return false
	}
	if r.pending == nil {
		return true
	}
	select {
	case r.pending <- struct{}{}:
		return true
	default:
		return false
	}
}

func (r *programToolRuns) leave() {
	if r.pending != nil {
		<-r.pending
	}
}

// acquire waits for capacity to execute a call. A run still waiting when the server starts
// shutting down never executes, even if a finishing call frees its slot during the grace
// window: its call stays unclaimed for another server to run.
func (r *programToolRuns) acquire(ctx context.Context, abandoned <-chan struct{}) bool {
	if r.slots == nil {
		return r.enter()
	}
	select {
	case r.slots <- struct{}{}:
	case <-r.shutdownSignal():
		return false
	case <-abandoned:
		return false
	case <-ctx.Done():
		return false
	}
	if !r.enter() {
		r.release()
		return false
	}
	return true
}

func (r *programToolRuns) tryAcquire() bool {
	if r.slots == nil {
		return r.enter()
	}
	select {
	case r.slots <- struct{}{}:
	default:
		return false
	}
	if !r.enter() {
		r.release()
		return false
	}
	return true
}

// enter decides whether a run that has capacity may execute. It is ordered against close, so
// every run either entered before shutdown began, and is drained, or never executes.
func (r *programToolRuns) enter() bool {
	return !r.closed()
}

func (r *programToolRuns) shutdownSignal() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.shutdown == nil {
		r.shutdown = make(chan struct{})
		if r.closing {
			close(r.shutdown)
		}
	}
	return r.shutdown
}

func (r *programToolRuns) release() {
	if r.slots != nil {
		<-r.slots
	}
}

func (r *programToolRuns) free(limit int) int {
	if r.slots == nil {
		return limit
	}
	return min(limit, cap(r.slots)-len(r.slots))
}

func (r *programToolRuns) begin(parent context.Context, id uuid.UUID) (*programToolRun, context.Context, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closing {
		return nil, nil, false
	}
	if run, ok := r.active[id]; ok {
		return run, nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	run := &programToolRun{done: make(chan struct{}), stop: cancel}
	if r.active == nil {
		r.active = map[uuid.UUID]*programToolRun{}
	}
	r.active[id] = run
	r.running.Add(1)
	return run, ctx, true
}

func (r *programToolRuns) end(id uuid.UUID, run *programToolRun) {
	r.mu.Lock()
	if r.active[id] == run {
		delete(r.active, id)
	}
	r.mu.Unlock()
	run.stop()
	close(run.done)
	r.running.Done()
}

func (r *programToolRuns) runs(id uuid.UUID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.active[id]
	return ok
}

// close stops new calls and runs from starting here, including runs waiting for capacity;
// runs already executing continue.
func (r *programToolRuns) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closing {
		return
	}
	r.closing = true
	if r.shutdown != nil {
		close(r.shutdown)
	}
}

func (r *programToolRuns) closed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closing
}

// drain waits up to grace for the runs already going to finish on their own. It reports
// whether they all did.
func (r *programToolRuns) drain(timer clock.Clock, grace time.Duration) bool {
	done := make(chan struct{})
	go func() {
		r.running.Wait()
		close(done)
	}()
	wait := timer.Timer(grace)
	defer wait.Stop()
	select {
	case <-done:
		return true
	case <-wait.C:
		return false
	}
}

func (r *programToolRuns) stop() {
	r.close()
	r.running.Wait()
}

func (s *Server) runProgramToolCall(ref executionstore.ProgramToolCallRef, abandoned <-chan struct{}) *programToolRun {
	run, _ := s.startProgramToolRun(ref, abandoned, false)
	return run
}

func (s *Server) recoverProgramToolCall(ref executionstore.ProgramToolCallRef) bool {
	if s.programToolRuns.runs(ref.ToolCallID) {
		return true
	}
	if !s.programToolRuns.tryAcquire() {
		return false
	}
	if _, started := s.startProgramToolRun(ref, nil, true); !started {
		s.programToolRuns.release()
	}
	return true
}

func (s *Server) startProgramToolRun(
	ref executionstore.ProgramToolCallRef, abandoned <-chan struct{}, acquired bool,
) (*programToolRun, bool) {
	run, ctx, started := s.programToolRuns.begin(s.daemonHub.ctx, ref.ToolCallID)
	if run == nil {
		return stoppedProgramToolRun, false
	}
	if !started {
		return run, false
	}
	go func() {
		defer s.programToolRuns.end(ref.ToolCallID, run)
		log := s.log.With("agent_id", ref.AgentID, "tool_call_id", ref.ToolCallID)
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Error("program tool call panicked", "panic", recovered)
			}
		}()
		var startDelay time.Duration
		if !acquired {
			waitStarted := s.timer.Now()
			s.programToolMetrics.StartWaiting()
			if !s.programToolRuns.acquire(ctx, abandoned) {
				s.programToolMetrics.StopWaiting()
				return
			}
			startDelay = s.timer.Since(waitStarted)
			s.programToolMetrics.RecordStartDelay(startDelay)
		}
		defer s.programToolRuns.release()
		s.executeProgramToolCall(ctx, run.stop, ref, startDelay)
	}()
	return run, true
}

func (s *Server) executeProgramToolCall(
	ctx context.Context, cancel context.CancelFunc, ref executionstore.ProgramToolCallRef, startDelay time.Duration,
) {
	log := s.log.With("agent_id", ref.AgentID, "tool_call_id", ref.ToolCallID)
	ref.ClaimID = uuid.New()
	claim, found, err := s.store.Execution().ClaimProgramToolCall(ctx, ref, programToolCallLease)
	if err != nil || !found {
		if err != nil && ctx.Err() == nil {
			log.Error("claim program tool call", "error", err)
		}
		return
	}
	started := s.timer.Now()
	phase := programToolPhaseName(claim.Phase)
	ctx, event := logent.ProgramToolCallExecution(logpkg.WithLogger(ctx, s.log), claim, phase, startDelay)
	defer event.Done(context.WithoutCancel(ctx))
	var lost atomic.Bool
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		ticker := time.NewTicker(programToolCallLease / 3)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			attemptCtx, cancelAttempt := context.WithTimeout(ctx, programToolCallLease/3)
			err := s.store.Execution().RenewProgramToolCallClaim(attemptCtx, ref, programToolCallLease)
			cancelAttempt()
			switch {
			case err == nil, ctx.Err() != nil:
			case programToolClaimGone(err):
				lost.Store(true)
				cancel()
				return
			default:
				log.Warn("renew program tool call claim", "error", err)
			}
		}
	}()
	scope := tools.NewAsyncExecutionScope(nil)
	report, err := s.programToolExecutor.RunProgramToolCall(tools.WithAsyncExecutionScope(ctx, scope), claim,
		programToolCallLease)
	scope.Seal()
	<-scope.Done()
	interrupted := ctx.Err() != nil
	// The executor notes its own failures to save a result or hand an interrupted call back,
	// including an async handler's, since a caller may have joined them with the cancellation
	// that interrupted the phase. The phase's own error is a failure only if it wasn't
	// interrupted.
	failure := report.Failure()
	switch {
	case err == nil, errors.Is(err, context.Canceled):
	case programToolAuthorityLost(err):
		lost.Store(true)
	case !interrupted:
		failure = errors.Join(failure, err)
	}
	cancel()
	<-renewed
	committed, ok := report.Result()
	result := programToolExecutionResult(committed, ok, failure, lost.Load() || report.Lost(), interrupted)
	s.programToolMetrics.RecordExecution(programToolMetricName(claim.Name), claim.Type, phase, result,
		s.timer.Since(started))
	logent.ProgramToolCallExecutionResult(ctx, result, failure)
}

type programToolDriver struct {
	server   *Server
	interval time.Duration
	wakeups  chan struct{}
	cancel   context.CancelFunc
	done     chan struct{}
}

func (s *Server) startProgramToolDriver() {
	interval := s.programToolRecoveryInterval
	if interval <= 0 {
		interval = programToolRecoveryInterval
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &programToolDriver{server: s, interval: interval, wakeups: make(chan struct{}, 1), cancel: cancel,
		done: make(chan struct{})}
	s.programToolDriver = d
	go d.loop(ctx)
}

func (d *programToolDriver) wake() {
	if d == nil {
		return
	}
	select {
	case d.wakeups <- struct{}{}:
	default:
	}
}

func (d *programToolDriver) close() {
	if d == nil {
		return
	}
	d.cancel()
	<-d.done
}

func (d *programToolDriver) loop(ctx context.Context) {
	defer close(d.done)
	for {
		d.recover(ctx)
		timer := d.server.timer.Timer(d.interval + rand.N(d.interval/4+1))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-d.wakeups:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (d *programToolDriver) recover(ctx context.Context) {
	s := d.server
	limit := s.programToolRuns.free(programToolRecoveryBatch)
	if limit == 0 {
		return
	}
	refs, err := s.store.Execution().ListRunnableProgramToolCalls(ctx, limit)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("list runnable program tool calls", "error", err)
		}
		return
	}
	for _, ref := range refs {
		//nolint:contextcheck // the run outlives the poll
		if !s.recoverProgramToolCall(ref) {
			return
		}
	}
}
