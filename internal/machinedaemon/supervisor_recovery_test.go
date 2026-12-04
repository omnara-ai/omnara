package machinedaemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinedaemon/localstore"
	"github.com/omnara-ai/omnara/internal/machinedaemon/statedb"
	"github.com/omnara-ai/omnara/internal/machinedaemon/statedb/statedbtest"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/stretchr/testify/require"
)

func TestAuthorityLossDeletesStateAndReportsUnresolvedContainment(
	t *testing.T,
) {
	t.Parallel()

	ctx := context.Background()
	var logs bytes.Buffer
	client := New(Config{OmnaraHome: t.TempDir()}, nil, slog.New(slog.NewTextHandler(&logs, nil)))
	client.bootstrap = daemonBootstrap{InstallationID: "ins_authority_loss", MachineID: "mch_authority_loss"}
	const (
		processID            = "prc_authority_loss"
		supervisorInstanceID = "supervisor-instance-authority-loss"
		supervisorToken      = "supervisor-token-authority-loss"
	)
	store, err := client.stateStore(ctx)
	require.NoError(t, err)
	require.NoError(t, store.ReserveProcess(ctx, statedb.Process{
		ProcessID:            processID,
		SupervisorInstanceID: supervisorInstanceID,
		SupervisorToken:      supervisorToken,
	}))
	require.NoError(t, store.MarkPrepared(ctx, processID, supervisorInstanceID))
	require.NoError(t, store.MarkAccepted(ctx, processID, supervisorInstanceID))
	machine, err := client.machineStore()
	require.NoError(t, err)
	supervisor, err := statedb.OpenSupervisor(ctx, machine.StateDBPath(), client.bootstrap.InstallationID,
		client.bootstrap.MachineID, processID, supervisorInstanceID, supervisorToken)
	require.NoError(t, err)
	execute, err := supervisor.AuthorizeSpawnOnce(ctx)
	if err != nil || !execute {
		_ = supervisor.Close()
		t.Fatalf("authorize spawn: execute=%t err=%v", execute, err)
	}
	if err := supervisor.RecordSpawned(ctx, processContainmentKind, "4242"); err != nil {
		_ = supervisor.Close()
		t.Fatal(err)
	}
	require.NoError(t, supervisor.Close())
	lockPath, err := machine.LifetimeLockPath(processID)
	require.NoError(t, err)
	lock, err := localstore.TryAcquireLock(lockPath)
	require.NoError(t, err)
	require.NoError(t, lock.Release())

	client.shutdownAfterAuthorityLoss(ctx, "machine_deleted")

	_, err = os.Stat(machine.MachineDir())
	require.ErrorIs(t, err, os.ErrNotExist, "decommissioned machine state still exists")
	require.Contains(t, logs.String(), "could not confirm agent process prc_authority_loss stopped",
		"authority-loss warning")
}

func TestStopLocalMachineRejectsMissingState(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	machine, err := localstore.Machine(home, "ins_missing_state", "mch_missing_state")
	require.NoError(t, err)
	lockPath, err := machine.LifetimeLockPath("prc_missing_state")
	require.NoError(t, err)
	lock, err := localstore.TryAcquireLock(lockPath)
	require.NoError(t, err)
	defer lock.Release()
	err = StopLocalMachine(context.Background(), home, "ins_missing_state", "mch_missing_state", "daemon_uninstalled")
	require.Error(t, err, "stop error")
	require.Contains(t, err.Error(), "local process state is missing", "stop error")
}

func TestStopLocalMachinePreservesStoppedState(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	home := t.TempDir()
	client := New(Config{
		OmnaraHome:             home,
		ExpectedInstallationID: "ins_stopped",
		ExpectedMachineID:      "mch_stopped",
	}, nil, nil)
	_, err := client.stateStore(ctx)
	require.NoError(t, err)
	machine, err := client.machineStore()
	require.NoError(t, err)
	require.NoError(t, client.closeState())
	require.NoError(t, StopLocalMachine(ctx, home, "ins_stopped", "mch_stopped", "daemon_uninstalled"))
	_, err = os.Stat(machine.StateDBPath())
	require.NoError(t, err, "stopped machine state was removed")
}

func TestDeleteStoppedLocalMachinePreservesStateWhileSupervisorLives(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := New(Config{
		OmnaraHome:             t.TempDir(),
		ExpectedInstallationID: "ins_live",
		ExpectedMachineID:      "mch_live",
	}, nil, nil)
	_, err := client.stateStore(ctx)
	require.NoError(t, err)
	machine, err := client.machineStore()
	require.NoError(t, err)
	lockPath, err := machine.LifetimeLockPath("prc_live")
	require.NoError(t, err)
	lock, err := localstore.TryAcquireLock(lockPath)
	require.NoError(t, err)
	defer lock.Release()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.Error(t, client.deleteStoppedLocalMachine(canceled, machine), "delete stopped local machine succeeded")
	_, err = os.Stat(machine.StateDBPath())
	require.NoError(t, err, "live machine state was removed")
}

