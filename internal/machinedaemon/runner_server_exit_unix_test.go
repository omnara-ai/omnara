//go:build !windows

package machinedaemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/machinedaemon/localipc"
	"github.com/stretchr/testify/require"
)

func TestSupervisorExitReturnsContainmentClosureFailure(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("injected process-group signal failure")
	runner := &localProcessRunner{
		cmd:                 &exec.Cmd{Process: &os.Process{Pid: 4242}},
		terminalResultReady: make(chan struct{}),
	}
	runner.containment.Store(&unixProcessGroup{
		pgid:       runner.cmd.Process.Pid,
		signalSafe: true,
		signalGroup: func(int, syscall.Signal) error {
			return wantErr
		},
		waitLiveMembersGone: func(context.Context, int) error {
			return context.DeadlineExceeded
		},
	})
	runner.publishTerminalResult(processRunnerExit{State: "unknown"})
	state := &runnerServerState{prepared: runner}

	err := state.stopForSupervisorExit(context.Background())
	require.ErrorIs(t, err, wantErr, "supervisor exit error = %v, want %v", err, wantErr)
}

func TestUnexpectedSupervisorListenerFailureClosesProcessContainment(
	t *testing.T,
) {
	t.Parallel()

	command := exec.Command("/bin/sh", "-c", "sleep 30")
	require.NoError(t, setupProcessCommand(command))
	require.NoError(t, command.Start())
	runner := &localProcessRunner{cmd: command, terminalResultReady: make(chan struct{})}
	released := false
	t.Cleanup(func() {
		if released {
			return
		}
		_ = command.Process.Kill()
		_ = command.Wait()
	})
	require.NoError(t, afterStartProcessCommand(runner), "establish process containment")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	endpoint := filepath.Join(t.TempDir(), "failed-listener.sock")
	listener, err := localipc.Listen(ctx, endpoint)
	require.NoError(t, err)
	require.NoError(t, listener.Close())
	defer localipc.Cleanup(endpoint)

	shutdown := make(chan struct{})
	var shutdownOnce sync.Once
	state := &runnerServerState{
		prepared: runner,
		shutdown: func() {
			shutdownOnce.Do(func() {
				close(shutdown)
				_ = listener.Close()
			})
		},
	}
	require.Error(t, serveCommandSupervisor(ctx, listener, state,
		shutdown), "closed listener did not fail the supervisor accept loop")

	state.prepared.terminalMu.Lock()
	override := state.prepared.terminal
	state.prepared.terminalMu.Unlock()
	if override.State != "unknown" ||
		override.StateReasonCode != "supervisor_shutdown" {
		t.Fatalf("supervisor exit override = %+v", override)
	}
	require.NoError(t, releaseProcessCommand(ctx, runner), "release stopped process containment")
	released = true
	require.NotNil(t, command.ProcessState, "unexpected listener failure left the child unreaped")
}

func TestStorageExhaustionClosesProcessBeforeTerminalReadiness(t *testing.T) {
	t.Parallel()

	command := exec.Command("/bin/sh", "-c", "sleep 30")
	require.NoError(t, setupProcessCommand(command))
	require.NoError(t, command.Start())
	runner := &localProcessRunner{cmd: command, terminalResultReady: make(chan struct{})}
	released := false
	t.Cleanup(func() {
		if !released {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	})
	require.NoError(t, afterStartProcessCommand(runner))
	state := &runnerServerState{prepared: runner}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	require.ErrorIs(t, state.closeForStorageExhaustion(ctx), errStorageExhaustionTerminalReady, "storage closure error")
	require.NotNil(t, command.ProcessState, "storage terminal readiness preceded process reaping")
	response := state.status(ctx)
	require.Equal(t, runnerErrorStorageExhaustionReady, response.ErrorCode, "storage-ready status = %+v", response)
	require.NoError(t, releaseProcessCommand(ctx, runner))
	released = true
}
