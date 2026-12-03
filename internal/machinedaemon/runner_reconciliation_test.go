package machinedaemon

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinedaemon/localipc"
	"github.com/omnara-ai/omnara/internal/machinedaemon/localstore"
	"github.com/omnara-ai/omnara/internal/machinedaemon/statedb"
	"github.com/stretchr/testify/require"
)

func TestEmptyRegistrationSnapshotIsAnExhaustiveEmptyArray(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := New(Config{OmnaraHome: t.TempDir()}, nil, nil)
	client.bootstrap = daemonBootstrap{
		InstallationID: "ins_empty_registration",
		MachineID:      "mch_empty_registration",
	}
	defer client.closeState()
	startup, err := client.scanLocalProcessesForRegistrationOnce(ctx)
	require.NoError(t, err)
	defer startup.releaseResources()
	require.NotNil(t, startup.Claims, "empty registration claims")
	require.Len(t, startup.Claims, 0, "empty registration claims")
}

func TestReleaseTerminationFailureKeepsSupervisorForReconciliation(
	t *testing.T,
) {
	t.Parallel()

	ctx := context.Background()
	const (
		processID            = "prc_release_termination_failure"
		supervisorInstanceID = "supervisor-release-termination-failure"
	)
	client := New(Config{OmnaraHome: t.TempDir()}, nil, nil)
	client.bootstrap = daemonBootstrap{
		InstallationID: "ins_release_termination_failure",
		MachineID:      "mch_release_termination_failure",
	}
	defer client.closeState()
	store, err := client.stateStore(ctx)
	require.NoError(t, err)
	require.NoError(t, store.ReserveProcess(ctx, statedb.Process{
		ProcessID:            processID,
		SupervisorInstanceID: supervisorInstanceID,
		SupervisorToken:      "supervisor-token-release-termination-failure",
	}))
	require.NoError(t, store.MarkPrepared(ctx, processID, supervisorInstanceID))
	require.NoError(t, store.MarkAccepted(ctx, processID, supervisorInstanceID))

	terminationErr := errors.New("injected reconciliation termination failure")
	runtime := &processRuntime{
		processID:            processID,
		supervisorInstanceID: supervisorInstanceID,
		runner: &recordingProcessRunner{
			terminateCalls: make(chan string, 1),
			terminateErr:   terminationErr,
			done:           make(chan struct{}),
		},
	}
	startup := localStartupState{
		Runners:       map[string]*processRuntime{processID: runtime},
		ForcedReports: make(map[string]struct{}),
	}
	err = client.applyProcessDisposition(
		ctx,
		&startup,
		ProcessReconciliationClaim{ProcessID: processID, SupervisorInstanceID: supervisorInstanceID},
		ProcessReconciliationDirective{
			ProcessID:            processID,
			SupervisorInstanceID: supervisorInstanceID,
			Disposition:          daemonprotocol.ProcessDispositionRelease,
		},
	)
	require.ErrorIs(t, err, terminationErr, "release error = %v", err)
	if startup.Runners[processID] != runtime {
		t.Fatal("failed termination discarded the live supervisor")
	}
	process, found, err := store.Process(ctx, processID)
	if err != nil || !found || !process.ServerReleased {
		t.Fatalf("released process state: found=%t process=%+v err=%v", found, process, err)
	}
}