func TestVerifyProcessSupervisorsUsesLifetimeLock(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := New(Config{OmnaraHome: t.TempDir()}, nil, nil)
	client.bootstrap = daemonBootstrap{
		InstallationID: "ins_supervisor_recovery",
		MachineID:      "mch_supervisor_recovery",
	}
	runtime := &processRuntime{
		processID:            "prc_supervisor_recovery",
		supervisorInstanceID: "supervisor-instance-supervisor-recovery",
		runner:               &recordingProcessRunner{statusErr: errors.New("injected transient supervisor status failure")},
	}
	store, err := client.stateStore(ctx)
	require.NoError(t, err)
	defer client.closeState()
	require.NoError(t, store.ReserveProcess(ctx, statedb.Process{
		ProcessID:            runtime.processID,
		SupervisorInstanceID: runtime.supervisorInstanceID,
		SupervisorToken:      "supervisor-token-supervisor-recovery",
	}))
	require.NoError(t, store.MarkPrepared(ctx, runtime.processID, runtime.supervisorInstanceID))
	require.NoError(t, store.MarkAccepted(ctx, runtime.processID, runtime.supervisorInstanceID))
	client.addProcess(runtime)

	machine, err := client.machineStore()
	require.NoError(t, err)
	lockPath, err := machine.LifetimeLockPath(runtime.processID)
	require.NoError(t, err)
	lock, err := localstore.TryAcquireLock(lockPath)
	require.NoError(t, err)
	require.NoError(t, client.verifyProcessSupervisors(ctx), "held supervisor lifetime lock")

	require.NoError(t, lock.Release())
	require.Error(t, client.verifyProcessSupervisors(ctx), "released supervisor lifetime lock was treated as live")
	require.NoError(t, os.Remove(lockPath))
	require.Error(t, client.verifyProcessSupervisors(ctx), "missing supervisor lifetime lock was treated as live")

	client.removeProcessInstance(runtime.processID, runtime.supervisorInstanceID)
	require.Error(t, client.verifyProcessSupervisors(ctx),
		"accepted durable process state disappeared with its routing cache")

	supervisor, err := statedb.OpenSupervisor(ctx, machine.StateDBPath(), client.bootstrap.InstallationID,
		client.bootstrap.MachineID, runtime.processID, runtime.supervisorInstanceID,
		"supervisor-token-supervisor-recovery")
	require.NoError(t, err)
	execute, err := supervisor.AuthorizeSpawnOnce(ctx)
	if err != nil || !execute {
		_ = supervisor.Close()
		t.Fatalf("commit orphaned execution: execute=%t err=%v", execute, err)
	}
	if err := supervisor.RecordSpawned(ctx, "process_group", "424242"); err != nil {
		_ = supervisor.Close()
		t.Fatal(err)
	}
	require.NoError(t, supervisor.Close())
	orphanLock, err := localstore.TryAcquireLock(lockPath)
	require.NoError(t, err)
	require.NoError(t, orphanLock.Release())
	require.NoError(t, store.MarkServerReleased(ctx, runtime.processID, runtime.supervisorInstanceID))
	client.addProcess(runtime)
	require.NoError(t, client.verifyProcessSupervisors(ctx), "released process state poisoned daemon health")
	_, found := client.localProcess(runtime.processID)
	require.False(t, found, "released process state retained stale action routing")
}

