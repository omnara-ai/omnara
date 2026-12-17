package integrationdb

import (
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProcessIsRunning(t *testing.T) {
	if os.Getenv("OMNARA_TEST_PROCESS_LIFETIME_CHILD") == "1" {
		_, err := os.Stdout.Write([]byte{1})
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	require.True(t, processIsRunning(os.Getpid()), "current process reported as stopped")
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestProcessIsRunning$")
	command.Env = append(os.Environ(), "OMNARA_TEST_PROCESS_LIFETIME_CHILD=1")
	stdin, err := command.StdinPipe()
	require.NoError(t, err)
	defer func() { _ = stdin.Close() }()
	stdout, err := command.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, command.Start())
	t.Cleanup(func() { _ = command.Process.Kill(); _ = command.Wait() })
	ready := make(chan error, 1)
	go func() { _, err := io.ReadFull(stdout, make([]byte, 1)); ready <- err }()
	select {
	case err := <-ready:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("child did not start")
	}
	pid := command.Process.Pid
	require.True(t, processIsRunning(pid), "live child reported as stopped")
	require.NoError(t, stdin.Close())
	require.NoError(t, command.Wait())
	require.False(t, processIsRunning(pid), "exited child reported as running")
}
