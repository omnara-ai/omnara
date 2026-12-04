//go:build !windows

package machinedaemon

import (
	"context"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/machinedaemon/statedb"
	"github.com/omnara-ai/omnara/internal/processaction"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/stretchr/testify/require"
)

func TestAbruptSupervisorDeathNeverRepeatsCommittedEffects(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	commandDir := t.TempDir()
	markerPath := commandDir + string(os.PathSeparator) + "process-effect"
	syncPath := commandDir + string(os.PathSeparator) + "process-effect-sync"
	require.NoError(t, syscall.Mkfifo(syncPath, 0o600))
	fixture := newDetachedSupervisorTestFixture(t, ctx, ProcessAssignment{
		ID: "prc_supervisor_sigkill",
		Process: Process{
			ExecutionSpec: processcmd.ForShell(`printf x >> "$MARKER"; printf x > "$SYNC"; sleep 30`, "default", "pipe"),
			Cwd:           commandDir,
		},
		Env: map[string]string{"MARKER": markerPath, "SYNC": syncPath},
	})
	fixture.acceptAndStart(t, ctx)
	startedProcess, found, err := fixture.store.Process(ctx, fixture.runtime.processID)
	require.NoError(t, err, "read spawned process")
	require.True(t, found, "read spawned process")
	containmentID, err := strconv.Atoi(startedProcess.ContainmentID)
	require.NoError(t, err)
	t.Cleanup(func() {
		empty, probeErr := processGroupEmpty(containmentID)
		if probeErr != nil || empty {
			return
		}
		_ = syscall.Kill(-containmentID, syscall.SIGKILL)
	})
	syncFile, err := os.Open(syncPath)
	require.NoError(t, err)
	_, err = syncFile.Read(make([]byte, 1))
	require.NoError(t, err, "process effect rendezvous")
	require.NoError(t, syncFile.Close())

	action := ProcessAction{
		ID:         "act_supervisor_sigkill",
		ActionKind: "write",
		Seq:        1,
		Payload:    mustOutboxJSON(t, map[string]any{"data": strings.Repeat("y", processaction.MaxWriteBytes)}),
	}
	actionResult := make(chan error, 1)
	go func() {
		actionResult <- fixture.runtime.runner.ApplyOnce(ctx, action)
	}()
	awaitActionRow(t, ctx, fixture.store, action.ID, 5*time.Second)

	supervisorPID := fixture.runtime.supervisorPID
	require.NoError(t, syscall.Kill(supervisorPID, syscall.SIGKILL), "kill detached supervisor")
	fixture.waitDone(t, 5*time.Second)
	require.Error(t, fixture.client.verifyProcessSupervisors(ctx), "heartbeat treated crashed accepted process as healthy")
	select {
	case err := <-actionResult:
		require.Error(t, err, "action interrupted by supervisor death reported success")
	case <-time.After(5 * time.Second):
		t.Fatal("action IPC remained blocked after supervisor death")
	}

	restarted := New(fixture.client.cfg, nil, nil)
	restarted.bootstrap = fixture.client.bootstrap
	defer restarted.closeState()
	startup, err := restarted.scanLocalProcessesForRegistration(ctx)
	require.NoError(t, err)
	if len(startup.Claims) != 1 ||
		startup.Claims[0].ProcessID != fixture.runtime.processID ||
		startup.Claims[0].SupervisorLive {
		startup.releaseResources()
		t.Fatalf("crashed-supervisor claim = %+v", startup.Claims)
	}
	require.NoError(t, restarted.applyRegistrationReconciliation(ctx, &startup, DaemonRuntimeReconciliation{
		Processes: []ProcessReconciliationDirective{{
			ProcessID:            fixture.runtime.processID,
			SupervisorInstanceID: fixture.runtime.supervisorInstanceID,
			Disposition:          "release",
			Actions: []ProcessActionReconciliationDirective{{
				ProcessActionID: action.ID,
				Seq:             action.Seq,
				Disposition:     "release",
			}},
		}},
	}))

	process, found, err := fixture.store.Process(ctx, fixture.runtime.processID)
	require.NoError(t, err, "read recovered process")
	require.True(t, found, "read recovered process")
	require.Equal(t, statedb.ProcessTerminal, process.Phase, "recovered process state = %+v", process)
	require.True(t, process.ExecCommitted, "recovered process state = %+v", process)
	require.True(t, process.ServerReleased, "recovered process state = %+v", process)
	require.Equal(t, action.Seq, process.ResolvedActionSeq, "recovered process state = %+v", process)
	_, terminalEvent := fixture.terminalEvent(t)
	if terminalEvent.State != "unknown" ||
		terminalEvent.StateReasonCode != "local_process_unrecoverable" {
		t.Fatalf("recovered process event = %+v", terminalEvent)
	}
	if _, found, err := fixture.store.Action(ctx, action.ID); err != nil || found {
		t.Fatalf("released action marker: found=%t err=%v", found, err)
	}
	if _, found, err := fixture.store.ReportBySlot(ctx, statedb.ReportActionTerminal, fixture.runtime.processID,
		action.ID); err != nil || found {
		t.Fatalf("released action report: found=%t err=%v", found, err)
	}
	contents, err := os.ReadFile(markerPath)
	require.NoError(t, err, "external process effect after recovery = %q", contents)
	require.Equal(t, "x", string(contents), "external process effect after recovery = %q", contents)

	empty, err := processGroupEmpty(containmentID)
	require.NoError(t, err)
	if !empty {
		if err := syscall.Kill(-containmentID, syscall.SIGKILL); err != nil &&
			err != syscall.ESRCH {
			t.Fatalf("clean up orphaned process group: %v", err)
		}
		waitForProcessGroupEmpty(t, containmentID, 5*time.Second)
	}
	require.NoError(t, restarted.recoverStoppedReleasedProcess(ctx, process.ProcessID, process.SupervisorInstanceID,
		nil), "finish recovered process closure")
}

