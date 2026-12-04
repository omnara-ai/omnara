//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

func liveProcessReconciliationClaimForTest(
	processID uuid.UUID,
	actions ...executionstore.ProcessActionReconciliationClaim,
) executionstore.ProcessReconciliationClaim {
	return executionstore.ProcessReconciliationClaim{
		ProcessID:            processID,
		SupervisorInstanceID: "test-supervisor-instance",
		Phase:                daemonprotocol.ProcessPhaseAccepted,
		SupervisorLive:       true,
		ExecutionCommitted:   true,
		Actions:              actions,
	}
}

func terminalProcessReconciliationClaimForTest(processID uuid.UUID) executionstore.ProcessReconciliationClaim {
	return executionstore.ProcessReconciliationClaim{
		ProcessID:             processID,
		SupervisorInstanceID:  "test-supervisor-instance",
		Phase:                 daemonprotocol.ProcessPhaseTerminal,
		ExecutionCommitted:    true,
		ActionAdmissionClosed: true,
	}
}

func processReconciliationDirectiveForTest(
	t *testing.T,
	reconciliation executionstore.DaemonRuntimeReconciliation,
	processID uuid.UUID,
) executionstore.ProcessReconciliationDirective {
	t.Helper()
	for _, disposition := range reconciliation.Processes {
		if disposition.ProcessID == processID {
			return disposition
		}
	}
	t.Fatalf("no reconciliation directive for process %s in %+v", processID, reconciliation)
	return executionstore.ProcessReconciliationDirective{}
}

func TestDaemonRuntimeUpdatesMachineLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	mustCreateProjectOperatorUser(t, ctx, store, "runtime-machine@example.com", "Runtime Machine Tester")
	createdMachine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Runtime Machine",
		IdempotencyKey: "idem-runtime-machine",
	})
	require.NoError(t, err, "create machine")
	_, machine, err := store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachineID:      createdMachine.ID,
		IdempotencyKey: "idem-pmg-runtime-machine",
	})
	require.NoError(t, err, "create project machine grant")
	token, err := store.Execution().CreateBYOMachineDaemonToken(ctx, executionstore.CreateBYOMachineDaemonTokenInput{
		OrgID:     testOrgID,
		MachineID: createdMachine.ID,
		Name:      "daemon",
	})
	require.NoError(t, err, "create daemon token")
	runtimeA, err := store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            createdMachine.OrgID,
		MachineID:        createdMachine.ID,
		DaemonTokenID:    token.Record.ID,
		DaemonInstanceID: testID("daemon-runtime-machine-a"),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
		ObservedPlatform: json.RawMessage(`{"os":"linux","arch":"amd64"}`),
	})
	require.NoError(t, err, "register first daemon runtime")
	assertMachineState(t, ctx, store, machine.ID, executionstore.MachineLifecycleStateActive,
		executionstore.MachineConnectionStateOnline)
	assertMachineObservedPlatform(t, ctx, store, machine.ID, "linux", "amd64")
	_, err = store.Execution().HeartbeatDaemonRuntime(ctx, executionstore.DaemonRuntimeLeaseInput{
		Authority: executionstore.DaemonRuntimeAuthority{
			OrgID:           createdMachine.OrgID,
			MachineID:       createdMachine.ID,
			DaemonRuntimeID: runtimeA.ID,
			DaemonTokenID:   token.Record.ID,
		},
		DaemonInstanceID: testID("daemon-runtime-machine-a"),
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
		ObservedPlatform: json.RawMessage(`{"os":"darwin","arch":"arm64"}`),
	})
	require.NoError(t, err, "heartbeat daemon runtime")
	assertMachineObservedPlatform(t, ctx, store, machine.ID, "darwin", "arm64")
	runtimeB, err := store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            createdMachine.OrgID,
		MachineID:        createdMachine.ID,
		DaemonTokenID:    token.Record.ID,
		DaemonInstanceID: testID("daemon-runtime-machine-b"),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "register replacement daemon runtime")
	assertMachineState(t, ctx, store, machine.ID, executionstore.MachineLifecycleStateActive,
		executionstore.MachineConnectionStateOnline)
	if _, err := store.Execution().EndDaemonRuntime(ctx, executionstore.DaemonRuntimeAuthority{
		OrgID:           createdMachine.OrgID,
		MachineID:       createdMachine.ID,
		DaemonRuntimeID: runtimeA.ID,
		DaemonTokenID:   token.Record.ID,
	}); err == nil {
		t.Fatalf("ending superseded runtime should fail lease check")
	} else if !errors.Is(err, storeerr.ErrDaemonRuntimeUnregistered) {
		t.Fatalf("ending superseded runtime error = %v, want ErrDaemonRuntimeUnregistered", err)
	}
	assertMachineState(t, ctx, store, machine.ID, executionstore.MachineLifecycleStateActive,
		executionstore.MachineConnectionStateOnline)
	_, err = store.Execution().EndDaemonRuntime(ctx, executionstore.DaemonRuntimeAuthority{
		OrgID:           createdMachine.OrgID,
		MachineID:       createdMachine.ID,
		DaemonRuntimeID: runtimeB.ID,
		DaemonTokenID:   token.Record.ID,
	})
	require.NoError(t, err, "end active daemon runtime")
	assertMachineState(t, ctx, store, machine.ID, executionstore.MachineLifecycleStateActive,
		executionstore.MachineConnectionStateOffline)
}

func TestDaemonRuntimeVersionPersistsPerInstance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "runtime-version")

	if _, err := fixture.Store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            fixture.OrgID,
		MachineID:        fixture.MachineID,
		DaemonTokenID:    fixture.TokenID,
		DaemonInstanceID: fixture.DaemonID,
		DaemonVersion:    "2.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	}); !errors.Is(err, storeerr.ErrDaemonInstanceSuperseded) {
		t.Fatalf("conflicting daemon version error = %v, want ErrDaemonInstanceSuperseded", err)
	}
	replacement, err := fixture.Store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            fixture.OrgID,
		MachineID:        fixture.MachineID,
		DaemonTokenID:    fixture.TokenID,
		DaemonInstanceID: testID(t.Name() + "-replacement"),
		DaemonVersion:    "0.0.0-dev",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "register replacement daemon runtime")
	if replacement.ID == fixture.RuntimeID || replacement.DaemonVersion != "0.0.0-dev" {
		t.Fatalf("replacement runtime = %+v, want new development runtime", replacement)
	}
	version, registered, err := fixture.Store.Execution().RegisteredDaemonRuntimeVersion(ctx,
		fixture.authorityForRuntime(replacement.ID))
	require.NoError(t, err, "get replacement daemon runtime version")
	require.True(t, registered, "replacement runtime version")
	require.Equal(t, "0.0.0-dev", version, "replacement runtime version")
}

func TestRegisterDaemonRuntimeRejectsInvalidVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "invalid-runtime-version")
	_, err := fixture.Store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            fixture.OrgID,
		MachineID:        fixture.MachineID,
		DaemonTokenID:    fixture.TokenID,
		DaemonInstanceID: fixture.DaemonID,
		DaemonVersion:    "1.2",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.Error(t, err, "register invalid version error")
	require.Contains(t, err.Error(), "daemon version", "register invalid version error")
}

func TestLostProcessAcceptAcknowledgementRecoversThroughRegistration(
	t *testing.T,
) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "lost-process-accept-ack")
	process, err := startProcessForTest(
		ctx,
		fixture.Store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    createToolCallForProcessTest(t, ctx, fixture, "lost-process-accept-ack-start", "run_command"),
			RuntimeLockID: fixture.Lock.ID,
		},
		executionstore.CreateProcessInput{
			ExecutionSpec:         processcmd.ForShell("sleep 1", "sh", ""),
			AgentMachineBindingID: fixture.BindingID,
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err, "start process")
	fixture.mustAcceptProcess(t, ctx, process.ID)

	registration, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: fixture.DaemonID,
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
			ProcessClaims: []executionstore.ProcessReconciliationClaim{{
				ProcessID:            process.ID,
				SupervisorInstanceID: "prepared-supervisor-instance",
				Phase:                daemonprotocol.ProcessPhasePrepared,
				SupervisorLive:       true,
			}},
		},
	)
	require.NoError(t, err, "reconcile lost process acceptance acknowledgement")
	disposition := processReconciliationDirectiveForTest(t, registration.Reconciliation, process.ID)
	require.Equal(t, daemonprotocol.ProcessDispositionStart, disposition.Disposition,
		"lost-ack process disposition = %+v, want start", disposition)
	offers, err := fixture.Store.Execution().ListDaemonProcessOffers(ctx,
		executionstore.DaemonWorkInput{Authority: fixture.authorityForRuntime(registration.Runtime.ID), Limit: 1})
	require.NoError(t, err, "list offers after lost-ack reconciliation")
	require.Len(t, offers, 0, "accepted process returned through normal offers")
}

