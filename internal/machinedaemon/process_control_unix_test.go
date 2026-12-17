//go:build !windows

package machinedaemon

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUnixPostStartSetupFailuresRetainSafeGroupCleanup(t *testing.T) {
	t.Parallel()
	setupErr := errors.New("injected post-start setup failure")
	unexpectedObserverErr := errors.New("observer created after failed group inspection")
	cases := []struct {
		name        string
		inspect     func(int) (int, error)
		newObserver func(int) (processExitObserver, error)
	}{
		{
			name: "group inspection",
			inspect: func(int) (int, error) {
				return 0, setupErr
			},
			newObserver: func(int) (processExitObserver, error) {
				return nil, unexpectedObserverErr
			},
		},
		{
			name: "exit observer",
			inspect: func(pid int) (int, error) {
				return pid, nil
			},
			newObserver: func(int) (processExitObserver, error) {
				return nil, setupErr
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			command := exec.Command("/bin/sh", "-c", "sleep 30")
			require.NoError(t, setupProcessCommand(command), "configure command")
			require.NoError(t, command.Start(), "start command")
			runner := &localProcessRunner{cmd: command}
			reaped := false
			t.Cleanup(func() {
				if !reaped {
					_ = command.Process.Kill()
					_ = command.Wait()
				}
			})

			err := afterStartProcessCommandWith(runner, tc.inspect, tc.newObserver)
			require.ErrorIs(t, err, setupErr, "post-start setup error = %v", err)
			if errors.Is(err, unexpectedObserverErr) {
				t.Fatal(unexpectedObserverErr)
			}
			_, ok := unixProcessGroupFor(runner)
			require.True(t, ok, "post-start failure discarded the safe process-group identity")

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			closure := terminateAndReapProcessCommand(ctx, runner)
			cancel()
			reaped = true
			require.NoError(t, closure.ContainmentErr, "close retained process group")
			require.NoError(t, releaseProcessCommand(context.Background(), runner), "release empty process group")
		})
	}
}

func TestUnixObservationFailureIgnoresCanceledRequestForForcedClosure(
	t *testing.T,
) {
	command := exec.Command("/bin/sh", "-c", "sleep 30")
	require.NoError(t, setupProcessCommand(command), "configure command")
	require.NoError(t, command.Start(), "start command")
	runner := &localProcessRunner{cmd: command}
	reaped := false
	t.Cleanup(func() {
		if !reaped {
			_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
			_ = command.Wait()
		}
	})
	require.NoError(t, afterStartProcessCommand(runner), "establish process containment")

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	cancelRequest()
	observationErr := errors.New("injected observation failure")
	resultCh := make(chan processClosureResult, 1)
	go func() {
		resultCh <- closeAndReapProcessCommand(requestCtx, runner, observationErr)
	}()

	select {
	case closure := <-resultCh:
		reaped = true
		require.ErrorIs(t, closure.ContainmentErr, observationErr, "containment error = %v, want observation failure",
			closure.ContainmentErr)
	case <-time.After(5 * time.Second):
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		t.Fatal("forced closure inherited cancellation and blocked in Cmd.Wait")
	}
	require.NoError(t, releaseProcessCommand(context.Background(), runner), "release closed process group")
}

func TestUnixCanceledClosureRetainsLeaderAndSignalAuthorityForRetry(
	t *testing.T,
) {
	command := exec.Command("/bin/sh", "-c", "sleep 30 & exit 0")
	require.NoError(t, setupProcessCommand(command), "configure command")
	require.NoError(t, command.Start(), "start command")
	runner := &localProcessRunner{cmd: command}
	t.Cleanup(func() { cleanupRetainedUnixProcessCommand(runner) })
	require.NoError(t, afterStartProcessCommand(runner), "establish process containment")
	require.NoError(t, waitProcessCommandLeaderExit(runner), "observe process leader exit")

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	closure := closeAndReapProcessCommand(canceledCtx, runner, nil)
	require.ErrorIs(t, closure.ContainmentErr, context.Canceled, "containment error = %v, want canceled closure",
		closure.ContainmentErr)
	assertUnixClosureRetained(t, runner)

	retryCtx, cancelRetry := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRetry()
	require.NoError(t, closeProcessCommandContainment(retryCtx, runner), "retry process-group closure")
	require.NoError(t, releaseProcessCommand(retryCtx, runner), "release process group after retry")
	require.NotNil(t, command.ProcessState, "successful closure retry did not reap the retained leader")
}