func TestNaturalExitWaitsForReconciliationFence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	commandDir := t.TempDir()
	releasePath := commandDir + string(os.PathSeparator) + "release"
	exitedPath := commandDir + string(os.PathSeparator) + "exited"
	require.NoError(t, syscall.Mkfifo(releasePath, 0o600))
	require.NoError(t, syscall.Mkfifo(exitedPath, 0o600))
	fixture := newDetachedSupervisorTestFixture(t, ctx, ProcessAssignment{
		ID: "prc_natural_exit_fence",
		Process: Process{
			ExecutionSpec: processcmd.ForShell(`exec 3> "$EXITED"; read -r line < "$RELEASE"`, "default", "pipe"),
			Cwd:           commandDir,
		},
		Env: map[string]string{"RELEASE": releasePath, "EXITED": exitedPath},
	})
	fixture.acceptAndStart(t, ctx)
	exited, err := os.Open(exitedPath)
	require.NoError(t, err)
	defer exited.Close()
	runner, ok := fixture.runtime.runner.(*ipcProcessRunner)
	if !ok {
		t.Fatalf("runner type = %T", fixture.runtime.runner)
	}
	require.NoError(t, runner.BeginReconciliation(ctx))
	fenceOpen := true
	defer func() {
		if fenceOpen {
			_ = runner.EndReconciliation()
		}
	}()
	release, err := os.OpenFile(releasePath, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = release.Write([]byte("go\n"))
	require.NoError(t, err)
	require.NoError(t, release.Close())
	awaitFifoEOF(t, exited, 5*time.Second)

	process, found, err := fixture.store.Process(ctx, fixture.runtime.processID)
	require.NoError(t, err, "read process under reconciliation fence")
	require.True(t, found, "read process under reconciliation fence")
	require.Equal(t, statedb.ProcessAccepted, process.Phase, "natural exit crossed reconciliation fence: %+v", process)
	require.False(t, process.ActionAdmissionClosed, "natural exit crossed reconciliation fence: %+v", process)
	require.False(t, process.LocalClosed, "natural exit crossed reconciliation fence: %+v", process)
	select {
	case <-fixture.runtime.runner.Done():
		t.Fatal("supervisor exited while reconciliation still held its write fence")
	default:
	}

	require.NoError(t, runner.EndReconciliation())
	fenceOpen = false
	process = fixture.waitClosed(t, 5*time.Second)
	require.Equal(t, statedb.ProcessTerminal, process.Phase, "natural exit after reconciliation fence = %+v", process)
	require.True(t, process.ActionAdmissionClosed, "natural exit after reconciliation fence = %+v", process)
	require.True(t, process.ContainmentEmpty, "natural exit after reconciliation fence = %+v", process)
}

func awaitFifoEOF(
	t *testing.T,
	pipe *os.File,
	timeout time.Duration,
) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := pipe.Read(make([]byte, 1))
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, io.EOF, "wait for process exit: %v", err)
	case <-time.After(timeout):
		t.Fatal("process did not exit")
	}
}

func awaitActionRow(
	t *testing.T,
	ctx context.Context,
	store *statedb.Store,
	actionID string,
	timeout time.Duration,
) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		_, found, err := store.Action(ctx, actionID)
		require.NoError(t, err)
		if found {
			return
		}
		require.False(t, time.Now().After(deadline), "action %s did not cross its effect boundary", actionID)
		time.Sleep(10 * time.Millisecond) //nolint:omnaralint // SQLite exposes no cross-process commit event.
	}
}

func waitForProcessGroupEmpty(
	t *testing.T,
	groupID int,
	timeout time.Duration,
) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		empty, err := processGroupEmpty(groupID)
		require.NoError(t, err)
		if empty {
			return
		}
		require.False(t, time.Now().After(deadline), "process group %d remained active", groupID)
		time.Sleep(10 * time.Millisecond) //nolint:omnaralint // The OS exposes no exit event for a non-child process group.
	}
}