func TestRegisterDaemonRuntimeLeavesReadyAgentMachineBindingsAttached(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	_, err := store.Identity().CreateVerifiedUser(
		ctx,
		storagetest.CreateVerifiedUserInput{Email: "runtime-bindings@example.com", DisplayName: "Runtime Bindings Tester"},
	)
	require.NoError(t, err, "create user")
	machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Runtime Bindings Machine",
		IdempotencyKey: "idem-runtime-bindings-machine",
	})
	require.NoError(t, err, "create machine")
	grant, _, err := store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachineID:      machine.ID,
		IdempotencyKey: "idem-runtime-bindings-grant",
	})
	require.NoError(t, err, "create project machine grant")
	firstAgent := mustCreateAgent(t, ctx, store)
	secondAgent := mustCreateAgent(t, ctx, store)
	_, err = executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               firstAgent,
			ProjectMachineGrantID: grant.ID,
			BindingKind:           "explicit",
		},
	)
	require.NoError(t, err, "bind first attached machine")
	_, err = executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               secondAgent,
			ProjectMachineGrantID: grant.ID,
			BindingKind:           "explicit",
		},
	)
	require.NoError(t, err, "bind second attached machine")
	token, err := store.Execution().CreateBYOMachineDaemonToken(ctx, executionstore.CreateBYOMachineDaemonTokenInput{
		OrgID:     testOrgID,
		MachineID: machine.ID,
		Name:      "daemon",
	})
	require.NoError(t, err, "create daemon token")
	_, err = store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            testOrgID,
		MachineID:        machine.ID,
		DaemonTokenID:    token.Record.ID,
		DaemonInstanceID: testID("daemon-runtime-bindings"),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "register daemon runtime")
	var attachedCount int
	require.NoError(t, store.pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_machine_bindings
WHERE project_id = $1 AND machine_id = $2 AND state = 'attached'
	`, testProjectID, machine.ID).
		Scan(&attachedCount), "count attached bindings")
	require.Equal(t, 2, attachedCount, "attached bindings")
}

func TestRevokeBYOMachineDaemonTokenEndsRuntimeAndBlocksProcessStart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "revoke_token_runtime")

	if _, err := fixture.Store.Execution().RevokeBYOMachineDaemonToken(ctx, testOrgID, fixture.MachineID,
		fixture.TokenID, "revoked"); err != nil {
		t.Fatalf("revoke daemon token: %v", err)
	}
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, executionstore.MachineLifecycleStateActive,
		executionstore.MachineConnectionStateOffline)

	_, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    createToolCallForProcessTest(t, ctx, fixture, "revoke_token_runtime_start", "run_command"),
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("bash", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
	})
	require.ErrorIs(t, err, storeerr.ErrMachineNotReachable,
		"start process after daemon token revoke error = %v, want ErrMachineNotReachable", err)
}

func TestDaemonRuntimeCredentialRotationPreservesIdentityAndRevocationOwnership(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "revoke_token_runtime_isolation")
	publisher := &recordingPostCommitPublisher{}
	store := newIntegrationStore(fixture.Store.pool, storage.WithPostCommitPublisher(publisher))
	replacementToken, err := store.Execution().CreateBYOMachineDaemonToken(
		ctx,
		executionstore.CreateBYOMachineDaemonTokenInput{
			OrgID:     testOrgID,
			MachineID: fixture.MachineID,
			Name:      "replacement-token",
		},
	)
	require.NoError(t, err, "create replacement token")

	refreshed, err := store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            fixture.OrgID,
		MachineID:        fixture.MachineID,
		DaemonTokenID:    replacementToken.Record.ID,
		DaemonInstanceID: fixture.DaemonID,
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "refresh daemon runtime with replacement token")
	require.Equal(t, fixture.RuntimeID, refreshed.ID, "refreshed runtime id")
	require.Equal(t, replacementToken.Record.ID, refreshed.DaemonTokenID, "refreshed runtime daemon token id")

	_, err = store.Execution().RevokeBYOMachineDaemonToken(ctx, testOrgID, fixture.MachineID, fixture.TokenID,
		"old_credential_revoked")
	require.NoError(t, err, "revoke old daemon token")
	var activeState executionstore.DaemonRuntimeState
	require.NoError(t, store.pool.QueryRow(ctx, `
SELECT state
FROM daemon_runtimes
WHERE org_id = $1 AND machine_id = $2 AND id = $3
`, testOrgID, fixture.MachineID, fixture.RuntimeID).
		Scan(&activeState), "load runtime state after old token revoke")
	require.Equal(t, executionstore.DaemonRuntimeStateActive, activeState, "runtime state after old token revoke")
	require.Equal(t, 0, publisher.runtimeEndedCount(fixture.RuntimeID),
		"runtime-ended notifications after old token revoke")

	_, err = store.Execution().RevokeBYOMachineDaemonToken(ctx, testOrgID, fixture.MachineID,
		replacementToken.Record.ID, "current_credential_revoked")
	require.NoError(t, err, "revoke current daemon token")
	require.NoError(t, store.pool.QueryRow(ctx, `
SELECT state
FROM daemon_runtimes
WHERE org_id = $1 AND machine_id = $2 AND id = $3
`, testOrgID, fixture.MachineID, fixture.RuntimeID).
		Scan(&activeState), "load runtime state after current token revoke")
	require.Equal(t, executionstore.DaemonRuntimeStateEnded, activeState, "runtime state after current token revoke")
	require.Equal(t, 1, publisher.runtimeEndedCount(fixture.RuntimeID),
		"runtime-ended notifications after current token revoke")
}

func TestDaemonRuntimeCredentialTransferRevokesOldRuntimeAuthority(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "runtime_credential_authority")
	replacementToken, err := fixture.Store.Execution().CreateBYOMachineDaemonToken(
		ctx,
		executionstore.CreateBYOMachineDaemonTokenInput{
			OrgID:     fixture.OrgID,
			MachineID: fixture.MachineID,
			Name:      "replacement-authority",
		},
	)
	require.NoError(t, err, "create replacement daemon token")
	replacementAuthority := fixture.authority()
	replacementAuthority.DaemonTokenID = replacementToken.Record.ID

	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		ToolCallID: createToolCallForProcessTest(t, ctx, fixture, "runtime_credential_authority_process",
			"run_command"),
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("cat", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
	})
	require.NoError(t, err, "start process")
	if offers, err := fixture.Store.Execution().ListDaemonProcessOffers(ctx,
		executionstore.DaemonWorkInput{Authority: replacementAuthority, Limit: 10}); err != nil || len(offers) != 0 {
		t.Fatalf("replacement token offers before transfer = %+v err=%v, want none", offers, err)
	}
	if _, found, err := fixture.Store.Execution().AcceptDaemonProcess(ctx, executionstore.AcceptDaemonProcessInput{
		Authority: replacementAuthority,
		ProcessID: process.ID,
	}); err != nil || found {
		t.Fatalf("replacement token accept before transfer found=%v err=%v, want rejected", found, err)
	}
	_, err = fixture.Store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		Authority:       replacementAuthority,
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		SourceStartedAt: fixture.Now.Add(time.Second),
	})
	require.ErrorIs(t, err, storeerr.ErrDaemonRuntimeUnregistered, "replacement token report before transfer error")

	refreshed, err := fixture.Store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            fixture.OrgID,
		MachineID:        fixture.MachineID,
		DaemonTokenID:    replacementToken.Record.ID,
		DaemonInstanceID: fixture.DaemonID,
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "transfer daemon runtime authority")
	if refreshed.ID != fixture.RuntimeID || refreshed.DaemonTokenID != replacementToken.Record.ID {
		t.Fatalf("refreshed runtime = %+v, want same runtime with replacement token", refreshed)
	}

	oldAuthority := fixture.authority()
	if offers, err := fixture.Store.Execution().ListDaemonProcessOffers(ctx,
		executionstore.DaemonWorkInput{Authority: oldAuthority, Limit: 10}); err != nil || len(offers) != 0 {
		t.Fatalf("old token offers after transfer = %+v err=%v, want none", offers, err)
	}
	if _, found, err := fixture.Store.Execution().AcceptDaemonProcess(ctx, executionstore.AcceptDaemonProcessInput{
		Authority: oldAuthority,
		ProcessID: process.ID,
	}); err != nil || found {
		t.Fatalf("old token accept after transfer found=%v err=%v, want rejected", found, err)
	}
	_, err = fixture.Store.Execution().HeartbeatDaemonRuntime(ctx, executionstore.DaemonRuntimeLeaseInput{
		Authority:        oldAuthority,
		DaemonInstanceID: fixture.DaemonID,
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.ErrorIs(t, err, storeerr.ErrDaemonRuntimeUnregistered, "old token heartbeat after transfer error")
	_, err = fixture.Store.Execution().EndDaemonRuntime(ctx, oldAuthority)
	require.ErrorIs(t, err, storeerr.ErrDaemonRuntimeUnregistered, "old token end after transfer error")
	_, err = fixture.Store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		Authority:       oldAuthority,
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		SourceStartedAt: fixture.Now.Add(time.Second),
	})
	require.ErrorIs(t, err, storeerr.ErrDaemonRuntimeUnregistered, "old token process report after transfer error")

	if _, found, err := fixture.Store.Execution().AcceptDaemonProcess(ctx, executionstore.AcceptDaemonProcessInput{
		Authority: replacementAuthority,
		ProcessID: process.ID,
	}); err != nil || !found {
		t.Fatalf("replacement token accept after transfer found=%v err=%v, want accepted", found, err)
	}
	_, err = fixture.Store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		Authority:       replacementAuthority,
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		SourceStartedAt: fixture.Now.Add(time.Second),
	})
	require.NoError(t, err, "replacement token process report after transfer")
	actionToolCallID := createToolCallForProcessTest(t, ctx, fixture, "runtime_credential_authority_action",
		"write_process")
	action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"hello"}`))
	if offers, err := fixture.Store.Execution().ListDaemonProcessActionOffers(ctx,
		executionstore.DaemonWorkInput{Authority: oldAuthority, Limit: 10}); err != nil || len(offers) != 0 {
		t.Fatalf("old token action offers after transfer = %+v err=%v, want none", offers, err)
	}
	if _, found, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: oldAuthority,
			ProcessID: process.ID,
			ID:        action.ID,
		},
	); err != nil || found {
		t.Fatalf("old token action accept after transfer found=%v err=%v, want rejected", found, err)
	}
	if _, found, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: replacementAuthority,
			ProcessID: process.ID,
			ID:        action.ID,
		},
	); err != nil || !found {
		t.Fatalf("replacement token action accept after transfer found=%v err=%v, want accepted", found, err)
	}
	report := executionstore.CompleteDaemonProcessActionInput{
		Authority: replacementAuthority,
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		ProcessID: process.ID,
		ID:        action.ID,
		Result:    json.RawMessage(`{}`),
	}
	oldReport := report
	oldReport.Authority = oldAuthority
	_, err = fixture.Store.Execution().ApplyDaemonProcessAction(ctx, oldReport)
	require.ErrorIs(t, err, storeerr.ErrDaemonRuntimeUnregistered, "old token action report after transfer error")
	_, err = fixture.Store.Execution().ApplyDaemonProcessAction(ctx, report)
	require.NoError(t, err, "replacement token action report after transfer")
}