func TestRejectedPreparationCleanupRetriesWithoutBlockingSleep(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	const (
		processID            = "prc_rejected_cleanup_retry"
		supervisorInstanceID = "supervisor-instance-rejected-cleanup-retry"
	)
	home := t.TempDir()
	client := New(Config{OmnaraHome: home}, nil, nil)
	client.bootstrap = daemonBootstrap{
		InstallationID: "ins_rejected_cleanup_retry",
		MachineID:      "mch_rejected_cleanup_retry",
	}
	defer client.closeState()
	store, err := client.stateStore(ctx)
	require.NoError(t, err)
	require.NoError(t, store.ReserveProcess(ctx, statedb.Process{
		ProcessID:            processID,
		SupervisorInstanceID: supervisorInstanceID,
		SupervisorToken:      "supervisor-token-rejected-cleanup-retry",
	}))
	require.NoError(t, store.MarkPrepared(ctx, processID, supervisorInstanceID))
	machine, err := client.machineStore()
	require.NoError(t, err)
	require.NoError(t, localstore.EnsurePrivateDir(machine.RunDir()))
	require.NoError(t, localstore.EnsurePrivateDir(machine.ProcessesDir()))
	processDir, err := machine.ProcessDir(processID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(processDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(processDir, "partial"), []byte("data"), 0o600))
	lockPath, err := machine.LifetimeLockPath(processID)
	require.NoError(t, err)
	lock, err := localstore.TryAcquireLock(lockPath)
	require.NoError(t, err)
	startup := localStartupState{
		Claims: []ProcessReconciliationClaim{{
			ProcessID:            processID,
			SupervisorInstanceID: supervisorInstanceID,
		}},
		Runners:       make(map[string]*processRuntime),
		ForcedReports: make(map[string]struct{}),
		stoppedLocks:  map[string]*localstore.Lock{processID: lock},
		fencedRunners: make(map[string]*ipcProcessRunner),
	}
	require.NoError(t, statedbtest.SetProcessDeleteFailure(ctx, machine.StateDBPath(), true))
	require.NoError(t, client.applyRegistrationReconciliation(ctx, &startup, DaemonRuntimeReconciliation{
		Processes: []ProcessReconciliationDirective{{
			ProcessID:            processID,
			SupervisorInstanceID: supervisorInstanceID,
			Disposition:          daemonprotocol.ProcessDispositionClosePreparation,
		}},
	}), "registration cleanup failure")
	runtime, found := client.localProcess(processID)
	require.True(t, found, "pending cleanup runtime = %+v", runtime)
	require.True(t, runtime.cleanupOnly, "pending cleanup runtime = %+v", runtime)
	_, err = os.Stat(processDir)
	require.ErrorIs(t, err, os.ErrNotExist, "process artifacts remained before database deletion")
	if _, found, err := store.Process(ctx, processID); err != nil || !found {
		t.Fatalf("retained process row: found=%t err=%v", found, err)
	}
	retainedLock, err := localstore.TryAcquireExistingLock(lockPath)
	require.NoError(t, err, "retained cleanup lock")
	require.NoError(t, retainedLock.Release())
	require.NoError(t, client.verifyProcessSupervisors(ctx), "pending cleanup poisoned heartbeat")
	require.True(t, client.daemonIdle(ctx), "pending cleanup prevented daemon idleness")
	require.NoError(t, statedbtest.SetProcessDeleteFailure(ctx, machine.StateDBPath(), false))
	require.NoError(t, client.closeState())

	restarted := New(Config{OmnaraHome: home}, nil, nil)
	restarted.bootstrap = client.bootstrap
	defer restarted.closeState()
	restartedStartup, err := restarted.scanLocalProcessesForRegistrationOnce(ctx)
	require.NoError(t, err)
	require.Len(t, restartedStartup.Claims, 1, "restarted cleanup claim")
	require.Equal(t, processID, restartedStartup.Claims[0].ProcessID, "restarted cleanup claim")
	require.NotNil(t, restartedStartup.stoppedLocks[processID], "restarted cleanup claim")
	require.NoError(t, restarted.applyRegistrationReconciliation(ctx, &restartedStartup, DaemonRuntimeReconciliation{
		Processes: []ProcessReconciliationDirective{{
			ProcessID:            processID,
			SupervisorInstanceID: supervisorInstanceID,
			Disposition:          daemonprotocol.ProcessDispositionClosePreparation,
		}},
	}))
	reopened, err := restarted.stateStore(ctx)
	require.NoError(t, err)
	if _, found, err := reopened.Process(ctx, processID); err != nil || found {
		t.Fatalf("finalized process row: found=%t err=%v", found, err)
	}
	_, err = os.Stat(processDir)
	require.ErrorIs(t, err, os.ErrNotExist, "finalized process artifacts")
	_, err = os.Stat(lockPath)
	require.ErrorIs(t, err, os.ErrNotExist, "finalized lifetime lock")
	_, found = restarted.localProcess(processID)
	require.False(t, found, "finalized cleanup remained in memory")
}

