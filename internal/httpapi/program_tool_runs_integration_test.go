//go:build integration

package httpapi

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestDaemonSocketProgramToolCallsShareOnePendingLimit(t *testing.T) {
	t.Parallel()
	const limit = 4
	f := newDaemonProgramToolCallFixture(t, func(*storage.Store) Option { return WithProgramToolPendingLimit(limit) })
	f.acceptProcess(t)
	ctx := t.Context()
	blocked, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = blocked.Rollback(context.WithoutCancel(ctx)) }()
	_, err = blocked.Exec(ctx, `LOCK TABLE processes IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)

	first, second := f.socket(), f.socket()
	offer := func(socket *daemonSocket, key string) daemonprotocol.ToolCallOffer {
		t.Helper()
		offer := programToolOffer(f.process.ProcessID, key, toolcatalog.ToolNameStorageList, `{}`)
		offer.OfferID = key
		require.NoError(t, socket.handleToolCallOffer(ctx, daemonprotocol.Message{ToolCallOffer: &offer}))
		return offer
	}
	admitted := map[*daemonSocket][]string{}
	for i := range limit {
		socket := first
		if i%2 == 1 {
			socket = second
		}
		key := "admitted-" + strconv.Itoa(i)
		offer(socket, key)
		admitted[socket] = append(admitted[socket], key)
	}
	require.Len(t, f.server.programToolRuns.pending, limit)
	for _, socket := range []*daemonSocket{first, second} {
		over := offer(socket, "over")
		refused := nextToolCallReport(t, socket)
		require.Equal(t, over.OfferID, refused.OfferID)
		require.Equal(t, daemonprotocol.AckStatusTransientError, refused.AckStatus)
		require.Equal(t, daemonprotocol.ErrorCodeToolCallLimitReached, refused.ErrorCode)
		socket.workMu.Lock()
		active := socket.toolCallsActive
		socket.workMu.Unlock()
		require.Less(t, active, daemonToolCallLimit, "each connection is far under its own limit")
	}

	require.NoError(t, blocked.Rollback(ctx))
	for socket, keys := range admitted {
		answered := map[string]bool{}
		for range keys {
			report := nextToolCallReport(t, socket)
			require.Equal(t, daemonprotocol.ProgramToolCallStateCompleted, report.State, "%+v", report)
			answered[report.OfferID] = true
		}
		require.Len(t, answered, len(keys))
		socket.toolCallsDone.Wait()
	}
	require.Empty(t, f.server.programToolRuns.pending, "a finished call frees its place")
	offer(first, "room")
	require.Equal(t, daemonprotocol.ProgramToolCallStateCompleted, nextToolCallReport(t, first).State)
	first.toolCallsDone.Wait()
}

type heldProgramToolExecutor struct {
	started  chan struct{}
	release  chan struct{}
	cleaned  atomic.Bool
	canceled atomic.Bool
}

func (*heldProgramToolExecutor) PrepareProgramMCPConnections(
	context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, string,
) (tools.ProgramMCPReadiness, error) {
	return tools.ProgramMCPReadiness{}, nil
}

func (e *heldProgramToolExecutor) RunProgramToolCall(
	ctx context.Context, _ executionstore.ProgramToolCallClaim, _ time.Duration,
) (*tools.ProgramPhaseReport, error) {
	reservation, err := tools.ReserveAsyncExecution(ctx)
	if err != nil {
		return nil, err
	}
	reservation.Start()
	go func() {
		defer reservation.Done(nil)
		close(e.started)
		<-ctx.Done()
		e.canceled.Store(true)
		<-e.release
		e.cleaned.Store(true)
	}()
	return &tools.ProgramPhaseReport{}, nil
}

func TestServerCloseJoinsProgramToolRunsAndTheirCleanup(t *testing.T) {
	t.Parallel()
	executor := &heldProgramToolExecutor{started: make(chan struct{}), release: make(chan struct{})}
	f := newDaemonProgramToolCallFixture(t,
		func(*storage.Store) Option { return WithProgramToolExecutor(executor) },
		func(*storage.Store) Option { return withProgramToolShutdownGrace(50 * time.Millisecond) })
	f.acceptProcess(t)
	socket := f.socket()
	socketCtx, disconnect := context.WithCancel(t.Context())
	defer func() {
		disconnect()
		socket.toolCallsDone.Wait()
	}()
	offer := programToolOffer(f.process.ProcessID, "held", toolcatalog.ToolNameStorageList, `{}`)
	require.NoError(t, socket.handleToolCallOffer(socketCtx, daemonprotocol.Message{ToolCallOffer: &offer}))
	select {
	case <-executor.started:
	case <-time.After(15 * time.Second):
		t.Fatal("the call never ran")
	}

	closed := make(chan struct{})
	go func() {
		f.server.Close()
		close(closed)
	}()
	require.Eventually(t, executor.canceled.Load, 5*time.Second, time.Millisecond,
		"closing cancels a run still going after the grace window")
	select {
	case <-closed:
		t.Fatal("the server closed before its run's cleanup ended")
	case <-time.After(200 * time.Millisecond):
	}
	close(executor.release)
	select {
	case <-closed:
	case <-time.After(15 * time.Second):
		t.Fatal("the server did not close")
	}
	require.True(t, executor.cleaned.Load(), "the cleanup ended before the server closed")
	f.server.programToolRuns.mu.Lock()
	active := len(f.server.programToolRuns.active)
	f.server.programToolRuns.mu.Unlock()
	require.Zero(t, active)
	_, _, started := f.server.programToolRuns.begin(t.Context(), uuid.New())
	require.False(t, started, "a closed server starts no runs")
}

// finishingProgramToolExecutor runs a call that ends when released, unless it is canceled first.
type finishingProgramToolExecutor struct {
	started  chan struct{}
	release  chan struct{}
	canceled atomic.Bool
	runs     atomic.Int32
}

func (*finishingProgramToolExecutor) PrepareProgramMCPConnections(
	context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, string,
) (tools.ProgramMCPReadiness, error) {
	return tools.ProgramMCPReadiness{}, nil
}

func (e *finishingProgramToolExecutor) RunProgramToolCall(
	ctx context.Context, _ executionstore.ProgramToolCallClaim, _ time.Duration,
) (*tools.ProgramPhaseReport, error) {
	if e.runs.Add(1) > 1 {
		return &tools.ProgramPhaseReport{}, nil
	}
	close(e.started)
	select {
	case <-e.release:
	case <-ctx.Done():
		e.canceled.Store(true)
	}
	return &tools.ProgramPhaseReport{}, nil
}

func TestServerCloseLetsRunningProgramToolCallsFinish(t *testing.T) {
	t.Parallel()
	executor := &finishingProgramToolExecutor{started: make(chan struct{}), release: make(chan struct{})}
	f := newDaemonProgramToolCallFixture(t,
		func(*storage.Store) Option { return WithProgramToolExecutor(executor) },
		func(*storage.Store) Option { return withProgramToolShutdownGrace(time.Minute) })
	f.acceptProcess(t)
	socket := f.socket()
	socketCtx, disconnect := context.WithCancel(t.Context())
	defer func() {
		disconnect()
		socket.toolCallsDone.Wait()
	}()
	offer := programToolOffer(f.process.ProcessID, "finishing", toolcatalog.ToolNameStorageList, `{}`)
	require.NoError(t, socket.handleToolCallOffer(socketCtx, daemonprotocol.Message{ToolCallOffer: &offer}))
	select {
	case <-executor.started:
	case <-time.After(15 * time.Second):
		t.Fatal("the call never ran")
	}

	closed := make(chan struct{})
	go func() {
		f.server.Close()
		close(closed)
	}()
	require.Eventually(t, f.server.programToolRuns.closed, 5*time.Second, time.Millisecond)
	late := f.socket()
	next := programToolOffer(f.process.ProcessID, "late", toolcatalog.ToolNameStorageList, `{}`)
	require.NoError(t, late.handleToolCallOffer(socketCtx, daemonprotocol.Message{ToolCallOffer: &next}))
	refused := nextToolCallReport(t, late)
	require.Equal(t, daemonprotocol.AckStatusTransientError, refused.AckStatus, "%+v", refused)
	require.Equal(t, daemonprotocol.ErrorCodeToolCallNotReady, refused.ErrorCode,
		"a closing server refuses new calls so they retry elsewhere")
	late.toolCallsDone.Wait()
	select {
	case <-closed:
		t.Fatal("the server closed before its running call finished")
	case <-time.After(200 * time.Millisecond):
	}
	require.False(t, executor.canceled.Load(), "a running call is not canceled inside the grace window")
	close(executor.release)
	select {
	case <-closed:
	case <-time.After(15 * time.Second):
		t.Fatal("the server did not close once its call finished")
	}
	require.False(t, executor.canceled.Load())
}

func TestServerCloseNeverStartsCallsWaitingForCapacity(t *testing.T) {
	t.Parallel()
	executor := &finishingProgramToolExecutor{started: make(chan struct{}), release: make(chan struct{})}
	f := newDaemonProgramToolCallFixture(t,
		func(*storage.Store) Option { return WithProgramToolExecutor(executor) },
		func(*storage.Store) Option { return WithProgramToolCapacity(1) },
		func(*storage.Store) Option { return withProgramToolShutdownGrace(time.Minute) })
	f.acceptProcess(t)
	socket := f.socket()
	socketCtx, disconnect := context.WithCancel(t.Context())
	defer func() {
		disconnect()
		socket.toolCallsDone.Wait()
	}()
	offer := func(key string) daemonprotocol.ToolCallOffer {
		t.Helper()
		offer := programToolOffer(f.process.ProcessID, key, toolcatalog.ToolNameStorageList, `{}`)
		require.NoError(t, socket.handleToolCallOffer(socketCtx, daemonprotocol.Message{ToolCallOffer: &offer}))
		return offer
	}
	offer("executing")
	select {
	case <-executor.started:
	case <-time.After(15 * time.Second):
		t.Fatal("the first call never ran")
	}
	queued := offer("queued")
	runs := &f.server.programToolRuns
	require.Eventually(t, func() bool {
		runs.mu.Lock()
		defer runs.mu.Unlock()
		return len(runs.active) == 2
	}, 15*time.Second, time.Millisecond, "the second call waits for the only slot")

	closed := make(chan struct{})
	go func() {
		f.server.Close()
		close(closed)
	}()
	require.Eventually(t, runs.closed, 5*time.Second, time.Millisecond)
	close(executor.release)
	select {
	case <-closed:
	case <-time.After(15 * time.Second):
		t.Fatal("the server did not close once its executing call finished")
	}
	require.False(t, executor.canceled.Load(), "the executing call finished inside the grace window")
	require.Equal(t, int32(1), executor.runs.Load(), "the slot freed during the grace window started nothing")
	var state string
	var claim *uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT state, program_claim_id FROM tool_calls
 WHERE agent_id=$1 AND caller='program' AND provider_call_id=$2`, f.process.AgentUUID, queued.Key).Scan(&state, &claim))
	require.Equal(t, "awaiting_authorization", state)
	require.Nil(t, claim, "the queued call stays unclaimed for another server to run")
}