func TestDaemonRuntimeCredentialTransferFencesConcurrentOldTokenWork(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fixture := newProcessDaemonFixture(t, ctx, "runtime_credential_transfer_contention")
	activeProcess, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    createToolCallForProcessTest(t, ctx, fixture, "runtime_credential_transfer_active", "run_command"),
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("cat", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
	})
	require.NoError(t, err, "start active process")
	if _, found, err := fixture.Store.Execution().AcceptDaemonProcess(ctx, executionstore.AcceptDaemonProcessInput{
		Authority: fixture.authority(),
		ProcessID: activeProcess.ID,
	}); err != nil || !found {
		t.Fatalf("accept active process found=%v err=%v", found, err)
	}
	fixture.mustMarkProcessStarted(t, ctx, activeProcess.ID, fixture.Now.Add(time.Second))
	queuedProcess, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    createToolCallForProcessTest(t, ctx, fixture, "runtime_credential_transfer_queued", "run_command"),
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo queued", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
	})
	require.NoError(t, err, "start queued process")
	replacementToken, err := fixture.Store.Execution().CreateBYOMachineDaemonToken(
		ctx,
		executionstore.CreateBYOMachineDaemonTokenInput{
			OrgID:     fixture.OrgID,
			MachineID: fixture.MachineID,
			Name:      "contended-replacement-authority",
		},
	)
	require.NoError(t, err, "create replacement daemon token")

	agentBlocker, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin credential transfer agent blocker")
	defer func() { _ = agentBlocker.Rollback(ctx) }()
	_, err = agentBlocker.Exec(ctx, `SELECT id FROM agents WHERE project_id = $1 AND id = $2 FOR UPDATE`, testProjectID,
		fixture.AgentID)
	require.NoError(t, err, "lock agent for credential transfer")

	const applicationName = "daemon-credential-transfer-contention"
	writerConfig := fixture.Store.pool.Config()
	writerConfig.MaxConns = 1
	writerConfig.ConnConfig.RuntimeParams["application_name"] = applicationName
	writerPool, err := pgxpool.NewWithConfig(ctx, writerConfig)
	require.NoError(t, err, "open credential transfer writer pool")
	t.Cleanup(writerPool.Close)
	type registrationResult struct {
		record executionstore.DaemonRuntimeRegistrationRecord
		err    error
	}
	registrationDone := make(chan registrationResult, 1)
	go func() {
		record, registerErr := newIntegrationStore(writerPool).Execution().RegisterDaemonRuntimeWithReconciliation(
			context.Background(),
			executionstore.RegisterDaemonRuntimeInput{
				OrgID:            fixture.OrgID,
				MachineID:        fixture.MachineID,
				DaemonTokenID:    replacementToken.Record.ID,
				DaemonInstanceID: fixture.DaemonID,
				DaemonVersion:    "1.0.0",
				LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
				ProcessClaims: []executionstore.ProcessReconciliationClaim{
					liveProcessReconciliationClaimForTest(activeProcess.ID),
				},
			},
		)
		registrationDone <- registrationResult{record: record, err: registerErr}
	}()
	integrationdb.WaitForApplicationLockWaiter(t, ctx, fixture.Store.pool, applicationName)

	type acceptResult struct {
		found bool
		err   error
	}
	acceptDone := make(chan acceptResult, 1)
	go func() {
		_, found, acceptErr := fixture.Store.Execution().AcceptDaemonProcess(context.Background(),
			executionstore.AcceptDaemonProcessInput{Authority: fixture.authority(), ProcessID: queuedProcess.ID})
		acceptDone <- acceptResult{found: found, err: acceptErr}
	}()
	reportDone := make(chan error, 1)
	go func() {
		_, reportErr := fixture.Store.Execution().MarkProcessStarted(
			context.Background(),
			executionstore.MarkProcessStartedInput{
				Authority:       fixture.authority(),
				ProjectID:       testProjectID,
				AgentID:         fixture.AgentID,
				ID:              activeProcess.ID,
				SourceStartedAt: fixture.Now.Add(time.Second),
			},
		)
		reportDone <- reportErr
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.Store.pool, "LockMachineForRuntimeRegistration", 2)
	require.NoError(t, agentBlocker.Commit(ctx), "release credential transfer agent blocker")
	registration := <-registrationDone
	require.NoError(t, registration.err, "transfer daemon credential under contention")
	if registration.record.Runtime.ID != fixture.RuntimeID ||
		registration.record.Runtime.DaemonTokenID != replacementToken.Record.ID {
		t.Fatalf("credential transfer registration = %+v", registration.record.Runtime)
	}
	accepted := <-acceptDone
	require.NoError(t, accepted.err, "old token accept after concurrent transfer found")
	require.False(t, accepted.found, "old token accept after concurrent transfer found")
	require.ErrorIs(t, <-reportDone, storeerr.ErrDaemonRuntimeUnregistered,
		"old token report after concurrent transfer error")
}

func TestMachineRuntimeLifecycleOperationsDoNotDeadlockUnderContention(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "machine_runtime_lock_contention")
	expireDaemonRuntimeForTest(t, ctx, fixture)
	contendedCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	errs := make(chan error, 2)
	go func() {
		_, err := fixture.Store.Execution().EndExpiredDaemonRuntimes(contendedCtx, 10)
		errs <- err
	}()
	go func() {
		_, err := fixture.Store.Execution().RevokeBYOMachineDaemonToken(contendedCtx, testOrgID, fixture.MachineID,
			fixture.TokenID, "contended_revoke")

		if storeerr.IsNotFound(err) {
			err = nil
		}
		errs <- err
	}()
	for range 2 {
		require.NoError(t, <-errs, "contended machine/runtime lifecycle operation failed")
	}
}

func TestFreshDaemonRuntimePredicateBlocksStaleActiveRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "stale_active_runtime")

	expireDaemonRuntimeForTest(t, ctx, fixture)

	_, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    createToolCallForProcessTest(t, ctx, fixture, "stale_active_runtime_start", "run_command"),
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("bash", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
	})
	require.ErrorIs(t, err, storeerr.ErrMachineNotReachable,
		"start process with stale active daemon runtime error = %v, want ErrMachineNotReachable", err)
}

func TestRuntimeRegistrationReoffersTerminalRead(t *testing.T) {
	t.Parallel()
	for _, accepted := range []bool{false, true} {
		name := "queued"
		if accepted {
			name = "accepted"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newProcessDaemonFixture(t, ctx, "terminal_read_reconnect_"+name)
			process, action, toolCallID :=
				createTerminalProcessActionForLifecycleTest(t, ctx, fixture, "terminal_read_reconnect_"+name,
					"read_process", executionstore.ProcessActionKindRead, accepted)
			registration, err :=
				fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
					ctx,
					executionstore.RegisterDaemonRuntimeInput{
						OrgID:            fixture.OrgID,
						MachineID:        fixture.MachineID,
						DaemonTokenID:    fixture.TokenID,
						DaemonInstanceID: testID(t.Name() + "-replacement"),
						DaemonVersion:    "1.0.0",
						LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
						ProcessClaims: []executionstore.ProcessReconciliationClaim{
							terminalProcessReconciliationClaimForTest(process.ID),
						},
					},
				)
			require.NoError(t, err, "register replacement runtime")
			disposition := processReconciliationDirectiveForTest(t, registration.Reconciliation, process.ID)
			require.Equal(t, daemonprotocol.ProcessDispositionRelease, disposition.Disposition,
				"terminal process disposition = %+v", disposition)
			require.Len(t, disposition.Actions, 0, "terminal process disposition = %+v", disposition)
			updated, found, err :=
				fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
			require.NoError(t, err, "get terminal read action")
			require.True(t, found, "terminal read after reconnect = found %+v", updated)
			require.Equal(t, action.ID, updated.ID, "terminal read after reconnect = found %+v", updated)
			require.Equal(t, executionstore.ProcessActionStateQueued, updated.State, "terminal read after reconnect = found %+v",
				updated)
			require.Empty(t, updated.StateReasonCode, "terminal read after reconnect = found %+v", updated)
			offers, err := fixture.Store.Execution().ListDaemonProcessActionOffers(ctx, executionstore.DaemonWorkInput{
				Authority: fixture.authorityForRuntime(registration.Runtime.ID),
				Limit:     10,
			})
			require.NoError(t, err, "list terminal read offers")
			require.Len(t, offers, 1, "terminal read offers")
			require.Equal(t, action.ID, offers[0].ID, "terminal read offers")
		})
	}
}

func TestRuntimeRegistrationRetainsTerminalMutationEvidence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "terminal_mutation_reconnect")
	process, action, toolCallID :=
		createTerminalProcessActionForLifecycleTest(t, ctx, fixture, "terminal_mutation_reconnect", "write_process",
			executionstore.ProcessActionKindWrite, true)
	claim := terminalProcessReconciliationClaimForTest(process.ID)
	claim.Actions = []executionstore.ProcessActionReconciliationClaim{{
		ProcessActionID: action.ID,
		Seq:             action.Seq,
		ActionKind:      action.ActionKind,
		Position:        daemonprotocol.ActionPositionTerminal,
	}}
	registration, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: testID(t.Name() + "-replacement"),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
			ProcessClaims:    []executionstore.ProcessReconciliationClaim{claim},
		},
	)
	require.NoError(t, err, "register replacement runtime")
	disposition := processReconciliationDirectiveForTest(t, registration.Reconciliation, process.ID)
	require.Equal(t, daemonprotocol.ProcessDispositionRelease, disposition.Disposition,
		"terminal mutation disposition = %+v", disposition)
	require.Len(t, disposition.Actions, 1, "terminal mutation disposition = %+v", disposition)
	require.Equal(t, action.ID, disposition.Actions[0].ProcessActionID, "terminal mutation disposition = %+v", disposition)
	require.Equal(t, daemonprotocol.ActionDispositionRetain, disposition.Actions[0].Disposition,
		"terminal mutation disposition = %+v", disposition)
	updated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		toolCallID)
	require.NoError(t, err, "get terminal mutation")
	require.True(t, found, "terminal mutation after reconnect = found %+v", updated)
	require.Equal(t, action.ID, updated.ID, "terminal mutation after reconnect = found %+v", updated)
	require.Equal(t, executionstore.ProcessActionStateAccepted, updated.State,
		"terminal mutation after reconnect = found %+v", updated)
	require.Empty(t, updated.StateReasonCode, "terminal mutation after reconnect = found %+v", updated)
}