func TestUnixAmbiguousStartCleanupFailureRetainsAuthorityForRetry(
	t *testing.T,
) {
	command := exec.Command("/bin/sh", "-c", "sleep 30")
	require.NoError(t, setupProcessCommand(command), "configure command")
	require.NoError(t, command.Start(), "start command")
	runner := &localProcessRunner{cmd: command}
	t.Cleanup(func() { cleanupRetainedUnixProcessCommand(runner) })
	require.NoError(t, afterStartProcessCommand(runner), "establish process containment")
	group, ok := unixProcessGroupFor(runner)
	require.True(t, ok, "process-group ownership is missing")
	probeErr := errors.New("injected process-table probe failure")
	group.mu.Lock()
	group.waitLiveMembersGone = func(context.Context, int) error {
		return probeErr
	}
	group.mu.Unlock()

	closure := terminateAndReapProcessCommand(context.Background(), runner)
	require.ErrorIs(t, closure.ContainmentErr, probeErr, "containment error = %v, want closure-proof failure",
		closure.ContainmentErr)
	assertUnixClosureRetained(t, runner)

	group.mu.Lock()
	group.waitLiveMembersGone = nil
	group.mu.Unlock()
	retryCtx, cancelRetry := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRetry()
	require.NoError(t, closeProcessCommandContainment(retryCtx, runner), "retry process-group closure")
	require.NoError(t, releaseProcessCommand(retryCtx, runner), "release process group after retry")
}

func TestUnixSignalFailureRetainsLeaderAndSignalAuthorityForRetry(
	t *testing.T,
) {
	command := exec.Command("/bin/sh", "-c", "sleep 30 & wait")
	require.NoError(t, setupProcessCommand(command), "configure command")
	require.NoError(t, command.Start(), "start command")
	runner := &localProcessRunner{cmd: command}
	t.Cleanup(func() { cleanupRetainedUnixProcessCommand(runner) })
	require.NoError(t, afterStartProcessCommand(runner), "establish process containment")
	group, ok := unixProcessGroupFor(runner)
	require.True(t, ok, "process-group ownership is missing")
	signalErr := errors.New("injected process-group signal failure")
	probeErr := errors.New("injected closure proof failure")
	group.mu.Lock()
	group.signalGroup = func(int, syscall.Signal) error {
		return signalErr
	}
	group.waitLiveMembersGone = func(context.Context, int) error {
		return probeErr
	}
	group.mu.Unlock()

	closure := closeAndReapProcessCommand(context.Background(), runner,
		errors.New("injected leader observation failure"))
	require.ErrorIs(t, closure.ContainmentErr, signalErr, "containment error")
	require.ErrorIs(t, closure.ContainmentErr, probeErr, "containment error")
	assertUnixClosureRetained(t, runner)

	group.mu.Lock()
	group.signalGroup = nil
	group.waitLiveMembersGone = nil
	group.mu.Unlock()
	retryCtx, cancelRetry := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRetry()
	require.NoError(t, closeProcessCommandContainment(retryCtx, runner), "retry process-group closure")
	require.NoError(t, releaseProcessCommand(retryCtx, runner), "release process group after retry")
}

func assertUnixClosureRetained(t *testing.T, runner *localProcessRunner) {
	t.Helper()
	group, ok := unixProcessGroupFor(runner)
	require.True(t, ok, "closure failure discarded process-group ownership")
	group.mu.Lock()
	defer group.mu.Unlock()
	require.False(t, group.closed, "closure failure marked process-group containment empty")
	require.False(t, group.reaped, "closure failure reaped the process-group leader")
	require.Nil(t, runner.cmd.ProcessState, "closure failure reaped the process-group leader")
	require.True(t, group.signalSafe, "closure failure discarded safe process-group signal authority")
}

func cleanupRetainedUnixProcessCommand(runner *localProcessRunner) {
	if group, ok := unixProcessGroupFor(runner); ok {
		group.mu.Lock()
		group.signalGroup = nil
		group.waitLiveMembersGone = nil
		group.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = closeProcessCommandContainment(ctx, runner)
		_ = releaseProcessCommand(ctx, runner)
		cancel()
	}
	command := runner.cmd
	if command != nil && command.Process != nil && command.ProcessState == nil {
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		_ = command.Wait()
	}
}