func TestRejectedPreparationCleanupFailureDoesNotBlockFinalization(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	const (
		rejectedProcessID             = "prc_rejected_cleanup_failure"
		rejectedSupervisorInstanceID  = "supervisor-instance-rejected-cleanup"
		cleanupSupervisorInstanceID   = "supervisor-instance-stale-cleanup"
		finalizedProcessID            = "prc_unrelated_finalization"
		finalizedSupervisorInstanceID = "supervisor-instance-unrelated-finalization"
	)
	var logs bytes.Buffer
	client := New(Config{OmnaraHome: t.TempDir()}, nil,
		slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	client.bootstrap = daemonBootstrap{
		InstallationID: "ins_cleanup_failure_isolation",
		MachineID:      "mch_cleanup_failure_isolation",
	}
	defer client.closeState()
	store, err := client.stateStore(ctx)
	require.NoError(t, err)
	machine, err := client.machineStore()
	require.NoError(t, err)
	require.NoError(t, localstore.EnsurePrivateDir(machine.RunDir()))
	require.NoError(t, store.ReserveProcess(ctx, statedb.Process{
		ProcessID:            rejectedProcessID,
		SupervisorInstanceID: rejectedSupervisorInstanceID,
		SupervisorToken:      "supervisor-token-rejected-cleanup",
	}))
	client.addProcess(&processRuntime{
		processID:            rejectedProcessID,
		supervisorInstanceID: cleanupSupervisorInstanceID,
		cleanupOnly:          true,
	})

	require.NoError(t, store.ReserveProcess(ctx, statedb.Process{
		ProcessID:            finalizedProcessID,
		SupervisorInstanceID: finalizedSupervisorInstanceID,
		SupervisorToken:      "supervisor-token-unrelated-finalization",
	}))
	require.NoError(t, store.MarkPrepared(ctx, finalizedProcessID, finalizedSupervisorInstanceID))
	require.NoError(t, store.MarkAccepted(ctx, finalizedProcessID, finalizedSupervisorInstanceID))
	supervisor, err := statedb.OpenSupervisor(ctx, machine.StateDBPath(), client.bootstrap.InstallationID,
		client.bootstrap.MachineID, finalizedProcessID, finalizedSupervisorInstanceID,
		"supervisor-token-unrelated-finalization")
	require.NoError(t, err)
	terminalBody, err := json.Marshal(daemonReportedEvent{
		Type:      daemonprotocol.EventProcessFinished,
		ProcessID: finalizedProcessID,
		State:     "exited",
		EndedAt:   time.Now().UTC(),
	})
	require.NoError(t, err)
	terminal, err := supervisor.FreezeTerminalReport(ctx, statedb.Report{
		ProcessID: finalizedProcessID,
		Kind:      statedb.ReportProcessTerminal,
		Body:      terminalBody,
	})
	require.NoError(t, err)
	require.NoError(t, supervisor.MarkContainmentEmpty(ctx))
	require.NoError(t, supervisor.MarkLocalClosed(ctx))
	require.NoError(t, supervisor.Close())
	require.NoError(t, store.AcknowledgeReport(ctx, terminal.ID))

	require.NoError(t, client.finalizeReleasedProcesses(ctx))
	if _, found, err := store.Process(ctx, finalizedProcessID); err != nil || found {
		t.Fatalf("unrelated process finalization: found=%t err=%v", found, err)
	}
	if _, found, err := store.Process(ctx, rejectedProcessID); err != nil || !found {
		t.Fatalf("failed cleanup process state: found=%t err=%v", found, err)
	}
	runtime, found := client.localProcess(rejectedProcessID)
	require.True(t, found, "retained cleanup runtime = %+v", runtime)
	require.True(t, runtime.cleanupOnly, "retained cleanup runtime = %+v", runtime)
	require.Equal(t, cleanupSupervisorInstanceID, runtime.supervisorInstanceID, "retained cleanup runtime = %+v", runtime)
	require.True(t, client.daemonIdle(ctx), "failed cleanup prevented daemon idleness")
	got := logs.String()
	require.Contains(t, got, "process cleanup failed", "cleanup failure log")
	require.Contains(t, got, rejectedProcessID, "cleanup failure log")
}

func TestRunnerTerminalClosureRetriesUntilAdmittedActionHasEvidence(
	t *testing.T,
) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	const (
		installationID       = "ins_terminal_action_race"
		machineID            = "mch_terminal_action_race"
		processID            = "prc_terminal_action_race"
		supervisorInstanceID = "supervisor-instance-terminal-action-race"
		supervisorToken      = "supervisor-token-terminal-action-race"
		actionID             = "act_terminal_action_race"
	)
	path := filepath.Join(t.TempDir(), "state.sqlite")
	store, err := statedb.Open(ctx, path, installationID, machineID)
	require.NoError(t, err)
	defer store.Close()
	process := statedb.Process{
		ProcessID:            processID,
		SupervisorInstanceID: supervisorInstanceID,
		SupervisorToken:      supervisorToken,
	}
	require.NoError(t, store.ReserveProcess(ctx, process))
	require.NoError(t, store.MarkPrepared(ctx, processID, supervisorInstanceID))
	require.NoError(t, store.MarkAccepted(ctx, processID, supervisorInstanceID))
	supervisor, err := statedb.OpenSupervisor(ctx, path, installationID, machineID, processID, supervisorInstanceID,
		supervisorToken)
	require.NoError(t, err)
	defer supervisor.Close()
	execute, err := supervisor.AuthorizeSpawnOnce(ctx)
	require.NoError(t, err, "commit execution")
	require.True(t, execute, "commit execution")
	require.NoError(t, supervisor.RecordSpawned(ctx, "process_group", "123"))
	action := statedb.Action{ID: actionID, ProcessID: processID, Kind: "write", Seq: 1}
	decision, _, err := supervisor.ApplyOnce(ctx, action)
	require.NoError(t, err, "commit action effect")
	require.Equal(t, statedb.ApplyExecute, decision, "commit action effect")

	endedAt := time.Now().UTC()
	terminalBody, err := json.Marshal(daemonReportedEvent{
		Type:      "process_finished",
		ProcessID: processID,
		State:     "exited",
		EndedAt:   endedAt,
	})
	require.NoError(t, err)
	_, err = supervisor.FreezeTerminalReport(ctx,
		statedb.Report{ProcessID: processID, Kind: statedb.ReportProcessTerminal, Body: terminalBody})
	require.NoError(t, err)
	require.NoError(t, supervisor.MarkContainmentEmpty(ctx))
	require.ErrorIs(t, supervisor.MarkLocalClosed(ctx), statedb.ErrClosureBlocked, "closure before action evidence error")

	shutdown := make(chan struct{})
	var shutdownOnce sync.Once
	state := &runnerServerState{
		processState: supervisor,
		shutdown: func() {
			shutdownOnce.Do(func() { close(shutdown) })
		},
	}
	closureDone := make(chan error, 1)
	go func() {
		err := retrySupervisorStateWrite(ctx, func() error {
			return supervisor.MarkLocalClosed(ctx)
		})
		if err == nil {
			state.markLocallyClosed()
		}
		closureDone <- err
	}()

	select {
	case <-shutdown:
		t.Fatal("supervisor closed before admitted action evidence was durable")
	case <-time.After(100 * time.Millisecond):
	}

	actionBody, err := json.Marshal(daemonReportedEvent{
		Type:            "process_action_applied",
		ProcessID:       processID,
		ProcessActionID: actionID,
	})
	require.NoError(t, err)
	_, err = supervisor.FreezeActionReport(ctx, actionID, statedb.Report{
		ProcessID: processID,
		ActionID:  actionID,
		Kind:      statedb.ReportActionTerminal,
		Body:      actionBody,
	})
	require.NoError(t, err)

	select {
	case err := <-closureDone:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-shutdown:
	default:
		t.Fatal("supervisor did not shut down after action evidence became durable")
	}
	stored, found, err := store.Process(ctx, processID)
	require.NoError(t, err, "read closed process state")
	require.True(t, found, "read closed process state")
	require.True(t, stored.LocalClosed, "terminal process state remained open after action evidence was durable")
}