func TestRuntimeRegistrationResolvesTerminalMutationWithoutLocalState(
	t *testing.T,
) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "terminal_mutation_missing_local")
	process, action, toolCallID :=
		createTerminalProcessActionForLifecycleTest(t, ctx, fixture, "terminal_mutation_missing_local", "write_process",
			executionstore.ProcessActionKindWrite, true)
	_, err := fixture.Store.pool.Exec(ctx, `
UPDATE processes
SET last_activity_at = statement_timestamp() - interval '20 minutes'
WHERE id = $1
`, process.ID)
	require.NoError(t, err, "backdate process activity")
	var activityBefore time.Time
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT last_activity_at FROM processes WHERE id = $1
`, process.ID).Scan(&activityBefore), "load process activity before reconciliation")
	registration, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: testID(t.Name() + "-replacement"),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
		},
	)
	require.NoError(t, err, "register replacement runtime")
	var activityAfter time.Time
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT last_activity_at FROM processes WHERE id = $1
`, process.ID).Scan(&activityAfter), "load process activity after reconciliation")
	require.True(t, activityAfter.After(activityBefore),
		"process activity after accepted action reconciliation = %s, want after %s", activityAfter, activityBefore)
	updated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		toolCallID)
	require.NoError(t, err, "get terminal mutation")
	require.True(t, found, "terminal mutation after reconnect = found %+v", updated)
	require.Equal(t, action.ID, updated.ID, "terminal mutation after reconnect = found %+v", updated)
	require.Equal(t, executionstore.ProcessActionStateUnknown, updated.State,
		"terminal mutation after reconnect = found %+v", updated)
	require.Equal(t, executionstore.LocalProcessMissingAfterDaemonReconnectReason, updated.StateReasonCode,
		"terminal mutation after reconnect = found %+v", updated)
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get terminal mutation tool call")
	assertCompletedProcessActionResult(t, fixture.Store, fixture.AgentID, toolCall,
		executionstore.ProcessActionStateUnknown)

	readToolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "terminal_mutation_missing_local_read")
	read := fixture.mustCreateProcessAction(t, ctx, readToolCallID, process.ID, executionstore.ProcessActionKindRead,
		json.RawMessage(`{}`))
	offers, err := fixture.Store.Execution().ListDaemonProcessActionOffers(ctx,
		executionstore.DaemonWorkInput{Authority: fixture.authorityForRuntime(registration.Runtime.ID), Limit: 10})
	require.NoError(t, err, "list reads after mutation resolution")
	require.Len(t, offers, 1, "read offers after mutation resolution")
	require.Equal(t, read.ID, offers[0].ID, "read offers after mutation resolution")
}

func TestReplacementRuntimeWithoutProcessClaimFailsReadAction(t *testing.T) {
	t.Parallel()
	for _, accepted := range []bool{false, true} {
		t.Run(fmt.Sprintf("accepted=%t", accepted), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			key := fmt.Sprintf("runtime_read_unknown_%t", accepted)
			fixture := newProcessDaemonFixture(t, ctx, key)
			toolCallIDs := createToolCallBatchForProcessTest(t, ctx, fixture, key, []processToolCallBatchItem{
				builtInProcessToolCallBatchItem(key+"_process", "run_command"),
				builtInProcessToolCallBatchItem(key, "read_process"),
			})
			processToolCallID, toolCallID := toolCallIDs[0], toolCallIDs[1]

			process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
			fixture.mustAcceptProcess(t, ctx, uuid.Nil)
			markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(1500*time.Millisecond))
			action := fixture.mustCreateProcessAction(t, ctx, toolCallID, process.ID,
				executionstore.ProcessActionKindRead, json.RawMessage(`{"cursor":0,"wait_ms":1000}`))
			if accepted {
				fixture.mustAcceptProcessAction(t, ctx, process.ID, uuid.Nil)
			}
			_, err := fixture.Store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
				OrgID:            fixture.OrgID,
				MachineID:        fixture.MachineID,
				DaemonTokenID:    fixture.TokenID,
				DaemonInstanceID: testID(t.Name() + "-replacement"),
				DaemonVersion:    "1.0.0",
				LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
			})
			require.NoError(t, err, "register replacement runtime")
			updated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID,
				fixture.AgentID, toolCallID)
			require.NoError(t, err, "get action by tool call")
			require.True(t, found, "expected read action to remain addressable")
			require.Equal(t, action.ID, updated.ID)
			require.Equal(t, executionstore.ProcessActionStateFailed, updated.State)
			require.Equal(t, executionstore.LocalProcessMissingAfterDaemonReconnectReason, updated.StateReasonCode)
			toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
			require.NoError(t, err, "get linked tool call")
			assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall,
				executionstore.LocalProcessMissingAfterDaemonReconnectReason)
			assertProcessActionToolResultUsesPublicIDs(t, fixture.Store, fixture.AgentID, toolCall.TurnID, toolCall.ID,
				process.ID, action.ID)
		})
	}
}

func TestReplacementDaemonRuntimeRoutesLiveProcessClaimByMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "runtime_reconcile_process")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"runtime_reconcile_process",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("runtime_reconcile_process_start", "run_command"),
			builtInProcessToolCallBatchItem("runtime_reconcile_process", "read_process"),
		},
	)
	processToolCallID, toolCallID := toolCallIDs[0], toolCallIDs[1]

	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	processGrant, found, err := acceptDaemonProcessForTest(ctx, fixture.Store, testOrgID, fixture.MachineID,
		fixture.RuntimeID, uuid.Nil)

	require.NoError(t, err, "accept process")
	require.True(t, found, "expected process accept")
	require.NotNil(t, processGrant.Process.ExecutionGrantedAt, "accepted process is missing execution grant time")
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(1500*time.Millisecond))
	action := fixture.mustCreateProcessAction(t, ctx, toolCallID, process.ID, executionstore.ProcessActionKindRead,
		json.RawMessage(`{"cursor":0}`))
	registration, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: testID(t.Name() + "-replacement"),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
			ProcessClaims: []executionstore.ProcessReconciliationClaim{
				liveProcessReconciliationClaimForTest(process.ID),
			},
		},
	)
	require.NoError(t, err, "register replacement runtime with a process claim")
	disposition := processReconciliationDirectiveForTest(t, registration.Reconciliation, process.ID)
	require.Equal(t, daemonprotocol.ProcessDispositionRetain, disposition.Disposition,
		"process reconciliation directive = %+v, want retain", disposition)
	updated, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get reconciled process")
	require.Equal(t, executionstore.ProcessStateRunning, updated.State, "reconciled process = %+v, want running", updated)
	require.NotNil(t, updated.ExecutionGrantedAt, "reconciled process = %+v, want running", updated)
	require.True(t, updated.ExecutionGrantedAt.Equal(*processGrant.Process.ExecutionGrantedAt),
		"reconciled process = %+v, want running", updated)
	accepted, found, err := acceptDaemonProcessActionForTest(ctx, fixture.Store, testOrgID, fixture.MachineID,
		registration.Runtime.ID, process.ID, uuid.Nil)

	require.NoError(t, err, "accept process action through replacement runtime")
	require.True(t, found, "expected queued action to accept after reconnect")
	require.Equal(t, action.ID, accepted.ID, "accepted action = %+v", accepted)
	require.Equal(t, executionstore.ProcessActionStateAccepted, accepted.State, "accepted action = %+v", accepted)
}

