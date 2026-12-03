//go:build darwin

package machinedaemon

import (
	"context"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDarwinFastExitBeforeObserverRegistrationRemainsTruthful(t *testing.T) {
	for _, mode := range []string{"pipe", "pty"} {
		t.Run(mode, func(t *testing.T) {
			command := exec.Command("/usr/bin/true")
			runner := &localProcessRunner{cmd: command, terminalResultReady: make(chan struct{})}
			switch mode {
			case "pipe":
				require.NoError(t, setupProcessCommand(command), "set up process group")
				require.NoError(t, command.Start(), "start fast command")
			case "pty":
				require.NoError(t, startPTYProcessCommand(command, runner), "start fast PTY command")
			}
			reaped := false
			t.Cleanup(func() {
				if reaped {
					return
				}
				_ = command.Process.Kill()
				_ = command.Wait()
			})

			waitDarwinZombie(t, command.Process.Pid)
			require.NoError(t, afterStartProcessCommand(runner), "register observer after child exit")
			closure := closeAndReapProcessCommand(context.Background(), runner, waitProcessCommandLeaderExit(runner))
			reaped = true
			require.NoError(t, closure.WaitErr, "wait fast command")
			require.NoError(t, closure.ContainmentErr, "close fast command containment")
			require.NoError(t, runner.waitOutputDrain(), "drain fast command output")
			require.NoError(t, releaseProcessCommand(context.Background(), runner), "release fast command containment")
		})
	}
}

func waitDarwinZombie(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		zombie, err := darwinProcessIsZombie(pid)
		require.NoError(t, err, "inspect fast command")
		if zombie {
			return
		}
		require.False(t, time.Now().After(deadline), "process %d did not become a zombie", pid)
		time.Sleep(time.Millisecond) //nolint:omnaralint // No exit signal exists that would not reap the zombie.
	}
}