func TestFinalizationResumesAfterArtifactsWereAlreadyRemoved(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	const (
		installationID       = "ins_resumable_finalization"
		machineID            = "mch_resumable_finalization"
		processID            = "prc_resumable_finalization"
		supervisorInstanceID = "supervisor-instance-resumable-finalization"
		supervisorToken      = "supervisor-token-resumable-finalization"
	)
	client := New(Config{OmnaraHome: t.TempDir()}, nil, nil)
	client.bootstrap = daemonBootstrap{InstallationID: installationID, MachineID: machineID}
	store, err := client.stateStore(ctx)
	require.NoError(t, err)
	defer client.closeState()
	process := statedb.Process{
		ProcessID:            processID,
		SupervisorInstanceID: supervisorInstanceID,
		SupervisorToken:      supervisorToken,
	}
	require.NoError(t, store.ReserveProcess(ctx, process))
	require.NoError(t, store.MarkPrepared(ctx, processID, supervisorInstanceID))
	require.NoError(t, store.MarkAccepted(ctx, processID, supervisorInstanceID))
	machine, err := client.machineStore()
	require.NoError(t, err)
	require.NoError(t, localstore.EnsurePrivateDir(machine.RunDir()))
	processDir, err := machine.ProcessDir(processID)
	require.NoError(t, err)
	require.NoError(t, localstore.EnsurePrivateDir(processDir))
	outputPath, err := machine.OutputBufferPath(processID)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(outputPath, []byte("durable output"), 0o600))

	supervisor, err := statedb.OpenSupervisor(ctx, machine.StateDBPath(), installationID, machineID, processID,
		supervisorInstanceID, supervisorToken)
	require.NoError(t, err)
	execute, err := supervisor.AuthorizeSpawnOnce(ctx)
	require.NoError(t, err, "commit execution")
	require.True(t, execute, "commit execution")
	require.NoError(t, supervisor.RecordSpawned(ctx, "process_group", "123"))
	terminalBody, err := json.Marshal(daemonReportedEvent{
		Type:      "process_finished",
		ProcessID: processID,
		State:     "exited",
		EndedAt:   time.Now().UTC(),
	})
	require.NoError(t, err)
	terminal, err := supervisor.FreezeTerminalReport(ctx,
		statedb.Report{ProcessID: processID, Kind: statedb.ReportProcessTerminal, Body: terminalBody})
	require.NoError(t, err)
	require.NoError(t, supervisor.MarkContainmentEmpty(ctx))
	require.NoError(t, supervisor.MarkLocalClosed(ctx))
	require.NoError(t, supervisor.Close())
	require.NoError(t, store.AcknowledgeReport(ctx, terminal.ID))

	require.NoError(t, client.releaseProcessRuntimeArtifacts(processID, supervisorInstanceID))
	output, err := os.ReadFile(outputPath)
	require.NoError(t, err, "retained process output = %q", output)
	require.Equal(t, "durable output", string(output), "retained process output = %q", output)
	if _, found, err := store.Process(ctx, processID); err != nil || !found {
		t.Fatalf("closed process state before resume: found=%t err=%v", found, err)
	}
	client.addProcess(&processRuntime{
		processID:            processID,
		supervisorInstanceID: supervisorInstanceID,
		runner:               &ipcProcessRunner{},
	})
	require.NoError(t, client.verifyProcessSupervisors(ctx), "locally closed process state failed heartbeat verification")
	_, found := client.localProcess(processID)
	require.False(t, found, "locally closed process state retained stale action routing")
	client.addProcess(&processRuntime{
		processID:            processID,
		supervisorInstanceID: supervisorInstanceID,
		runner:               &ipcProcessRunner{},
	})

	require.NoError(t, client.finalizeReleasedProcesses(ctx))
	if _, found, err := store.Process(ctx, processID); err != nil || found {
		t.Fatalf("process state after resumed finalization: found=%t err=%v", found, err)
	}
	_, found = client.localProcess(processID)
	require.False(t, found, "finalized process state left a stale in-memory process")
	require.NoError(t, client.verifyProcessSupervisors(ctx), "finalized process state poisoned later heartbeats")
}