func TestReplacementDaemonRuntimeRedeliversAcceptedActionMissingLocally(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "runtime_reconcile_accepted_action")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"runtime_reconcile_accepted_action",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("runtime_reconcile_accepted_action_start", "run_command"),
			builtInProcessToolCallBatchItem("runtime_reconcile_accepted_action", "read_process"),
		},
	)
	processToolCallID, actionToolCallID := toolCallIDs[0], toolCallIDs[1]

	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(1500*time.Millisecond))
	action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"hello"}`))
	fixture.mustAcceptProcessAction(t, ctx, process.ID, uuid.Nil)
	offers, err := fixture.Store.Execution().ListDaemonProcessActionOffers(ctx,
		executionstore.DaemonWorkInput{Authority: fixture.authority(), Limit: 1})
	require.NoError(t, err, "list offers after action acceptance")
	require.Len(t, offers, 0, "accepted action returned through normal offers")
	registration, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: testID(t.Name() + "-replacement"),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
			ProcessClaims: []executionstore.ProcessReconciliationClaim{
				liveProcessReconciliationClaimForTest(process.ID),
			},
		},
	)
	require.NoError(t, err, "register replacement runtime with a process claim")
	disposition := processReconciliationDirectiveForTest(t, registration.Reconciliation, process.ID)
	if disposition.Disposition != daemonprotocol.ProcessDispositionRetain ||
		len(disposition.Actions) != 1 ||
		disposition.Actions[0].ProcessActionID != action.ID ||
		disposition.Actions[0].Disposition != daemonprotocol.ActionDispositionApply {
		t.Fatalf("reconciliation disposition = %+v, want retain plus action apply", disposition)
	}
	reconciled, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get reconciled process")
	if reconciled.State != executionstore.ProcessStateRunning ||
		reconciled.ExecutionGrantedAt == nil {
		t.Fatalf("process after reconnect = %+v, want granted running process", reconciled)
	}
	updated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		actionToolCallID)
	require.NoError(t, err, "get reconciled action")
	if !found || updated.ID != action.ID ||
		updated.State != executionstore.ProcessActionStateAccepted {
		t.Fatalf("accepted action after reconnect = found %v %+v", found, updated)
	}
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, actionToolCallID)
	require.NoError(t, err, "get action tool call")
	if toolCall.State != executionstore.ToolCallStateWaiting || toolCall.CompletedAt != nil {
		t.Fatalf("redelivered action tool call = %+v, want waiting", toolCall)
	}
	replacementAuthority := fixture.authorityForRuntime(registration.Runtime.ID)
	application, err := fixture.Store.Execution().ApplyDaemonProcessAction(
		ctx,
		executionstore.CompleteDaemonProcessActionInput{
			Authority: replacementAuthority,
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			ProcessID: process.ID,
			ID:        action.ID,
		},
	)
	require.NoError(t, err, "report inherited action from replacement runtime")
	require.Equal(t, executionstore.ProcessActionStateApplied, application.Action.State,
		"inherited action application = %+v", application)
	require.True(t, application.ToolResultCommitted, "inherited action application = %+v", application)
	_, err = fixture.Store.Execution().ApplyDaemonProcessAction(ctx, executionstore.CompleteDaemonProcessActionInput{
		Authority: fixture.authority(),
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		ProcessID: process.ID,
		ID:        action.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrDaemonRuntimeUnregistered, "late action report from replaced runtime error")
}

func TestReplacementDaemonRuntimeReleasesCommittedReadBeforeLaterMutation(
	t *testing.T,
) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "runtime_reconcile_read_lost_ack")
	process := startRunningProcessForReadTest(t, ctx, fixture, "runtime_reconcile_read_lost_ack", nil)

	readToolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "runtime_reconcile_read_lost_ack_read")
	read := fixture.mustCreateProcessAction(t, ctx, readToolCallID, process.ID, executionstore.ProcessActionKindRead,
		json.RawMessage(`{}`))
	fixture.mustAcceptProcessAction(t, ctx, process.ID, read.ID)
	publicProcessID := publicResourceID(publicid.KindProcess, process.ID)
	if application, err := fixture.Store.Execution().ApplyDaemonProcessAction(
		ctx,
		executionstore.CompleteDaemonProcessActionInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			ProcessID: process.ID,
			ID:        read.ID,
			Authority: fixture.authority(),
			Result: json.RawMessage(`{"process_id":"` + publicProcessID +
				`","output":"ready","cursor":0,"next_cursor":5,"truncated":false}`),
		},
	); err != nil || !application.ToolResultCommitted {
		t.Fatalf("commit read before lost acknowledgement = %+v err=%v", application, err)
	}

	writeToolCallID := createToolCallForProcessTest(t, ctx, fixture, "runtime_reconcile_read_lost_ack_write",
		"write_process")
	write := fixture.mustCreateProcessAction(t, ctx, writeToolCallID, process.ID, executionstore.ProcessActionKindWrite,
		json.RawMessage(`{"data":"next\n"}`))
	fixture.mustAcceptProcessAction(t, ctx, process.ID, write.ID)

	registration, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: testID(t.Name() + "-replacement"),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
			ProcessClaims: []executionstore.ProcessReconciliationClaim{
				liveProcessReconciliationClaimForTest(process.ID, executionstore.ProcessActionReconciliationClaim{
					ProcessActionID: write.ID,
					Seq:             write.Seq,
					ActionKind:      write.ActionKind,
					Position:        daemonprotocol.ActionPositionTerminal,
				}),
			},
		},
	)
	require.NoError(t, err, "reconcile committed read with lost acknowledgement")
	disposition := processReconciliationDirectiveForTest(t, registration.Reconciliation, process.ID)
	if disposition.Disposition != daemonprotocol.ProcessDispositionRetain ||
		len(disposition.Actions) != 2 ||
		disposition.Actions[0].ProcessActionID != read.ID ||
		disposition.Actions[0].Disposition != daemonprotocol.ActionDispositionRelease ||
		disposition.Actions[1].ProcessActionID != write.ID ||
		disposition.Actions[1].Disposition != daemonprotocol.ActionDispositionRetain {
		t.Fatalf("reconciliation disposition = %+v, want read release before later write retention", disposition)
	}
}

func TestReplacementDaemonRuntimeReleasesServerResolvedTerminate(
	t *testing.T,
) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "runtime_reconcile_server_resolved_terminate")
	process := startRunningProcessForReadTest(t, ctx, fixture, "runtime_reconcile_server_resolved_terminate", nil)

	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"runtime_reconcile_server_resolved_terminate_actions",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("runtime_reconcile_server_resolved_terminate_write", "write_process"),
			builtInProcessToolCallBatchItem("runtime_reconcile_server_resolved_terminate_stop", "stop_process"),
		},
	)
	writeToolCallID, terminateToolCallID := toolCallIDs[0], toolCallIDs[1]
	write, err := createProcessActionForTest(
		ctx,
		fixture.Store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    writeToolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		executionstore.CreateProcessActionInput{
			ProcessID:  process.ID,
			ActionKind: executionstore.ProcessActionKindWrite,
			Payload:    json.RawMessage(`{"data":"before exit\n"}`),
		},
	)
	require.NoError(t, err)
	fixture.mustAcceptProcessAction(t, ctx, process.ID, write.ID)

	terminate, err := createProcessActionForTest(
		ctx,
		fixture.Store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    terminateToolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		executionstore.CreateProcessActionInput{
			ProcessID:  process.ID,
			ActionKind: executionstore.ProcessActionKindTerminate,
			Payload:    json.RawMessage(`{}`),
		},
	)
	require.NoError(t, err)
	exitCode := 0
	fixture.mustCompleteProcess(t, ctx, process.ID, executionstore.ProcessStateExited, &exitCode, nil,
		fixture.Now.Add(6*time.Second))
	resolvedTerminate, found, err :=
		fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID, terminateToolCallID)
	if err != nil ||
		!found ||
		resolvedTerminate.ID != terminate.ID ||
		resolvedTerminate.State != executionstore.ProcessActionStateApplied ||
		resolvedTerminate.StateReasonCode != "already_stopped" {
		t.Fatalf("server-resolved terminate = found %t %+v err=%v", found, resolvedTerminate, err)
	}

	claim := terminalProcessReconciliationClaimForTest(process.ID)
	claim.Actions = []executionstore.ProcessActionReconciliationClaim{{
		ProcessActionID: write.ID,
		Seq:             write.Seq,
		ActionKind:      write.ActionKind,
		Position:        daemonprotocol.ActionPositionTerminal,
	}}
	registration, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: testID(t.Name() + "-replacement"),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
			ProcessClaims:    []executionstore.ProcessReconciliationClaim{claim},
		},
	)
	require.NoError(t, err, "reconcile server-resolved terminate")
	disposition := processReconciliationDirectiveForTest(t, registration.Reconciliation, process.ID)
	if disposition.Disposition != daemonprotocol.ProcessDispositionRelease ||
		len(disposition.Actions) != 1 ||
		disposition.Actions[0].ProcessActionID != write.ID ||
		disposition.Actions[0].Disposition != daemonprotocol.ActionDispositionRetain {
		t.Fatalf("reconciliation disposition = %+v, want only the local write retention", disposition)
	}
}

