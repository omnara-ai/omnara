//go:build !windows

package machinedaemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/stretchr/testify/require"
)

func TestPipeCommandWithoutStdinReadsEndOfInput(t *testing.T) {
	ctx := context.Background()
	bootstrap, _, _ := acceptedRunnerServerState(t)

	commandDir := t.TempDir()
	markerPath := filepath.Join(commandDir, "read-status")
	spec := processcmd.ForShell(`read line; printf '%s' "$?" > "$MARKER"`, "sh", "pipe")
	spec.Shell.NoStdin = true
	runner, err := prepareLocalRunner(ctx, bootstrap, ProcessAssignment{
		ID:      bootstrap.ProcessID,
		Process: Process{ExecutionSpec: spec, Cwd: commandDir},
		Env:     map[string]string{"MARKER": markerPath},
	})
	require.NoError(t, err, "prepare command")
	t.Cleanup(func() { _ = runner.output.Close() })
	_, _, err = startPreparedLocalRunner(runner)
	require.NoError(t, err, "start command")
	require.False(t, runner.stdinOK, "a command without stdin accepts input")

	exited := make(chan struct{})
	go func() {
		_ = runner.cmd.Wait()
		close(exited)
	}()
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("read is still waiting for input")
	}
	status, err := os.ReadFile(markerPath)
	require.NoError(t, err, "read status")
	require.NotEqual(t, "0", strings.TrimSpace(string(status)), "read got a line from a command without stdin")
	require.Error(t, runner.WriteInput(ctx, "late\n"), "wrote to a command without stdin")
}