func TestRegistrationRejectsMissingTerminalLifetimeLock(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := New(Config{OmnaraHome: t.TempDir()}, nil, nil)
	client.bootstrap = daemonBootstrap{
		InstallationID: "ins_missing_terminal_lock",
		MachineID:      "mch_missing_terminal_lock",
	}
	defer client.closeState()
	store, err := client.stateStore(ctx)
	require.NoError(t, err)
	const (
		processID            = "prc_missing_terminal_lock"
		supervisorInstanceID = "supervisor-instance-missing-terminal-lock"
	)
	require.NoError(t, store.ReserveProcess(ctx, statedb.Process{
		ProcessID:            processID,
		SupervisorInstanceID: supervisorInstanceID,
		SupervisorToken:      "supervisor-token-missing-terminal-lock",
	}))
	require.NoError(t, store.MarkPrepared(ctx, processID, supervisorInstanceID))
	require.NoError(t, store.MarkAccepted(ctx, processID, supervisorInstanceID))
	process, found, err := store.Process(ctx, processID)
	require.NoError(t, err, "read accepted process")
	require.True(t, found, "read accepted process")
	report, err := client.stoppedProcessTerminalReport(process)
	require.NoError(t, err)
	_, err = store.FreezeRecoveredTerminalReport(ctx, processID, supervisorInstanceID, report)
	require.NoError(t, err)
	require.NoError(t, store.MarkServerReleased(ctx, processID, supervisorInstanceID))

	startup, err := client.scanLocalProcessesForRegistrationOnce(ctx)
	startup.releaseResources()
	require.Error(t, err, "registration missing-lock error")
	require.Contains(t, err.Error(), "missing its lifetime lock", "registration missing-lock error")
}

func TestRegistrationReclaimsMissingPreparedLifetimeLock(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := New(Config{OmnaraHome: t.TempDir()}, nil, nil)
	client.bootstrap = daemonBootstrap{
		InstallationID: "ins_missing_prepared_lock",
		MachineID:      "mch_missing_prepared_lock",
	}
	defer client.closeState()
	store, err := client.stateStore(ctx)
	require.NoError(t, err)
	machine, err := client.machineStore()
	require.NoError(t, err)
	require.NoError(t, localstore.EnsurePrivateDir(machine.RunDir()))
	const (
		processID            = "prc_missing_prepared_lock"
		supervisorInstanceID = "supervisor-instance-missing-prepared-lock"
	)
	require.NoError(t, store.ReserveProcess(ctx, statedb.Process{
		ProcessID:            processID,
		SupervisorInstanceID: supervisorInstanceID,
		SupervisorToken:      "supervisor-token-missing-prepared-lock",
	}))
	require.NoError(t, store.MarkPrepared(ctx, processID, supervisorInstanceID))

	startup, err := client.scanLocalProcessesForRegistrationOnce(ctx)
	require.NoError(t, err)
	defer startup.releaseResources()
	require.Len(t, startup.Claims, 1, "missing prepared-lock claim")
	require.Equal(t, processID, startup.Claims[0].ProcessID, "missing prepared-lock claim")
	require.Equal(t, statedb.ProcessPrepared, startup.Claims[0].Phase, "missing prepared-lock claim")
	require.False(t, startup.Claims[0].SupervisorLive, "missing prepared-lock claim")
	require.NotNil(t, startup.stoppedLocks[processID], "missing prepared lifetime lock was not safely reacquired")
	require.NoError(t, client.recoverStoppedReleasedProcess(ctx, processID, supervisorInstanceID,
		startup.stoppedLocks[processID]))
	if _, found, err := store.Process(ctx, processID); err != nil || found {
		t.Fatalf("recovered prepared process: found=%t err=%v", found, err)
	}
}

type registrationProbeFixture struct {
	client          *Client
	store           *statedb.Store
	releaseLifetime func() error
	listener        localipc.Listener
}