func TestReplacementDaemonRuntimeSettlesTerminalActionEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		state  executionstore.ProcessActionState
		reason string
	}{
		{name: "applied", state: executionstore.ProcessActionStateApplied},
		{name: "failed", state: executionstore.ProcessActionStateFailed, reason: "write_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			key := "runtime_settle_" + tc.name + "_action_report"
			fixture := newProcessDaemonFixture(t, ctx, key)
			toolCallIDs := createToolCallBatchForProcessTest(t, ctx, fixture, key, []processToolCallBatchItem{
				builtInProcessToolCallBatchItem(key+"_start", "run_command"),
				builtInProcessToolCallBatchItem(key, "read_process"),
			})
			processToolCallID, actionToolCallID := toolCallIDs[0], toolCallIDs[1]

			process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
			fixture.mustAcceptProcess(t, ctx, uuid.Nil)
			fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(1500*time.Millisecond))
			action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
				executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"hello\n"}`))
			fixture.mustAcceptProcessAction(t, ctx, process.ID, action.ID)
			input := executionstore.CompleteDaemonProcessActionInput{ProjectID: testProjectID, AgentID: fixture.AgentID,
				ProcessID: process.ID, ID: action.ID, Authority: fixture.authority()}
			var err error
			if tc.reason == "" {
				_, err = fixture.Store.Execution().ApplyDaemonProcessAction(ctx, input)
			} else {
				input.StateReasonCode, input.StateReasonMessage = tc.reason, "write failed after acceptance"
				_, err = fixture.Store.Execution().FailDaemonProcessAction(ctx, input)
			}
			require.NoError(t, err, "settle action before reconnect")
			registration, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(ctx,
				executionstore.RegisterDaemonRuntimeInput{
					OrgID:            fixture.OrgID,
					MachineID:        fixture.MachineID,
					DaemonTokenID:    fixture.TokenID,
					DaemonInstanceID: testID(t.Name() + "-replacement"),
					DaemonVersion:    "1.0.0",
					LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
					ProcessClaims: []executionstore.ProcessReconciliationClaim{
						liveProcessReconciliationClaimForTest(process.ID, executionstore.ProcessActionReconciliationClaim{
							ProcessActionID: action.ID,
							Seq:             action.Seq,
							ActionKind:      action.ActionKind,
							Position:        daemonprotocol.ActionPositionTerminal,
						}),
					},
				})
			require.NoError(t, err, "register replacement runtime with action report")
			disposition := processReconciliationDirectiveForTest(t, registration.Reconciliation, process.ID)
			require.Equal(t, daemonprotocol.ProcessDispositionRetain, disposition.Disposition)
			require.Len(t, disposition.Actions, 1)
			require.Equal(t, action.ID, disposition.Actions[0].ProcessActionID)
			require.Equal(t, daemonprotocol.ActionDispositionSettle, disposition.Actions[0].Disposition)
			updated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID,
				fixture.AgentID, actionToolCallID)
			require.NoError(t, err, "get action by tool call")
			require.True(t, found)
			require.Equal(t, action.ID, updated.ID)
			require.Equal(t, tc.state, updated.State)
			require.Equal(t, tc.reason, updated.StateReasonCode)
			toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, actionToolCallID)
			require.NoError(t, err, "get action tool call")
			assertCompletedProcessActionResult(t, fixture.Store, fixture.AgentID, toolCall, tc.state)
			reconciled, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
			require.NoError(t, err, "get reconciled process")
			require.Equal(t, executionstore.ProcessStateRunning, reconciled.State)
			require.NotNil(t, reconciled.ExecutionGrantedAt)
		})
	}
}

func TestReplacementDaemonRuntimeReportsTerminalActionGrantedByExpiredRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "runtime_expired_action_report")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"runtime_expired_action_report",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("runtime_expired_action_report_start", "run_command"),
			builtInProcessToolCallBatchItem("runtime_expired_action_report", "read_process"),
		},
	)
	processToolCallID, actionToolCallID := toolCallIDs[0], toolCallIDs[1]

	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(1500*time.Millisecond))
	action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"hello\n"}`))
	fixture.mustAcceptProcessAction(t, ctx, process.ID, action.ID)
	expireDaemonRuntimeForTest(t, ctx, fixture)
	ended, err := fixture.Store.Execution().EndExpiredDaemonRuntimes(ctx, 10)
	require.NoError(t, err, "end expired daemon runtimes")
	require.Len(t, ended, 1, "ended expired daemon runtimes")
	require.Equal(t, fixture.RuntimeID, ended[0].ID, "ended expired daemon runtimes")
	registration, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: testID(t.Name() + "-replacement"),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
			ProcessClaims: []executionstore.ProcessReconciliationClaim{
				liveProcessReconciliationClaimForTest(process.ID, executionstore.ProcessActionReconciliationClaim{
					ProcessActionID: action.ID,
					Seq:             action.Seq,
					ActionKind:      action.ActionKind,
					Position:        daemonprotocol.ActionPositionTerminal,
				}),
			},
		},
	)
	require.NoError(t, err, "register replacement runtime with expired-runtime action report")
	disposition := processReconciliationDirectiveForTest(t, registration.Reconciliation, process.ID)
	if disposition.Disposition != daemonprotocol.ProcessDispositionRetain ||
		len(disposition.Actions) != 1 ||
		disposition.Actions[0].ProcessActionID != action.ID ||
		disposition.Actions[0].Disposition != daemonprotocol.ActionDispositionRetain {
		t.Fatalf("reconciliation disposition = %+v, want retained terminal evidence", disposition)
	}
	application, err := fixture.Store.Execution().ApplyDaemonProcessAction(
		ctx,
		executionstore.CompleteDaemonProcessActionInput{
			Authority: fixture.authorityForRuntime(registration.Runtime.ID),
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			ProcessID: process.ID,
			ID:        action.ID,
		},
	)
	require.NoError(t, err, "report retained terminal action from replacement runtime")
	require.True(t, application.ToolResultCommitted, "retained terminal action application = %+v", application)
	if _, err := fixture.Store.Execution().ApplyDaemonProcessAction(
		ctx,
		executionstore.CompleteDaemonProcessActionInput{
			Authority: fixture.authority(),
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			ProcessID: process.ID,
			ID:        action.ID,
		},
	); !errors.Is(err, storeerr.ErrDaemonRuntimeUnregistered) {
		t.Fatalf("late retained-action report from expired runtime error = %v, want ErrDaemonRuntimeUnregistered", err)
	}
	updated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		actionToolCallID)
	require.NoError(t, err, "get action by tool call")
	if !found || updated.ID != action.ID || updated.State != executionstore.ProcessActionStateApplied {
		t.Fatalf("expired-runtime action report = found %v %+v, want applied", found, updated)
	}
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, actionToolCallID)
	require.NoError(t, err, "get action tool call")
	assertCompletedProcessActionResult(t, fixture.Store, fixture.AgentID, toolCall,
		executionstore.ProcessActionStateApplied)
}

func TestDaemonRuntimeEndPreservesLiveProcess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "daemon_runtime_released_process")

	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		ToolCallID: createToolCallForProcessTest(t, ctx, fixture, "daemon_runtime_released_process_start",
			"run_command"),
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("cat", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process")
	grant, found, err := acceptDaemonProcessForTest(ctx, fixture.Store, testOrgID, fixture.MachineID, fixture.RuntimeID,
		uuid.Nil)

	require.NoError(t, err, "accept process")
	require.True(t, found, "expected process accept")
	require.NotNil(t, grant.Process.ExecutionGrantedAt, "accepted process is missing execution grant time")
	ended, err := fixture.Store.Execution().EndDaemonRuntime(ctx, fixture.authority())
	require.NoError(t, err, "end daemon runtime")
	require.Equal(t, executionstore.DaemonRuntimeReleasedReason, ended.StateReasonCode, "runtime end reason")
	updated, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process after daemon shutdown")
	if (updated.State != executionstore.ProcessStateStarting &&
		updated.State != executionstore.ProcessStateRunning) ||
		updated.ExecutionGrantedAt == nil ||
		!updated.ExecutionGrantedAt.Equal(*grant.Process.ExecutionGrantedAt) {
		t.Fatalf("daemon runtime end should not mark process terminal, got %+v", updated)
	}
	registration, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: testID(t.Name() + "-replacement"),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
			ProcessClaims: []executionstore.ProcessReconciliationClaim{
				liveProcessReconciliationClaimForTest(process.ID),
			},
		},
	)
	require.NoError(t, err, "register replacement runtime")
	disposition := processReconciliationDirectiveForTest(t, registration.Reconciliation, process.ID)
	require.Equal(t, daemonprotocol.ProcessDispositionRetain, disposition.Disposition,
		"expected retained process after daemon shutdown, got %+v", disposition)
}

func TestExpiredDaemonRuntimeHeartbeatRestoresSameRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "expired_runtime_process")

	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    createToolCallForProcessTest(t, ctx, fixture, "expired_runtime_process_start", "run_command"),
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("cat", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	expireDaemonRuntimeForTest(t, ctx, fixture)
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, executionstore.MachineLifecycleStateActive,
		executionstore.MachineConnectionStateOffline)
	afterExpiry, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process after lease expiry")
	if afterExpiry.State != executionstore.ProcessStateStarting &&
		afterExpiry.State != executionstore.ProcessStateRunning {
		t.Fatalf("lease expiry should not terminalize process, got %+v", afterExpiry)
	}
	heartbeat, err := fixture.Store.Execution().HeartbeatDaemonRuntime(ctx, executionstore.DaemonRuntimeLeaseInput{
		Authority:        fixture.authority(),
		DaemonInstanceID: fixture.DaemonID,
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "heartbeat expired runtime with same daemon instance")
	require.Equal(t, fixture.RuntimeID, heartbeat.ID, "heartbeat runtime id")
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, executionstore.MachineLifecycleStateActive,
		executionstore.MachineConnectionStateOnline)
}

func TestExpiredDaemonRuntimeRegistrationRefreshesSameRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "expired_runtime_register_same")

	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    createToolCallForProcessTest(t, ctx, fixture, "expired_runtime_register_same_start", "run_command"),
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("sleep 30", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	expireDaemonRuntimeForTest(t, ctx, fixture)
	registration, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: fixture.DaemonID,
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
			ProcessClaims: []executionstore.ProcessReconciliationClaim{
				liveProcessReconciliationClaimForTest(process.ID),
			},
		},
	)
	require.NoError(t, err, "register same daemon instance after expiry")
	require.Equal(t, fixture.RuntimeID, registration.Runtime.ID, "registration runtime id")
	disposition := processReconciliationDirectiveForTest(t, registration.Reconciliation, process.ID)
	require.Equal(t, daemonprotocol.ProcessDispositionRetain, disposition.Disposition,
		"same daemon instance refresh disposition = %+v, want retain", disposition)
	updated, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process after same instance registration")
	require.NotEqual(t, executionstore.ProcessStateUnknown, updated.State,
		"same daemon instance registration should preserve process state, got %+v", updated)
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, executionstore.MachineLifecycleStateActive,
		executionstore.MachineConnectionStateOnline)
}

func TestEndedExpiredDaemonRuntimeRegistrationReactivatesSameRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "ended_expired_runtime_register_same")
	expireDaemonRuntimeForTest(t, ctx, fixture)
	ended, err := fixture.Store.Execution().EndExpiredDaemonRuntimes(ctx, 10)
	require.NoError(t, err, "end expired daemon runtime")
	require.Len(t, ended, 1, "ended daemon runtimes")
	require.Equal(t, fixture.RuntimeID, ended[0].ID, "ended daemon runtimes")
	registration, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: fixture.DaemonID,
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
		},
	)
	require.NoError(t, err, "register ended lease-expired daemon instance")
	if registration.Runtime.ID != fixture.RuntimeID || registration.Runtime.State != "active" ||
		registration.Runtime.StateReasonCode != "" || registration.Runtime.EndedAt != nil {
		t.Fatalf("reactivated runtime = %+v, want active runtime %s", registration.Runtime, fixture.RuntimeID)
	}
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, executionstore.MachineLifecycleStateActive,
		executionstore.MachineConnectionStateOnline)
}

func TestSupersededDaemonInstanceCannotReplaceCurrentRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "superseded_instance_registration")
	replacementInstanceID := testID(t.Name() + "-replacement")
	replacement, err := fixture.Store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            fixture.OrgID,
		MachineID:        fixture.MachineID,
		DaemonTokenID:    fixture.TokenID,
		DaemonInstanceID: replacementInstanceID,
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "register replacement daemon instance")
	_, err = fixture.Store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            fixture.OrgID,
		MachineID:        fixture.MachineID,
		DaemonTokenID:    fixture.TokenID,
		DaemonInstanceID: fixture.DaemonID,
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.ErrorIs(t, err, storeerr.ErrDaemonInstanceSuperseded, "superseded daemon registration error")
	current, err := fixture.Store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            fixture.OrgID,
		MachineID:        fixture.MachineID,
		DaemonTokenID:    fixture.TokenID,
		DaemonInstanceID: replacementInstanceID,
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "refresh replacement daemon instance")
	require.Equal(t, replacement.ID, current.ID, "current runtime id")
}

