package httpapi

import (
	"context"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProgramToolRunsShareOneCapacity(t *testing.T) {
	t.Parallel()
	server := &Server{}
	WithProgramToolCapacity(2)(server)
	runs := &server.programToolRuns
	ctx := t.Context()
	require.True(t, runs.acquire(ctx, nil))
	require.True(t, runs.acquire(ctx, nil))

	waiting := make(chan bool, 1)
	go func() { waiting <- runs.acquire(ctx, nil) }()
	select {
	case <-waiting:
		t.Fatal("a third run started over the capacity")
	case <-time.After(50 * time.Millisecond):
	}
	runs.release()
	require.True(t, <-waiting, "a waiting run starts when one finishes")

	stopped, cancel := context.WithCancel(ctx)
	cancel()
	require.False(t, runs.acquire(stopped, nil), "a run stops waiting when the server shuts down")

	unbounded := &programToolRuns{}
	for range 100 {
		require.True(t, unbounded.acquire(ctx, nil))
	}
	unbounded.release()
}

func TestProgramToolRunsRunACallOnceAtATime(t *testing.T) {
	t.Parallel()
	runs := &programToolRuns{slots: make(chan struct{}, 1)}
	id := uuid.New()
	first, ctx, started := runs.begin(t.Context(), id)
	require.True(t, started)
	require.True(t, runs.runs(id))
	again, _, started := runs.begin(t.Context(), id)
	require.False(t, started, "a call already running here is not run again")
	require.Same(t, first, again)

	require.Equal(t, 1, runs.free(64))
	require.True(t, runs.tryAcquire())
	require.Zero(t, runs.free(64))
	require.False(t, runs.tryAcquire(), "the recovery poll never waits for capacity")
	runs.release()

	first.stop()
	require.Error(t, ctx.Err(), "stopping a run cancels it")
	runs.end(id, first)
	<-first.done
	require.False(t, runs.runs(id))
	next, _, started := runs.begin(t.Context(), id)
	require.True(t, started, "a call can run again once its last run ended")
	runs.end(id, next)

	runs.stop()
	closed, _, started := runs.begin(t.Context(), uuid.New())
	require.Nil(t, closed, "a closing server starts no runs")
	require.False(t, started)
}

func TestProgramToolRunsBoundPendingCalls(t *testing.T) {
	t.Parallel()
	server := &Server{}
	WithProgramToolPendingLimit(2)(server)
	runs := &server.programToolRuns
	require.True(t, runs.admit())
	require.True(t, runs.admit())
	require.False(t, runs.admit(), "a call over the limit is refused, not queued")
	runs.leave()
	require.True(t, runs.admit(), "a finished call frees its place")

	unbounded := &programToolRuns{}
	for range 100 {
		require.True(t, unbounded.admit())
	}
}

func TestProgramToolRunsStopWaitsForEveryRun(t *testing.T) {
	t.Parallel()
	runs := &programToolRuns{}
	id := uuid.New()
	run, _, started := runs.begin(t.Context(), id)
	require.True(t, started)
	stopped := make(chan struct{})
	go func() {
		runs.stop()
		close(stopped)
	}()
	require.Eventually(t, func() bool {
		runs.mu.Lock()
		defer runs.mu.Unlock()
		return runs.closing
	}, 5*time.Second, time.Millisecond)
	closed, _, started := runs.begin(t.Context(), uuid.New())
	require.Nil(t, closed, "stopping refuses new runs at once")
	require.False(t, started)
	select {
	case <-stopped:
		t.Fatal("stop returned while a run was still going")
	case <-time.After(100 * time.Millisecond):
	}
	runs.end(id, run)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not return once the run ended")
	}
}

func TestDaemonSocketHubCloseWaitsForItsSockets(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	hub := &daemonSocketHub{ctx: ctx, cancel: cancel, byMachine: map[uuid.UUID]*daemonSocket{},
		byRuntime: map[uuid.UUID]*daemonSocket{}}
	socket := newTestDaemonSocket(t, &daemonSocket{machineID: uuid.New(), runtimeID: uuid.New()})
	require.True(t, hub.register(socket))
	closed := make(chan struct{})
	go func() {
		hub.Close()
		close(closed)
	}()
	select {
	case <-socket.done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not close the registered socket")
	}
	select {
	case <-closed:
		t.Fatal("the hub closed while a socket was still serving")
	case <-time.After(100 * time.Millisecond):
	}
	late := newTestDaemonSocket(t, &daemonSocket{machineID: uuid.New(), runtimeID: uuid.New()})
	require.False(t, hub.register(late), "a closing hub admits no socket")
	hub.unregister(socket)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the hub did not close once its socket ended")
	}
}