func newRegistrationProbeFixture(
	t *testing.T,
	ctx context.Context,
	installationID, machineID string,
	process statedb.Process,
) registrationProbeFixture {
	t.Helper()
	client := New(Config{OmnaraHome: t.TempDir()}, nil, nil)
	client.bootstrap = daemonBootstrap{InstallationID: installationID, MachineID: machineID}
	store, err := client.stateStore(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.closeState() })
	require.NoError(t, store.ReserveProcess(ctx, process))
	require.NoError(t, store.MarkPrepared(ctx, process.ProcessID, process.SupervisorInstanceID))
	machine, err := client.machineStore()
	require.NoError(t, err)
	lockPath, err := machine.LifetimeLockPath(process.ProcessID)
	require.NoError(t, err)
	lifetime, err := localstore.TryAcquireLock(lockPath)
	require.NoError(t, err)
	releaseLifetime := sync.OnceValue(lifetime.ReleaseAndRemove)
	t.Cleanup(func() { _ = releaseLifetime() })
	endpoint, err := machine.ControlEndpointPath(process.ProcessID)
	require.NoError(t, err)
	listener, err := localipc.Listen(ctx, endpoint)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = listener.Close()
		_ = localipc.Cleanup(endpoint)
	})
	return registrationProbeFixture{
		client:          &client,
		store:           store,
		releaseLifetime: releaseLifetime,
		listener:        listener,
	}
}

func TestRegistrationRetriesSameCountSupervisorIdentityReplacement(
	t *testing.T,
) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const (
		installationID          = "ins_registration_identity_race"
		machineID               = "mch_registration_identity_race"
		processID               = "prc_registration_identity_race"
		oldSupervisorInstanceID = "supervisor-instance-registration-identity-old"
		oldSupervisorToken      = "supervisor-token-registration-identity-old"
		newSupervisorInstanceID = "supervisor-instance-registration-identity-new"
		newSupervisorToken      = "supervisor-token-registration-identity-new"
	)
	oldProcess := statedb.Process{
		ProcessID:            processID,
		SupervisorInstanceID: oldSupervisorInstanceID,
		SupervisorToken:      oldSupervisorToken,
	}
	fixture := newRegistrationProbeFixture(t, ctx, installationID, machineID, oldProcess)
	replacement := statedb.Process{
		ProcessID:            processID,
		SupervisorInstanceID: newSupervisorInstanceID,
		SupervisorToken:      newSupervisorToken,
	}
	serverDone := make(chan error, 1)
	// BeginReconciliation is sent only after registration reads Processes.
	// Replace before acknowledging so Snapshot must see the new supervisor.
	go func() {
		conn, acceptErr := fixture.listener.Accept()
		if acceptErr != nil {
			serverDone <- acceptErr
			return
		}
		defer conn.Close()
		var request runnerRequest
		if err := readRunnerMessage(ctx, conn, &request); err != nil {
			serverDone <- err
			return
		}
		if request.Method != "begin_reconciliation" ||
			request.SupervisorInstanceID != oldSupervisorInstanceID ||
			request.SupervisorToken != oldSupervisorToken {
			serverDone <- unexpectedRunnerRequestError(string(request.Method) + "/" + request.SupervisorInstanceID)
			return
		}
		if err := fixture.store.DeleteRejectedPreparationAfterArtifacts(ctx, processID,
			oldSupervisorInstanceID); err != nil {
			serverDone <- err
			return
		}
		if err := fixture.store.ReserveProcess(ctx, replacement); err != nil {
			serverDone <- err
			return
		}
		if err := fixture.store.MarkPrepared(ctx, processID, newSupervisorInstanceID); err != nil {
			serverDone <- err
			return
		}
		if err := fixture.releaseLifetime(); err != nil {
			serverDone <- err
			return
		}
		if err := writeRunnerMessage(ctx, conn, runnerResponse{OK: true}); err != nil {
			serverDone <- err
			return
		}
		for {
			if err := readRunnerMessage(ctx, conn, &request); err != nil {
				if errors.Is(err, io.EOF) {
					serverDone <- nil
				} else {
					serverDone <- err
				}
				return
			}
			if request.Method != "status" {
				serverDone <- unexpectedRunnerRequestError(request.Method)
				return
			}
			if err := writeRunnerMessage(ctx, conn, runnerResponse{OK: true}); err != nil {
				serverDone <- err
				return
			}
		}
	}()

	startup, err := fixture.client.scanLocalProcessesForRegistration(ctx)
	require.NoError(t, err)
	startup.releaseResources()
	select {
	case err := <-serverDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("stale supervisor reconciliation fence was not released")
	}
	require.Len(t, startup.Claims, 1, "registration claim after identity replacement")
	require.Equal(t, processID, startup.Claims[0].ProcessID, "registration claim after identity replacement")
	require.Equal(t, newSupervisorInstanceID, startup.Claims[0].SupervisorInstanceID,
		"registration claim after identity replacement")
	require.False(t, startup.Claims[0].SupervisorLive, "registration claim after identity replacement")
	_, found := startup.Runners[processID]
	require.False(t, found, "replacement process inherited the old supervisor")
}