func TestEndExpiredDaemonRuntimesEndsRuntimeWithoutUnknowningRecoverableWork(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "expired_runtime_gc")

	process := fixture.mustStartShellProcess(t, ctx,
		createToolCallForProcessTest(t, ctx, fixture, "expired_runtime_gc_start", "run_command"), "sleep 30")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(1500*time.Millisecond))
	expireDaemonRuntimeForTest(t, ctx, fixture)

	ended, err := fixture.Store.Execution().EndExpiredDaemonRuntimes(ctx, 10)
	require.NoError(t, err, "end expired daemon runtimes")
	if len(ended) != 1 || ended[0].ID != fixture.RuntimeID || ended[0].State != "ended" {
		t.Fatalf("ended daemon runtimes = %+v, want ended runtime %s", ended, fixture.RuntimeID)
	}
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, executionstore.MachineLifecycleStateActive,
		executionstore.MachineConnectionStateOffline)
	updated, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process after expired runtime GC")
	if updated.State != executionstore.ProcessStateRunning ||
		updated.ExecutionGrantedAt == nil {
		t.Fatalf("process after expired runtime GC = %+v, want recoverable granted process", updated)
	}
}

func TestExpiredDaemonRuntimeLeasePreservesUnacceptedProcess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "expired_runtime_queued_process")

	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		ToolCallID: createToolCallForProcessTest(t, ctx, fixture, "expired_runtime_queued_process_start",
			"run_command"),
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo hi", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process")
	expireDaemonRuntimeForTest(t, ctx, fixture)
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, executionstore.MachineLifecycleStateActive,
		executionstore.MachineConnectionStateOffline)
	afterExpiry, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process after lease expiry")
	if afterExpiry.State != executionstore.ProcessStateQueued ||
		afterExpiry.ExecutionGrantedAt != nil {
		t.Fatalf("lease expiry should leave unaccepted process queued, got %+v", afterExpiry)
	}
	_, err = fixture.Store.Execution().HeartbeatDaemonRuntime(ctx, executionstore.DaemonRuntimeLeaseInput{
		Authority:        fixture.authority(),
		DaemonInstanceID: fixture.DaemonID,
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "heartbeat expired runtime with same daemon instance")
	accepted, found, err := acceptDaemonProcessForTest(ctx, fixture.Store, fixture.OrgID, fixture.MachineID,
		fixture.RuntimeID, process.ID)

	require.NoError(t, err, "accept queued process after runtime heartbeat")
	if !found || accepted.Process.ID != process.ID ||
		accepted.Process.State != executionstore.ProcessStateStarting ||
		accepted.Process.ExecutionGrantedAt == nil {
		t.Fatalf("replacement runtime accept found=%v process=%+v want %s", found, accepted, process.ID)
	}
}

func TestTerminalReportBeforeReconnectCompletesToolCallWithOutputResult(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "terminal_report_output")
	toolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "terminal_report_output")

	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "echo terminal")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	exitCode := 0
	result := json.RawMessage(`{"output":"terminal-output","cursor":0,"next_cursor":15,"truncated":false,"done":true,"process_id":"prc_untrusted"}`)
	_, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		Authority:       fixture.authority(),
		State:           executionstore.ProcessStateExited,
		ExitCode:        &exitCode,
		Result:          result,
		SourceStartedAt: fixture.Now.Add(time.Second),
		SourceEndedAt:   fixture.Now.Add(2 * time.Second),
	})
	require.NoError(t, err, "apply terminal report before reconnect")
	registration, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: testID(t.Name() + "-replacement"),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
			ProcessClaims: []executionstore.ProcessReconciliationClaim{
				terminalProcessReconciliationClaimForTest(process.ID),
			},
		},
	)
	require.NoError(t, err, "reconcile terminal process")
	disposition := processReconciliationDirectiveForTest(t, registration.Reconciliation, process.ID)
	require.Equal(t, daemonprotocol.ProcessDispositionRelease, disposition.Disposition,
		"terminal process directive = %+v, want release", disposition)
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get tool call")
	require.Equal(t, executionstore.ToolCallState("completed"), toolCall.State, "tool call after terminal report = %+v",
		toolCall)
	completed := completedToolCallForTest(t, fixture.Store, fixture.AgentID, toolCall.TurnID, toolCall.ID)
	require.Contains(t, string(completed.ResultContentParts), "terminal-output",
		"typed terminal report tool result = %s, want terminal-output", completed.ResultContentParts)
	require.NotContains(t, string(completed.ResultContentParts), "prc_untrusted",
		"terminal reconciliation tool result leaked process_id: %s", completed.ResultContentParts)
	publicProcessID := publicResourceID(publicid.KindProcess, process.ID)
	require.Contains(t, string(completed.ResultContentParts), publicProcessID,
		"terminal reconciliation result lacks process handle: %s", completed.ResultContentParts)
}