func TestProcessCacheRemovalCannotDeleteReplacementSupervisorInstanceID(t *testing.T) {
	t.Parallel()

	client := New(Config{}, nil, nil)
	replacement := &processRuntime{
		processID:            "prc_replaced_supervisor_instance",
		supervisorInstanceID: "supervisor-instance-new",
	}
	client.addProcess(replacement)
	client.removeProcessInstance(replacement.processID, "supervisor-instance-old")

	current, found := client.localProcess(replacement.processID)
	if !found || current != replacement {
		t.Fatal("old supervisor instance cleanup removed the replacement runtime")
	}
}

func TestCleanupOnlyCannotReplaceLiveSupervisorInstance(t *testing.T) {
	t.Parallel()

	client := New(Config{}, nil, nil)
	cleanup := &processRuntime{
		processID:            "prc_cleanup_before_replacement",
		supervisorInstanceID: "supervisor-instance-old",
		cleanupOnly:          true,
	}
	replacement := &processRuntime{
		processID:            cleanup.processID,
		supervisorInstanceID: "supervisor-instance-new",
	}
	client.addProcess(cleanup)
	client.addProcess(replacement)
	client.addProcess(cleanup)

	current, found := client.localProcess(cleanup.processID)
	if !found || current != replacement {
		t.Fatal("stale cleanup replaced the live supervisor runtime")
	}
}

func TestRegistrationPublishesProcessClaimsAsCompleteCache(t *testing.T) {
	t.Parallel()

	client := New(Config{}, nil, nil)
	client.addProcess(&processRuntime{
		processID:            "prc_stale_before_registration",
		supervisorInstanceID: "supervisor-instance-stale",
	})
	startup := localStartupState{
		Runners:       make(map[string]*processRuntime),
		ForcedReports: make(map[string]struct{}),
		stoppedLocks:  make(map[string]*localstore.Lock),
		fencedRunners: make(map[string]*ipcProcessRunner),
	}
	require.NoError(t, client.applyRegistrationReconciliation(context.Background(), &startup,
		DaemonRuntimeReconciliation{}))
	client.processMu.RLock()
	cached := len(client.processes)
	client.processMu.RUnlock()
	require.Equal(t, 0, cached, "registration retained")
}

func TestRegistrationReleasesNeverReceivedActionBehindPendingEvidence(
	t *testing.T,
) {
	t.Parallel()

	ctx := context.Background()
	const (
		installationID       = "ins_registration_missing_action"
		machineID            = "mch_registration_missing_action"
		processID            = "prc_registration_missing_action"
		supervisorInstanceID = "supervisor-instance-registration-missing-action"
		supervisorToken      = "supervisor-token-registration-missing-action"
		firstActionID        = "act_registration_pending"
		secondActionID       = "act_registration_never_received"
	)
	path := filepath.Join(t.TempDir(), "state.sqlite")
	store, err := statedb.Open(ctx, path, installationID, machineID)
	require.NoError(t, err)
	defer store.Close()
	process := statedb.Process{
		ProcessID:            processID,
		SupervisorInstanceID: supervisorInstanceID,
		SupervisorToken:      supervisorToken,
	}
	require.NoError(t, store.ReserveProcess(ctx, process))
	require.NoError(t, store.MarkPrepared(ctx, processID, supervisorInstanceID))
	require.NoError(t, store.MarkAccepted(ctx, processID, supervisorInstanceID))
	supervisor, err := statedb.OpenSupervisor(ctx, path, installationID, machineID, processID, supervisorInstanceID,
		supervisorToken)
	require.NoError(t, err)
	defer supervisor.Close()
	if execute, err := supervisor.AuthorizeSpawnOnce(ctx); err != nil || !execute {
		t.Fatalf("commit execution: execute=%t err=%v", execute, err)
	}
	require.NoError(t, supervisor.RecordSpawned(ctx, "process_group", "123"))
	first := statedb.Action{ID: firstActionID, ProcessID: processID, Kind: "write", Seq: 1}
	if decision, _, err := supervisor.ApplyOnce(ctx, first); err != nil || decision != statedb.ApplyExecute {
		t.Fatalf("apply predecessor: decision=%v err=%v", decision, err)
	}
	body, err := json.Marshal(daemonReportedEvent{
		Type:            "process_action_applied",
		ProcessID:       processID,
		ProcessActionID: firstActionID,
	})
	require.NoError(t, err)
	report, err := supervisor.FreezeActionReport(ctx, firstActionID, statedb.Report{
		ProcessID: processID,
		ActionID:  firstActionID,
		Kind:      statedb.ReportActionTerminal,
		Body:      body,
	})
	require.NoError(t, err)

	client := New(Config{}, nil, nil)
	client.state = store
	startup := localStartupState{
		Claims: []ProcessReconciliationClaim{{
			ProcessID:            processID,
			SupervisorInstanceID: supervisorInstanceID,
			Actions: []ProcessActionReconciliationClaim{{
				ProcessActionID: firstActionID,
				ActionKind:      "write",
				Seq:             1,
				Position:        "terminal",
			}},
		}},
		Runners:       make(map[string]*processRuntime),
		ForcedReports: make(map[string]struct{}),
	}
	require.NoError(t, client.applyRegistrationReconciliation(ctx, &startup, DaemonRuntimeReconciliation{
		Processes: []ProcessReconciliationDirective{{
			ProcessID:            processID,
			SupervisorInstanceID: supervisorInstanceID,
			Disposition:          "retain",
			Actions: []ProcessActionReconciliationDirective{
				{
					ProcessActionID: firstActionID,
					ActionKind:      "write",
					Seq:             1,
					Disposition:     "settle",
				},
				{
					ProcessActionID: secondActionID,
					ActionKind:      "write",
					Seq:             2,
					Disposition:     "release",
				},
			},
		}},
	}))
	_, forced := startup.ForcedReports[report.ID]
	require.True(t, forced, "registration did not force the pending predecessor report")
	stored, found, err := store.Process(ctx, processID)
	require.NoError(t, err, "read process")
	require.True(t, found, "read process")
	require.Equal(t, int64(0), stored.ResolvedActionSeq, "never-received action advanced frontier to")
	if storedReport, found, err := store.ReportBySlot(ctx, statedb.ReportActionTerminal, processID,
		firstActionID); err != nil || !found || storedReport.ID != report.ID {
		t.Fatalf("predecessor report after registration: found=%t report=%+v err=%v", found, storedReport, err)
	}
	require.NoError(t, store.AcknowledgeReport(ctx, report.ID))
	stored, found, err = store.Process(ctx, processID)
	require.NoError(t, err, "read acknowledged process")
	require.True(t, found, "read acknowledged process")
	require.Equal(t, first.Seq, stored.ResolvedActionSeq, "frontier after predecessor acknowledgement")
}