func TestRunnerReconciliationSessionFencesMutationsUntilDisconnect(
	t *testing.T,
) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		installationID       = "ins_reconciliation"
		machineID            = "mch_reconciliation"
		processID            = "prc_reconciliation"
		supervisorInstanceID = "supervisor-instance-reconciliation"
		supervisorToken      = "supervisor-token-reconciliation"
	)
	root := t.TempDir()
	store, err := statedb.Open(ctx, filepath.Join(root, "state.sqlite"), installationID, machineID)
	require.NoError(t, err)
	defer store.Close()
	require.NoError(t, store.ReserveProcess(ctx, statedb.Process{
		ProcessID:            processID,
		SupervisorInstanceID: supervisorInstanceID,
		SupervisorToken:      supervisorToken,
	}))
	supervisor, err := statedb.OpenSupervisor(ctx, filepath.Join(root, "state.sqlite"), installationID, machineID,
		processID, supervisorInstanceID, supervisorToken)
	require.NoError(t, err)
	defer supervisor.Close()

	endpoint := filepath.Join(root, "runner.sock")
	listener, err := localipc.Listen(ctx, endpoint)
	require.NoError(t, err)
	defer listener.Close()
	defer localipc.Cleanup(endpoint)

	state := &runnerServerState{
		bootstrap: supervisorIdentityBootstrap{
			ProcessID:            processID,
			SupervisorInstanceID: supervisorInstanceID,
			SupervisorToken:      supervisorToken,
		},
		processState: supervisor,
		shutdown:     func() {},
		inflight:     make(map[string]*runnerActionCall),
		startedDone:  make(chan struct{}),
	}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go serveRunnerConn(ctx, conn, state)
		}
	}()

	owner := &ipcProcessRunner{
		endpoint:             endpoint,
		supervisorToken:      supervisorToken,
		supervisorInstanceID: supervisorInstanceID,
		done:                 make(chan struct{}),
	}
	require.NoError(t, owner.BeginReconciliation(ctx))

	require.Error(t, owner.Terminate(ctx, "test"), "terminate of an unstarted process unexpectedly succeeded")

	outsider := &ipcProcessRunner{
		endpoint:             endpoint,
		supervisorToken:      supervisorToken,
		supervisorInstanceID: supervisorInstanceID,
		done:                 make(chan struct{}),
	}
	result := make(chan error, 1)
	go func() {
		result <- outsider.Terminate(ctx, "test")
	}()
	select {
	case err := <-result:
		t.Fatalf("mutation crossed active reconciliation fence: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	require.NoError(t, owner.EndReconciliation())
	select {
	case err := <-result:
		require.Error(t, err, "terminate of an unstarted process unexpectedly succeeded")
	case <-time.After(time.Second):
		t.Fatal("mutation did not resume after reconciliation disconnect")
	}

	require.NoError(t, store.MarkPrepared(ctx, processID, supervisorInstanceID))
	require.NoError(t, store.MarkAccepted(ctx, processID, supervisorInstanceID))
	if execute, err := supervisor.AuthorizeSpawnOnce(ctx); err != nil || !execute {
		t.Fatalf("commit execution: execute=%t err=%v", execute, err)
	}
	require.NoError(t, owner.BeginReconciliation(ctx))
	terminalDone := make(chan struct{})
	go func() {
		defer close(terminalDone)
		state.finishStartWithoutExactOutcome(
			ctx,
			nil,
			processRunnerExit{
				State:              "failed",
				StateReasonCode:    "start_failed",
				StateReasonMessage: "test start failure",
				EndedAt:            time.Now().UTC(),
			},
			true,
		)
	}()
	time.Sleep(100 * time.Millisecond) //nolint:omnaralint // Go exposes no event for a goroutine parking at the fence.
	process, found, err := store.Process(ctx, processID)
	require.NoError(t, err, "read fenced process")
	require.True(t, found, "read fenced process")
	require.Equal(t, statedb.ProcessAccepted, process.Phase, "autonomous terminal write crossed reconciliation fence: %+v",
		process)
	select {
	case <-terminalDone:
		t.Fatal("autonomous terminal transition finished under the fence")
	default:
	}

	require.NoError(t, owner.EndReconciliation())
	select {
	case <-terminalDone:
	case <-time.After(time.Second):
		t.Fatal("autonomous terminal transition did not resume after the fence")
	}
	process, found, err = store.Process(ctx, processID)
	require.NoError(t, err, "read terminal process")
	require.True(t, found, "read terminal process")
	require.Equal(t, statedb.ProcessTerminal, process.Phase, "terminal process after fence = %+v", process)
	require.True(t, process.LocalClosed, "terminal process after fence = %+v", process)

	_ = listener.Close()
	select {
	case <-serveDone:
	case <-time.After(time.Second):
		t.Fatal("runner test server did not stop")
	}
}

func TestRegistrationRetriesSupervisorClosureDuringLivenessProbe(
	t *testing.T,
) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const (
		installationID       = "ins_registration_close_race"
		machineID            = "mch_registration_close_race"
		processID            = "prc_registration_close_race"
		supervisorInstanceID = "supervisor-instance-registration-close-race"
		supervisorToken      = "supervisor-token-registration-close-race"
	)
	process := statedb.Process{
		ProcessID:            processID,
		SupervisorInstanceID: supervisorInstanceID,
		SupervisorToken:      supervisorToken,
	}
	fixture := newRegistrationProbeFixture(t, ctx, installationID, machineID, process)
	require.NoError(t, fixture.store.MarkAccepted(ctx, processID, supervisorInstanceID))

	supervisorClosed := make(chan error, 1)
	go func() {
		conn, acceptErr := fixture.listener.Accept()
		if acceptErr != nil {
			supervisorClosed <- acceptErr
			return
		}
		defer conn.Close()
		var request runnerRequest
		if err := readRunnerMessage(ctx, conn, &request); err != nil {
			supervisorClosed <- err
			return
		}
		report, err := fixture.client.stoppedProcessTerminalReport(process)
		if err == nil {
			_, err = fixture.store.FreezeRecoveredTerminalReport(ctx, processID, supervisorInstanceID, report)
		}
		if err == nil {
			err = fixture.store.MarkContainmentEmpty(ctx, processID, supervisorInstanceID)
		}
		if err == nil {
			err = fixture.store.MarkRecoveredLocalClosed(ctx, processID, supervisorInstanceID)
		}
		if releaseErr := fixture.releaseLifetime(); err == nil {
			err = releaseErr
		}
		supervisorClosed <- err
	}()

	startup, err := fixture.client.scanLocalProcessesForRegistration(ctx)
	require.NoError(t, err)
	defer startup.releaseResources()
	require.NoError(t, <-supervisorClosed)
	require.Len(t, startup.Claims, 1, "registration claim after supervisor closure")
	require.Equal(t, processID, startup.Claims[0].ProcessID, "registration claim after supervisor closure")
	require.Equal(t, statedb.ProcessTerminal, startup.Claims[0].Phase, "registration claim after supervisor closure")
	require.False(t, startup.Claims[0].SupervisorLive, "registration claim after supervisor closure")
}