func TestRuntimeRegistrationReconciliationLocksAgentBeforeProcessAndReadMutation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "runtime_reconciliation_agent_lock_order")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "runtime_reconciliation_agent_lock_order", "run_command")

	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "echo lock")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(1500*time.Millisecond))
	readToolCallID := createToolCallForProcessActionTest(t, ctx, fixture,
		"runtime_reconciliation_agent_lock_order_read")
	read := fixture.mustCreateProcessAction(t, ctx, readToolCallID, process.ID, executionstore.ProcessActionKindRead,
		json.RawMessage(`{"wait_ms":1000}`))
	fixture.mustAcceptProcessAction(t, ctx, process.ID, read.ID)
	tx, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin agent lock holder")
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT 1 FROM agents WHERE project_id = $1 AND id = $2 FOR UPDATE`, testProjectID,
		fixture.AgentID)
	require.NoError(t, err, "lock agent row")

	const applicationName = "runtime-reconciliation-agent-lock-order"
	writerConfig := fixture.Store.pool.Config()
	writerConfig.MaxConns = 1
	writerConfig.ConnConfig.RuntimeParams["application_name"] = applicationName
	writerPool, err := pgxpool.NewWithConfig(ctx, writerConfig)
	require.NoError(t, err, "open registration pool")
	t.Cleanup(writerPool.Close)

	done := make(chan error, 1)
	go func() {
		_, err := newIntegrationStore(writerPool).Execution().RegisterDaemonRuntimeWithReconciliation(
			context.Background(),
			executionstore.RegisterDaemonRuntimeInput{
				OrgID:            fixture.OrgID,
				MachineID:        fixture.MachineID,
				DaemonTokenID:    fixture.TokenID,
				DaemonInstanceID: testID(t.Name() + "-replacement"),
				DaemonVersion:    "1.0.0",
				LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
			},
		)
		done <- err
	}()

	integrationdb.WaitForApplicationLockWaiter(t, ctx, fixture.Store.pool, applicationName)

	var processState executionstore.ProcessState
	var actionState executionstore.ProcessActionState
	require.NoError(t, tx.QueryRow(
		ctx,
		`SELECT process.state, action.state
		 FROM processes process
		 JOIN process_actions action ON action.process_id = process.id
		 WHERE process.id = $1 AND action.id = $2
		 FOR UPDATE OF process, action NOWAIT`,
		process.ID,
		read.ID,
	).Scan(&processState, &actionState), "registration locked process or read before agent")
	require.Equal(t, executionstore.ProcessStateRunning, processState, "process/read before agent unlock")
	require.Equal(t, executionstore.ProcessActionStateAccepted, actionState, "process/read before agent unlock")
	require.NoError(t, tx.Commit(ctx), "release agent lock")
	require.NoError(t, <-done, "reconciliation after agent release")
	updated, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get reconciled process")
	if updated.State != executionstore.ProcessStateUnknown ||
		updated.StateReasonCode != executionstore.LocalProcessMissingAfterDaemonReconnectReason {
		t.Fatalf("process after reconciliation = %+v, want unknown missing-local-state", updated)
	}
}

func TestRuntimeRegistrationClosesPreparationForStillQueuedProcess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "unaccepted_observations")
	toolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "unaccepted_observations")

	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "echo terminal")
	registration, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: testID(t.Name() + "-replacement"),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
			ProcessClaims: []executionstore.ProcessReconciliationClaim{{
				ProcessID:            process.ID,
				SupervisorInstanceID: "test-preparation-supervisor-instance",
				Phase:                daemonprotocol.ProcessPhasePrepared,
				SupervisorLive:       true,
			}},
		},
	)
	require.NoError(t, err, "register replacement runtime")
	disposition := processReconciliationDirectiveForTest(t, registration.Reconciliation, process.ID)
	require.Equal(t, daemonprotocol.ProcessDispositionClosePreparation, disposition.Disposition,
		"queued process reconciliation directive = %+v, want close preparation", disposition)
	updated, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process")
	if updated.State != executionstore.ProcessStateQueued ||
		updated.ExecutionGrantedAt != nil {
		t.Fatalf("queued process after reconciliation = %+v, want ungranted queued process", updated)
	}
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get tool call")
	if toolCall.State == "completed" || toolCall.State == "failed" || toolCall.CompletedAt != nil {
		t.Fatalf("queued tool call after reconciliation = %+v, want non-terminal", toolCall)
	}
}

func TestRuntimeRegistrationClosesPreparationAndResolvesAcceptedTerminalAction(
	t *testing.T,
) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "terminal_preparation_accepted_action")
	process, action, toolCallID :=
		createTerminalProcessActionForLifecycleTest(t, ctx, fixture, "terminal_preparation_accepted_action",
			"write_process", executionstore.ProcessActionKindWrite, true)

	registration, err :=
		fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
			ctx,
			executionstore.RegisterDaemonRuntimeInput{
				OrgID:            fixture.OrgID,
				MachineID:        fixture.MachineID,
				DaemonTokenID:    fixture.TokenID,
				DaemonInstanceID: testID(t.Name() + "-replacement"),
				DaemonVersion:    "1.0.0",
				LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
				ProcessClaims: []executionstore.ProcessReconciliationClaim{{
					ProcessID:            process.ID,
					SupervisorInstanceID: "prepared-supervisor-instance",
					Phase:                daemonprotocol.ProcessPhasePrepared,
					SupervisorLive:       true,
				}},
			},
		)
	require.NoError(t, err, "register replacement runtime")
	disposition := processReconciliationDirectiveForTest(t, registration.Reconciliation, process.ID)
	require.Equal(t, daemonprotocol.ProcessDispositionClosePreparation, disposition.Disposition,
		"terminal preparation disposition = %+v, want close preparation", disposition)

	updated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		toolCallID)
	require.NoError(t, err, "get terminal mutation")
	require.True(t, found, "terminal mutation after preparation cleanup = found %+v", updated)
	require.Equal(t, action.ID, updated.ID, "terminal mutation after preparation cleanup = found %+v", updated)
	require.Equal(t, executionstore.ProcessActionStateUnknown, updated.State,
		"terminal mutation after preparation cleanup = found %+v", updated)
	require.Equal(t, executionstore.ProcessActionOutcomeUnrecoverableReason, updated.StateReasonCode,
		"terminal mutation after preparation cleanup = found %+v", updated)
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get terminal mutation tool call")
	assertCompletedProcessActionResult(t, fixture.Store, fixture.AgentID, toolCall,
		executionstore.ProcessActionStateUnknown)
}

func TestReplacementRuntimeWithoutProcessClaimClosesProcessUnknown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "runtime_process_unknown")
	toolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "runtime_process_unknown")

	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 30")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	registration, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: testID(t.Name() + "-replacement"),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
		})
	require.NoError(t, err, "register replacement runtime")
	require.Empty(t, registration.Reconciliation.Processes, "empty local process state needs no local dispositions")
	updated, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process")
	if updated.State != executionstore.ProcessStateUnknown ||
		updated.StateReasonCode != executionstore.LocalProcessMissingAfterDaemonReconnectReason ||
		updated.ExecutionGrantedAt == nil {
		t.Fatalf("expected process unknown from missing local process state, got %+v", updated)
	}
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get linked tool call")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall,
		executionstore.LocalProcessMissingAfterDaemonReconnectReason)
	_, err = createProcessActionForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		RuntimeLockID: fixture.Lock.ID,
		ToolCallID:    toolCallID}, executionstore.CreateProcessActionInput{
		ProcessID:  process.ID,
		ActionKind: executionstore.ProcessActionKindRead,
		Payload:    json.RawMessage(`{"cursor":0}`),
	})
	require.Error(t, err, "create process action should fail after missing local process state makes the process terminal")
}

func TestExpiredAgentRuntimeLockFailsUnacceptedProcess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "stale_runtime_fails_unaccepted_process")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "stale_runtime_fails_unaccepted_process", "run_command")

	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 30")

	expireAgentRuntimeLockForTest(t, ctx, fixture.Store, fixture.Lock.ID)
	reaped, err := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
	require.NoError(t, err, "reap stale runtime locks")
	require.Equal(t, int64(1), reaped, "reaped stale locks")
	updated, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process")
	if updated.State != executionstore.ProcessStateFailed ||
		updated.StateReasonCode != "runtime_lock_stale" ||
		updated.ExecutionGrantedAt != nil {
		t.Fatalf("unaccepted process after stale runtime reap = %+v, want failed before grant", updated)
	}
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get linked tool call")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "runtime_lock_stale")
	if _, found, err := acceptDaemonProcessForTest(ctx, fixture.Store, testOrgID, fixture.MachineID, fixture.RuntimeID,
		process.ID); err != nil {
		t.Fatalf("check failed process accept: %v", err)
	} else if found {
		t.Fatal("failed unaccepted process remained acceptable")
	}
}

func TestExpiredAgentRuntimeLockRetainsAcceptedProcess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "stale_runtime_preserves_process")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "stale_runtime_preserves_process", "run_command")

	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 30")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)

	expireAgentRuntimeLockForTest(t, ctx, fixture.Store, fixture.Lock.ID)
	reaped, err := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
	require.NoError(t, err, "reap stale runtime locks")
	require.Equal(t, int64(1), reaped, "reaped stale locks")
	updated, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process")
	if updated.State != executionstore.ProcessStateStarting ||
		updated.StateReasonCode != "" ||
		updated.ExecutionGrantedAt == nil {
		t.Fatalf("process after stale runtime reap = %+v, want granted starting process", updated)
	}
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get linked tool call")
	if toolCall.State != executionstore.ToolCallStateWaiting || toolCall.CompletedAt != nil {
		t.Fatalf("tool call after stale runtime reap = %+v, want waiting", toolCall)
	}

	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(2*time.Second))
	updated, err = fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get started process")
	require.Equal(t, executionstore.ProcessStateRunning, updated.State, "process after daemon start = %+v, want running",
		updated)
	toolCall, err = fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get completed process tool call")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "")
}

func TestExpiredAgentRuntimeLockRetainsAcceptedProcessAction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "stale_runtime_preserves_process_actions")
	startToolCallID := createToolCallForProcessTest(t, ctx, fixture, "stale_runtime_preserves_process_actions_start",
		"run_command")

	process := fixture.mustStartShellProcess(t, ctx, startToolCallID, "sleep 30")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(2*time.Second))
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release initial runtime lock")
	actionRuntime, err := fixture.Store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		testWorkerProcessID, testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire action runtime lock")
	fixture.Lock = actionRuntime
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"stale_runtime_preserves_process_actions",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("stale_runtime_preserves_accepted_process_action", "read_process"),
			builtInProcessToolCallBatchItem("stale_runtime_preserves_queued_process_action", "read_process"),
		},
	)
	acceptedToolCallID, queuedToolCallID := toolCallIDs[0], toolCallIDs[1]
	acceptedAction, err := createProcessActionForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    acceptedToolCallID,
		RuntimeLockID: actionRuntime.ID,
	}, executionstore.CreateProcessActionInput{
		ProcessID:  process.ID,
		ActionKind: executionstore.ProcessActionKindRead,
		Payload:    json.RawMessage(`{"cursor":0}`),
	})
	require.NoError(t, err, "create accepted process action")
	fixture.mustAcceptProcessAction(t, ctx, process.ID, acceptedAction.ID)
	queuedAction, err := createProcessActionForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    queuedToolCallID,
		RuntimeLockID: actionRuntime.ID,
	}, executionstore.CreateProcessActionInput{
		ProcessID:  process.ID,
		ActionKind: executionstore.ProcessActionKindRead,
		Payload:    json.RawMessage(`{"cursor":1}`),
	})
	require.NoError(t, err, "create queued process action")

	expireAgentRuntimeLockForTest(t, ctx, fixture.Store, actionRuntime.ID)
	reaped, err := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
	require.NoError(t, err, "reap stale runtime locks")
	require.Equal(t, int64(1), reaped, "reaped stale locks")
	acceptedUpdated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID,
		fixture.AgentID, acceptedToolCallID)
	require.NoError(t, err, "get accepted process action")
	if !found || acceptedUpdated.ID != acceptedAction.ID ||
		acceptedUpdated.State != executionstore.ProcessActionStateAccepted ||
		acceptedUpdated.StateReasonCode != "" {
		t.Fatalf("accepted process action after stale runtime reap found=%v action=%+v", found, acceptedUpdated)
	}
	acceptedToolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID,
		acceptedToolCallID)
	require.NoError(t, err, "get accepted action tool call")
	if acceptedToolCall.State != executionstore.ToolCallStateWaiting || acceptedToolCall.CompletedAt != nil {
		t.Fatalf("accepted action tool call after stale runtime reap = %+v, want waiting", acceptedToolCall)
	}
	queuedUpdated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID,
		fixture.AgentID, queuedToolCallID)
	require.NoError(t, err, "get queued process action")
	if !found || queuedUpdated.ID != queuedAction.ID ||
		queuedUpdated.State != executionstore.ProcessActionStateFailed ||
		queuedUpdated.StateReasonCode != "runtime_lock_stale" {
		t.Fatalf("queued process action after stale runtime reap found=%v action=%+v", found, queuedUpdated)
	}
	queuedToolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, queuedToolCallID)
	require.NoError(t, err, "get queued action tool call")
	queuedResult := completedToolCallForTest(t, fixture.Store, fixture.AgentID, queuedToolCall.TurnID,
		queuedToolCall.ID)
	var queuedParts []struct {
		Type  string `json:"type"`
		Value struct {
			State     executionstore.ProcessState `json:"state"`
			ErrorCode string                      `json:"error_code"`
			Done      bool                        `json:"done"`
		} `json:"value"`
	}
	require.NoError(t, json.Unmarshal(queuedResult.ResultContentParts,
		&queuedParts), "decode failed queued read result")
	if len(queuedParts) != 1 ||
		queuedParts[0].Type != "structured_data" ||
		queuedParts[0].Value.State != executionstore.ProcessStateRunning ||
		queuedParts[0].Value.ErrorCode != "runtime_lock_stale" ||
		queuedParts[0].Value.Done {
		t.Fatalf("failed queued read result = %s", queuedResult.ResultContentParts)
	}

	applied, err := fixture.Store.Execution().ApplyDaemonProcessAction(
		ctx,
		executionstore.CompleteDaemonProcessActionInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			ProcessID: process.ID,
			ID:        acceptedAction.ID,
			Authority: fixture.authority(),
			Result: json.RawMessage(`{"process_id":"` +
				publicResourceID(publicid.KindProcess, process.ID) +
				`","output":"","cursor":0,"next_cursor":0,"truncated":false}`),
		},
	)
	require.NoError(t, err, "apply accepted process action")
	require.True(t, applied.ToolResultCommitted, "apply accepted process action")
	require.Equal(t, executionstore.ProcessActionStateApplied, applied.Action.State, "apply accepted process action")
	if _, found, err := acceptDaemonProcessActionForTest(ctx, fixture.Store, testOrgID, fixture.MachineID,
		fixture.RuntimeID, process.ID, queuedAction.ID); err != nil {
		t.Fatalf("check failed queued process action accept: %v", err)
	} else if found {
		t.Fatal("failed queued process action remained acceptable")
	}
	acceptedToolCall, err = fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID,
		acceptedToolCallID)
	require.NoError(t, err, "get completed accepted action tool call")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, acceptedToolCall, "")
}