func TestExecutionBoundaryPersistenceFailurePreventsSpawn(t *testing.T) {
	ctx := context.Background()
	bootstrap, store, supervisor := acceptedRunnerServerState(t)

	commandDir := t.TempDir()
	markerPath := filepath.Join(commandDir, "should-not-exist")
	command := `printf ran > "$MARKER"`
	if runtime.GOOS == "windows" {
		command = `set /p =ran<nul > "%MARKER%"`
	}
	assignment := ProcessAssignment{
		ID:      bootstrap.ProcessID,
		Process: Process{ExecutionSpec: processcmd.ForShell(command, "default", "pipe"), Cwd: commandDir},
		Env:     map[string]string{"MARKER": markerPath},
	}
	runner, err := prepareLocalRunner(ctx, bootstrap, assignment)
	require.NoError(t, err, "prepare command")
	t.Cleanup(func() { _ = runner.output.Close() })

	require.NoError(t, supervisor.Close(), "close execution ledger")
	state := &runnerServerState{
		bootstrap:    bootstrap,
		processState: supervisor,
		prepared:     runner,
		assignment:   assignment,
	}
	response := state.startOnce(ctx)
	require.False(t, response.OK, "start after persistence failure = %+v", response)
	require.NotEmpty(t, response.Error, "start after persistence failure = %+v", response)
	require.Nil(t, runner.cmd.Process, "persistence failure still called the OS spawn primitive")
	_, err = os.Stat(markerPath)
	require.ErrorIs(t, err, os.ErrNotExist, "command ran after persistence failure")
	process, found, err := store.Process(ctx, bootstrap.ProcessID)
	require.NoError(t, err, "read process state")
	require.True(t, found, "read process state")
	require.False(t, process.ExecCommitted, "failed execution boundary was recorded: %+v", process)
}

func TestActionBoundaryPersistenceFailurePreventsEffect(t *testing.T) {
	ctx := context.Background()
	bootstrap, store, supervisor := acceptedRunnerServerState(t)
	commitRunnerExecution(t, supervisor)

	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()
	runner := &localProcessRunner{
		cmd:     &exec.Cmd{Process: &os.Process{Pid: os.Getpid()}},
		stdin:   writer,
		stdinOK: true,
	}
	state := &runnerServerState{
		bootstrap:    bootstrap,
		processState: supervisor,
		prepared:     runner,
		assignment: ProcessAssignment{
			ID:      bootstrap.ProcessID,
			Process: Process{ExecutionSpec: processcmd.ForShell("", "", "pipe")},
		},
	}
	require.NoError(t, supervisor.Close(), "close action ledger")
	action := ProcessAction{
		ID:         "act_boundary_failure",
		ActionKind: "write",
		Seq:        1,
		Payload:    json.RawMessage(`{"data":"must-not-write"}`),
	}
	require.Error(t, state.runApplyOnce(ctx, action), "action succeeded after its persistence boundary failed")
	require.NoError(t, writer.Close())
	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Len(t, body, 0, "action effect reached stdin")
	if _, found, err := store.Action(ctx, action.ID); err != nil || found {
		t.Fatalf("failed action boundary persisted: found=%t err=%v", found, err)
	}
}