func TestDaemonSocketHubRegisterRacingWithCloseNeverStrandsASocket(t *testing.T) {
	t.Parallel()
	for range 64 {
		ctx, cancel := context.WithCancel(t.Context())
		hub := &daemonSocketHub{ctx: ctx, cancel: cancel, byMachine: map[uuid.UUID]*daemonSocket{},
			byRuntime: map[uuid.UUID]*daemonSocket{}}
		socket := newTestDaemonSocket(t, &daemonSocket{machineID: uuid.New(), runtimeID: uuid.New()})

		hub.mu.Lock()
		admitted := make(chan bool, 1)
		closed := make(chan struct{})
		go func() {
			admitted <- hub.register(socket)
		}()
		go func() {
			hub.Close()
			close(closed)
		}()
		hub.mu.Unlock()

		if <-admitted {
			select {
			case <-socket.done:
			case <-time.After(5 * time.Second):
				t.Fatal("admitted socket was missed by Close snapshot")
			}
			hub.unregister(socket)
		} else {
			hub.mu.RLock()
			_, inMachine := hub.byMachine[socket.machineID]
			_, inRuntime := hub.byRuntime[socket.runtimeID]
			hub.mu.RUnlock()
			require.False(t, inMachine)
			require.False(t, inRuntime)
		}
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("Close deadlocked waiting for a socket")
		}
	}
}

func TestProgramToolRunsDrainWaitsOnlyForTheGraceWindow(t *testing.T) {
	t.Parallel()
	runs := &programToolRuns{pending: make(chan struct{}, 4)}
	id := uuid.New()
	run, _, started := runs.begin(t.Context(), id)
	require.True(t, started)
	runs.close()
	require.False(t, runs.admit(), "a closing server takes no new calls")
	closed, _, started := runs.begin(t.Context(), uuid.New())
	require.Nil(t, closed, "a closing server starts no runs")
	require.False(t, started)

	timer := clock.NewMock()
	drained := make(chan bool, 1)
	go func() { drained <- runs.drain(timer, time.Minute) }()
	timer.Add(30 * time.Second)
	select {
	case <-drained:
		t.Fatal("drain returned before the run finished or the grace window ended")
	case <-time.After(50 * time.Millisecond):
	}
	runs.end(id, run)
	select {
	case finished := <-drained:
		require.True(t, finished, "a run that finishes inside the window is not canceled")
	case <-time.After(5 * time.Second):
		t.Fatal("drain did not return once the run ended")
	}

	held := &programToolRuns{}
	held.running.Add(1)
	defer held.running.Done()
	go func() { drained <- held.drain(timer, time.Minute) }()
	require.Eventually(t, func() bool {
		timer.Add(time.Minute)
		return len(drained) == 1
	}, 5*time.Second, time.Millisecond)
	require.False(t, <-drained, "drain gives up when the grace window ends")
}

func TestProgramToolRunsWaitingForCapacityNeverStartAfterShutdownBegins(t *testing.T) {
	t.Parallel()
	runs := &programToolRuns{slots: make(chan struct{}, 1)}
	require.True(t, runs.acquire(t.Context(), nil), "the executing call holds the only slot")
	queued := make(chan bool, 1)
	go func() { queued <- runs.acquire(t.Context(), nil) }()
	require.Eventually(t, func() bool {
		runs.mu.Lock()
		defer runs.mu.Unlock()
		return runs.shutdown != nil
	}, 5*time.Second, time.Millisecond, "the queued run is waiting")

	runs.close()
	select {
	case entered := <-queued:
		require.False(t, entered, "a run waiting for capacity at shutdown never executes")
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not wake the queued run")
	}
	runs.release()
	require.False(t, runs.acquire(t.Context(), nil), "a freed slot does not let new work start")
	require.False(t, runs.tryAcquire(), "nor recovered work")
	require.Equal(t, 1, runs.free(64), "refused runs give back the slot they took")
}