func TestActionAfterExecutionClosureFreezesNoEffectOutcome(t *testing.T) {
	tests := []struct {
		name       string
		kind       daemonprotocol.ProcessActionKind
		payload    json.RawMessage
		wantEvent  daemonprotocol.ReportedEventType
		wantReason string
	}{
		{
			name:       "terminate",
			kind:       "terminate",
			payload:    json.RawMessage(`{}`),
			wantEvent:  "process_action_applied",
			wantReason: "already_stopped",
		},
		{
			name:       "write",
			kind:       "write",
			payload:    json.RawMessage(`{"data":"late"}`),
			wantEvent:  "process_action_failed",
			wantReason: "process_not_running",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			bootstrap, store, supervisor := acceptedRunnerServerState(t)
			commitRunnerExecution(t, supervisor)
			require.NoError(t, supervisor.CloseActionAdmission(ctx))
			runner := &localProcessRunner{
				cmd:                 &exec.Cmd{Process: &os.Process{Pid: 999999999}},
				terminalResultReady: make(chan struct{}),
			}
			state := runnerServerState{
				bootstrap:    bootstrap,
				processState: supervisor,
				prepared:     runner,
				assignment: ProcessAssignment{
					ID:      bootstrap.ProcessID,
					Process: Process{ExecutionSpec: processcmd.ForShell("", "", "pipe")},
				},
			}
			action := ProcessAction{
				ID:         "act_after_execution_closed_" + test.name,
				ActionKind: test.kind,
				Seq:        1,
				Payload:    test.payload,
			}
			require.NoError(t, state.runApplyOnce(ctx, action))
			runner.terminalMu.Lock()
			override := runner.terminal
			runner.terminalMu.Unlock()
			require.Empty(t, override.State, "closed execution received terminal override: %+v", override)
			report, found, err := store.ReportBySlot(ctx, statedb.ReportActionTerminal, bootstrap.ProcessID, action.ID)
			require.NoError(t, err, "read action outcome")
			require.True(t, found, "read action outcome")
			var event daemonReportedEvent
			require.NoError(t, json.Unmarshal(report.Body, &event))
			require.Equal(t, test.wantEvent, event.Type, "closed action event = %+v", event)
			require.Equal(t, test.wantReason, event.StateReasonCode, "closed action event = %+v", event)
			require.Len(t, event.Result, 0, "daemon supplied canonical server result")
			stored, found, err := store.Action(ctx, action.ID)
			require.NoError(t, err, "read closed action boundary")
			require.True(t, found, "read closed action boundary")
			require.False(t, stored.EffectCommitted, "closed action crossed its effect boundary: %+v", stored)
		})
	}
}

func acceptedRunnerServerState(
	t *testing.T,
) (supervisorIdentityBootstrap, *statedb.Store, *statedb.Supervisor) {
	t.Helper()
	ctx := context.Background()
	bootstrap := supervisorIdentityBootstrap{
		OmnaraHome:           t.TempDir(),
		InstallationID:       "ins_runner_state",
		MachineID:            "mch_runner_state",
		ProcessID:            "prc_runner_state",
		SupervisorInstanceID: "supervisor-instance-runner-state",
		SupervisorToken:      "supervisor-token-runner-state",
	}
	machine, err := localstore.Machine(bootstrap.OmnaraHome, bootstrap.InstallationID, bootstrap.MachineID)
	require.NoError(t, err)
	store, err := statedb.Open(ctx, machine.StateDBPath(), bootstrap.InstallationID, bootstrap.MachineID)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	process := statedb.Process{
		ProcessID:            bootstrap.ProcessID,
		SupervisorInstanceID: bootstrap.SupervisorInstanceID,
		SupervisorToken:      bootstrap.SupervisorToken,
	}
	require.NoError(t, store.ReserveProcess(ctx, process))
	require.NoError(t, store.MarkPrepared(ctx, process.ProcessID, process.SupervisorInstanceID))
	require.NoError(t, store.MarkAccepted(ctx, process.ProcessID, process.SupervisorInstanceID))
	supervisor, err := statedb.OpenSupervisor(ctx, machine.StateDBPath(), bootstrap.InstallationID, bootstrap.MachineID,
		bootstrap.ProcessID, bootstrap.SupervisorInstanceID, bootstrap.SupervisorToken)
	require.NoError(t, err)
	t.Cleanup(func() { _ = supervisor.Close() })
	return bootstrap, store, supervisor
}

func commitRunnerExecution(t *testing.T, supervisor *statedb.Supervisor) {
	t.Helper()
	execute, err := supervisor.AuthorizeSpawnOnce(context.Background())
	require.NoError(t, err, "commit test execution")
	require.True(t, execute, "commit test execution")
	require.NoError(t, supervisor.RecordSpawned(context.Background(), "process_group", "123"))
}
