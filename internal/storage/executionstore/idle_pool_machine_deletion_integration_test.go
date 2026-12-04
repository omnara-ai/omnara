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
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/patch"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/require"
)

type idlePoolMachineFixture struct {
	processDaemonFixture
	PoolID uuid.UUID
}

type idlePoolMachinePolicy struct {
	PoolMinutes    *int
	GrantMinutes   *int
	BindingMinutes *int
}

func newIdlePoolMachineFixture(
	t *testing.T,
	ctx context.Context,
	testName string,
	policy idlePoolMachinePolicy,
) idlePoolMachineFixture {
	t.Helper()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	user := mustCreateProjectOperatorUser(t, ctx, store, "idle-"+testName+"@example.com", "Idle Machine Tester")
	machinePool := createLaunchTestMachinePool(t, ctx, store, "Idle "+testName, "test",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"test"}`)}, 1, now)
	if policy.PoolMinutes != nil {
		updatedPool, err := store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
			OrgID: testOrgID,
			ID:    machinePool.ID,
			DeleteAfterIdleMinutes: patch.NullableInt{
				Set: true, Value: policy.PoolMinutes,
			},
		})
		require.NoError(t, err, "set idle pool policy")
		machinePool = updatedPool
	}
	require.True(t, storeutil.SameIntPtr(machinePool.DeleteAfterIdleMinutes, policy.PoolMinutes),
		"idle pool policy = %v, want %v", machinePool.DeleteAfterIdleMinutes, policy.PoolMinutes)
	poolGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:                  testOrgID,
			ProjectID:              testProjectID,
			MachinePoolID:          machinePool.ID,
			DeleteAfterIdleMinutes: policy.GrantMinutes,
			IdempotencyKey:         "idle-pool-grant-" + testName,
		},
	)
	require.NoError(t, err, "create idle pool grant")
	require.True(t, storeutil.SameIntPtr(poolGrant.DeleteAfterIdleMinutes, policy.GrantMinutes),
		"idle pool grant policy = %v, want %v", poolGrant.DeleteAfterIdleMinutes, policy.GrantMinutes)
	machineSource := "  - machine_pool_name: " + machinePool.Name + "\n"
	if policy.BindingMinutes != nil {
		machineSource += fmt.Sprintf("    delete_after_idle_minutes: %d\n", *policy.BindingMinutes)
	}
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "idle-"+testName, "Idle "+testName, `
instruction: Run idle deletion tests.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
`+machineSource+`tools:
  run_command: {}
  write_process: {}
`)
	launch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idle-pool-agent-"+testName)
	binding := launch.MachineBindings[0]
	require.True(t, storeutil.SameIntPtr(binding.DeleteAfterIdleMinutes, policy.BindingMinutes),
		"idle machine binding policy = %v, want %v", binding.DeleteAfterIdleMinutes, policy.BindingMinutes)
	claim, claimed, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID, binding.MachineID)
	require.NoError(t, err, "claim idle pool machine provisioning claimed")
	require.True(t, claimed, "claim idle pool machine provisioning claimed")
	provisioning, err := store.Execution().BeginPoolMachineProviderProvisioning(
		ctx,
		executionstore.BeginPoolMachineProviderProvisioningInput{
			OrgID:            testOrgID,
			MachineID:        binding.MachineID,
			ProvisionAttempt: claim.Machine.ProvisionAttempts,
			TokenName:        "idle test bootstrap",
		},
	)
	require.NoError(t, err, "begin idle pool machine provisioning")
	resourceID := "idle-resource-" + testName
	recordPoolMachineProvisioningResourceForTest(t, ctx, store, binding.MachineID, claim.Machine.ProvisionAttempts,
		resourceID)
	require.NoError(t, store.Execution().CompletePoolMachineProvisioning(ctx, testOrgID, binding.MachineID, resourceID,
		"", claim.Machine.ProvisionAttempts), "complete idle pool machine provisioning")
	_, err = store.Execution().BootstrapMachineDaemon(ctx, executionstore.MachineDaemonBootstrapInput{
		OrgID:         testOrgID,
		MachineID:     binding.MachineID,
		DaemonTokenID: provisioning.DaemonToken.Record.ID,
	})
	require.NoError(t, err, "bootstrap idle pool machine daemon")
	runtime, err := store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            testOrgID,
		MachineID:        binding.MachineID,
		DaemonTokenID:    provisioning.DaemonToken.Record.ID,
		DaemonInstanceID: testID("idle-daemon-" + testName),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "register idle pool machine daemon")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, launch.Agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire idle pool agent runtime lock")
	return idlePoolMachineFixture{
		processDaemonFixture: processDaemonFixture{
			Store:     store,
			OrgID:     testOrgID,
			AgentID:   launch.Agent.ID,
			MachineID: binding.MachineID,
			BindingID: binding.ID,
			TokenID:   provisioning.DaemonToken.Record.ID,
			RuntimeID: runtime.ID,
			DaemonID:  runtime.DaemonInstanceID,
			UserID:    user.ID,
			Lock:      lock,
			Now:       now,
		},
		PoolID: machinePool.ID,
	}
}

func backdateIdleMachineForTest(
	t *testing.T,
	ctx context.Context,
	fixture idlePoolMachineFixture,
	duration time.Duration,
) {
	t.Helper()
	_, err := fixture.Store.pool.Exec(ctx, `
UPDATE machines
SET lifecycle_changed_at = statement_timestamp() - $2::bigint * interval '1 second'
WHERE org_id = $1 AND id = $3
`, fixture.OrgID, int64(duration/time.Second), fixture.MachineID)
	require.NoError(t, err, "backdate idle machine")
}

func idleMachineListedForTest(
	t *testing.T,
	ctx context.Context,
	fixture idlePoolMachineFixture,
) bool {
	t.Helper()
	candidates, err := fixture.Store.Execution().ListExpiredIdlePoolMachines(ctx, 40)
	require.NoError(t, err, "list expired idle pool machines")
	for _, candidate := range candidates {
		if candidate.OrgID == fixture.OrgID && candidate.MachineID == fixture.MachineID {
			return true
		}
	}
	return false
}

func createQueuedProcessActionForIdleTest(
	t *testing.T,
	ctx context.Context,
	fixture idlePoolMachineFixture,
	testName string,
) (executionstore.ProcessRecord, executionstore.ProcessActionRecord) {
	t.Helper()
	processToolCallID := createToolCallForProcessTest(t, ctx, fixture.processDaemonFixture, testName+"-process",
		"run_command")
	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    processToolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("cat", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
	})
	require.NoError(t, err, "start idle test process")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, time.Now().UTC())
	actionToolCallID := createToolCallForProcessTest(t, ctx, fixture.processDaemonFixture, testName+"-action",
		"write_process")
	action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"hello"}`))
	return process, action
}

func TestAttachedPoolMachineBindingIsExclusive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIdlePoolMachineFixture(t, ctx, "binding-exclusive", idlePoolMachinePolicy{})
	secondAgentID := mustCreateAgent(t, ctx, fixture.Store)
	var machineGrantID uuid.UUID
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT id
FROM project_machine_grants
WHERE org_id = $1 AND machine_id = $2 AND source_kind = 'pool'
`, fixture.OrgID, fixture.MachineID).Scan(&machineGrantID), "load pool machine grant")
	if _, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		fixture.Store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               secondAgentID,
			ProjectMachineGrantID: machineGrantID,
			BindingKind:           executionstore.MachineBindingKindPool,
		},
	); !errors.Is(err, storeerr.ErrIdempotencyConflict) {
		t.Fatalf("second attached pool binding error = %v, want ErrIdempotencyConflict", err)
	}
}

func TestExpiredIdlePoolMachinePolicyResolution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	zero := 0
	five := 5
	twenty := 20
	tests := []struct {
		name   string
		policy idlePoolMachinePolicy
		want   bool
	}{
		{name: "disabled", want: false},
		{name: "pool", policy: idlePoolMachinePolicy{PoolMinutes: &five}, want: true},
		{name: "grant_override", policy: idlePoolMachinePolicy{PoolMinutes: &five, GrantMinutes: &twenty}, want: false},
		{name: "grant_disabled", policy: idlePoolMachinePolicy{PoolMinutes: &five, GrantMinutes: &zero}, want: false},
		{
			name:   "binding_disabled",
			policy: idlePoolMachinePolicy{PoolMinutes: &five, GrantMinutes: &five, BindingMinutes: &zero},
			want:   false,
		},
		{
			name:   "binding_override",
			policy: idlePoolMachinePolicy{PoolMinutes: &twenty, GrantMinutes: &twenty, BindingMinutes: &five},
			want:   true,
		},
		{
			name:   "binding_reenables",
			policy: idlePoolMachinePolicy{PoolMinutes: &five, GrantMinutes: &zero, BindingMinutes: &five},
			want:   true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			fixture := newIdlePoolMachineFixture(t, ctx, "policy-resolution-"+test.name, test.policy)
			backdateIdleMachineForTest(t, ctx, fixture, 10*time.Minute)
			require.Equal(t, test.want, idleMachineListedForTest(t, ctx, fixture), "idle machine listed")
		})
	}
}

func TestExpiredIdlePoolMachineProcessAndActionActivity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	five := 5
	fixture := newIdlePoolMachineFixture(t, ctx, "process-activity", idlePoolMachinePolicy{PoolMinutes: &five})
	backdateIdleMachineForTest(t, ctx, fixture, 20*time.Minute)
	process, action := createQueuedProcessActionForIdleTest(t, ctx, fixture, "idle-process-activity")
	_, err := fixture.Store.pool.Exec(ctx, `
UPDATE processes
SET state = 'unknown',
    state_reason_code = 'test_unknown',
    state_changed_at = statement_timestamp() - interval '20 minutes',
    last_activity_at = statement_timestamp() - interval '20 minutes'
WHERE id = $1
`, process.ID)
	require.NoError(t, err, "make process nonblocking")
	if !idleMachineListedForTest(t, ctx, fixture) {
		_, err := fixture.Store.pool.Exec(ctx, `
UPDATE process_actions
SET state = 'accepted',
    updated_at = statement_timestamp() - interval '20 minutes'
WHERE id = $1
`, action.ID)
		require.NoError(t, err, "accept process action")
		require.False(t, idleMachineListedForTest(t, ctx, fixture), "accepted process action did not block idle deletion")
		_, err = fixture.Store.pool.Exec(ctx, `
UPDATE process_actions
SET state = 'unknown',
    state_reason_code = 'test_unknown',
    updated_at = statement_timestamp() - interval '20 minutes'
WHERE id = $1
`, action.ID)
		require.NoError(t, err, "make process action nonblocking")
	} else {
		t.Fatal("queued process action did not block idle deletion")
	}
	require.True(t, idleMachineListedForTest(t, ctx, fixture), "unknown process and action should not block idle deletion")
	for _, state := range []string{"queued", "starting", "running"} {
		_, err := fixture.Store.pool.Exec(ctx, `
UPDATE processes
SET state = $2,
    execution_granted_at = CASE WHEN $2 = 'queued' THEN NULL ELSE statement_timestamp() END,
    source_started_at = CASE WHEN $2 = 'running' THEN statement_timestamp() ELSE NULL END,
    source_ended_at = NULL,
    state_reason_code = NULL,
    state_reason_message = '',
    exit_code = NULL,
    state_changed_at = statement_timestamp() - interval '20 minutes',
    last_activity_at = statement_timestamp() - interval '20 minutes'
WHERE id = $1
`, process.ID, state)
		require.NoError(t, err, "make process %s", state)
		require.False(t, idleMachineListedForTest(t, ctx, fixture), "%s process did not block idle deletion", state)
	}
}

func TestTerminalProcessActionRestartsIdleWindow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	five := 5
	tests := []struct {
		name  string
		state executionstore.ProcessActionState
	}{
		{name: "applied", state: executionstore.ProcessActionStateApplied},
		{name: "failed", state: executionstore.ProcessActionStateFailed},
		{name: "unknown", state: executionstore.ProcessActionStateUnknown},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			fixture := newIdlePoolMachineFixture(t, ctx, test.name+"-action", idlePoolMachinePolicy{PoolMinutes: &five})
			backdateIdleMachineForTest(t, ctx, fixture, 20*time.Minute)
			process, action := createQueuedProcessActionForIdleTest(t, ctx, fixture, "idle-"+test.name+"-action")
			fixture.mustAcceptProcessAction(t, ctx, process.ID, action.ID)
			if _, err := fixture.Store.pool.Exec(ctx, `
UPDATE processes SET last_activity_at = statement_timestamp() - interval '20 minutes' WHERE id = $1
`, process.ID); err != nil {
				t.Fatalf("backdate process activity: %v", err)
			}
			var before, updatedAtBefore time.Time
			require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT last_activity_at, updated_at FROM processes WHERE id = $1
`, process.ID).Scan(&before, &updatedAtBefore), "load process activity before action")
			input := executionstore.CompleteDaemonProcessActionInput{
				ProjectID: testProjectID,
				AgentID:   fixture.AgentID,
				ProcessID: process.ID,
				ID:        action.ID,
				Authority: fixture.authority(),
			}
			if test.state != executionstore.ProcessActionStateApplied {
				input.StateReasonCode = "test_" + test.name
			}
			var err error
			switch test.state {
			case executionstore.ProcessActionStateApplied:
				_, err = fixture.Store.Execution().ApplyDaemonProcessAction(ctx, input)
			case executionstore.ProcessActionStateFailed:
				_, err = fixture.Store.Execution().FailDaemonProcessAction(ctx, input)
			case executionstore.ProcessActionStateUnknown:
				_, err = fixture.Store.Execution().MarkDaemonProcessActionUnknown(ctx, input)
			default:
				t.Fatalf("unsupported terminal action state %q", test.state)
			}
			require.NoError(t, err, "complete idle test action as %s", test.state)
			var after, updatedAtAfter time.Time
			require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT last_activity_at, updated_at FROM processes WHERE id = $1
`, process.ID).Scan(&after, &updatedAtAfter), "load process activity after action")
			require.True(t, after.After(before), "process activity after %s action = %s, want after %s", test.state, after,
				before)
			require.True(t, updatedAtAfter.Equal(updatedAtBefore),
				"process updated_at after %s action = %s, want unchanged at %s", test.state, updatedAtAfter, updatedAtBefore)
			_, err = fixture.Store.pool.Exec(ctx, `
UPDATE processes
SET state = 'unknown', state_reason_code = 'test_unknown', state_changed_at = statement_timestamp()
WHERE id = $1
`, process.ID)
			require.NoError(t, err, "make %s", test.state)
			require.False(t, idleMachineListedForTest(t, ctx, fixture), "recent %s action did not restart idle window",
				test.state)
			_, err = fixture.Store.pool.Exec(ctx, `
UPDATE processes SET last_activity_at = statement_timestamp() - interval '20 minutes' WHERE id = $1
`, process.ID)
			require.NoError(t, err, "expire process activity")
			require.True(t, idleMachineListedForTest(t, ctx, fixture), "expired %s action activity kept machine alive",
				test.state)
		})
	}
}

func TestProcessFailureBeforeExecutionRestartsIdleWindow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	five := 5
	fixture := newIdlePoolMachineFixture(t, ctx, "process-start-failure", idlePoolMachinePolicy{PoolMinutes: &five})
	backdateIdleMachineForTest(t, ctx, fixture, 20*time.Minute)
	toolCallID := createToolCallForProcessTest(t, ctx, fixture.processDaemonFixture, "idle-process-start-failure",
		"run_command")
	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    toolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("cat", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
	})
	require.NoError(t, err, "start idle test process")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE processes
SET last_activity_at = statement_timestamp() - interval '20 minutes'
WHERE id = $1
`, process.ID)
	require.NoError(t, err, "backdate accepted process activity")
	_, err = fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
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
				SupervisorInstanceID: "idle-process-start-failure-supervisor",
				Phase:                daemonprotocol.ProcessPhasePrepared,
			}},
		},
	)
	require.NoError(t, err, "fail process before execution through reconciliation")
	if _, claimed, err := fixture.Store.Execution().ClaimExpiredIdlePoolMachineDeletion(ctx, fixture.OrgID,
		fixture.MachineID); err != nil || claimed {
		t.Fatalf("claim after recent process start failure claimed=%v err=%v", claimed, err)
	}
	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE processes SET last_activity_at = statement_timestamp() - interval '20 minutes' WHERE id = $1
`, process.ID)
	require.NoError(t, err, "expire process start failure activity")
	if _, claimed, err := fixture.Store.Execution().ClaimExpiredIdlePoolMachineDeletion(ctx, fixture.OrgID,
		fixture.MachineID); err != nil || !claimed {
		t.Fatalf("claim after expired process start failure claimed=%v err=%v", claimed, err)
	}
}

func TestExpiredIdlePoolMachineClaimRespectsWakeAttemptLease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	five := 5
	fixture := newIdlePoolMachineFixture(t, ctx, "claim-wake-attempt", idlePoolMachinePolicy{PoolMinutes: &five})
	_, err := fixture.Store.pool.Exec(ctx, `
UPDATE machines SET sandbox_url = 'https://idle-wake.example.com' WHERE org_id = $1 AND id = $2
`, fixture.OrgID, fixture.MachineID)
	require.NoError(t, err, "set idle machine sandbox URL")
	_, err = fixture.Store.Execution().SleepDaemonRuntime(ctx, executionstore.DaemonRuntimeAuthority{
		OrgID:           fixture.OrgID,
		MachineID:       fixture.MachineID,
		DaemonRuntimeID: fixture.RuntimeID,
		DaemonTokenID:   fixture.TokenID,
	})
	require.NoError(t, err, "sleep idle machine runtime")
	backdateIdleMachineForTest(t, ctx, fixture, 10*time.Minute)
	require.True(t, idleMachineListedForTest(t, ctx, fixture), "idle machine was not initially eligible")
	disposition, err := fixture.Store.Execution().BeginMachineWake(ctx, fixture.OrgID, fixture.MachineID,
		fixture.PoolID, 5*time.Minute)
	require.NoError(t, err, "begin idle machine wake disposition")
	require.Equal(t, executionstore.MachineWakeReady, disposition, "begin idle machine wake disposition")
	require.False(t, idleMachineListedForTest(t, ctx, fixture), "idle machine with active wake attempt was listed")
	var activeWakeExpiresAt time.Time
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT wake_attempt_expires_at FROM machines WHERE org_id = $1 AND id = $2
`, fixture.OrgID, fixture.MachineID).Scan(&activeWakeExpiresAt), "read active wake attempt")
	if _, claimed, err := fixture.Store.Execution().ClaimExpiredIdlePoolMachineDeletion(ctx, fixture.OrgID,
		fixture.MachineID); err != nil || claimed {
		t.Fatalf("claim during active wake attempt claimed=%v err=%v", claimed, err)
	}
	var lifecycleState string
	var preservedWakeExpiresAt time.Time
	if err := fixture.Store.pool.QueryRow(ctx, `
SELECT lifecycle_state, wake_attempt_expires_at
FROM machines
WHERE org_id = $1 AND id = $2
`, fixture.OrgID, fixture.MachineID).Scan(&lifecycleState, &preservedWakeExpiresAt); err != nil {
		t.Fatalf("read machine after active wake claim: %v", err)
	}
	require.Equal(t, "active", lifecycleState, "machine after active wake claim state wake_expires_at=%v, want active/%v",
		preservedWakeExpiresAt, activeWakeExpiresAt)
	require.True(t, preservedWakeExpiresAt.Equal(activeWakeExpiresAt),
		"machine after active wake claim state wake_expires_at=%v, want active/%v", preservedWakeExpiresAt,
		activeWakeExpiresAt)
	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE machines
SET wake_attempt_expires_at = statement_timestamp() - interval '1 millisecond'
WHERE org_id = $1 AND id = $2
`, fixture.OrgID, fixture.MachineID)
	require.NoError(t, err, "expire idle machine wake attempt")
	require.True(t, idleMachineListedForTest(t, ctx, fixture), "idle machine with expired wake attempt was not listed")
	claim, claimed, err := fixture.Store.Execution().ClaimExpiredIdlePoolMachineDeletion(ctx, fixture.OrgID,
		fixture.MachineID)
	require.NoError(t, err, "claim after expired wake attempt claimed")
	require.True(t, claimed, "claim after expired wake attempt claimed")
	if claim.Machine.LifecycleState != "deleting" || claim.Machine.LifecycleReasonCode != "idle_timeout" {
		t.Fatalf("claimed idle machine = %+v, want deleting/idle_timeout", claim.Machine)
	}
}

func TestExpiredIdlePoolMachineClaimRechecksPolicyAfterLockWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	five := 5
	fixture := newIdlePoolMachineFixture(t, ctx, "claim-policy-recheck", idlePoolMachinePolicy{PoolMinutes: &five})
	backdateIdleMachineForTest(t, ctx, fixture, 10*time.Minute)
	require.True(t, idleMachineListedForTest(t, ctx, fixture), "idle machine was not initially eligible")
	blockingTx, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin idle claim blocker")
	defer func() { _ = blockingTx.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, blockingTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID),
		"get idle claim blocker pid")
	_, err = blockingTx.Exec(ctx, `SELECT id FROM machines WHERE id = $1 FOR UPDATE`, fixture.MachineID)
	require.NoError(t, err, "lock idle claim machine")
	type claimResult struct {
		claimed bool
		err     error
	}
	done := make(chan claimResult, 1)
	go func() {
		_, claimed, claimErr := fixture.Store.Execution().ClaimExpiredIdlePoolMachineDeletion(context.Background(),
			fixture.OrgID, fixture.MachineID)
		done <- claimResult{claimed: claimed, err: claimErr}
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, fixture.Store.pool, "-- name: LockMachineForLifecycle", blockingPID)
	thirty := 30
	_, err = fixture.Store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
		OrgID: fixture.OrgID,
		ID:    fixture.PoolID,
		DeleteAfterIdleMinutes: patch.NullableInt{
			Set: true, Value: &thirty,
		},
	})
	require.NoError(t, err, "change idle policy while claim waits")
	require.NoError(t, blockingTx.Commit(ctx), "commit idle claim blocker")
	result := <-done
	require.NoError(t, result.err, "idle claim after policy change claimed")
	require.False(t, result.claimed, "idle claim after policy change claimed")
}

func TestExpiredIdlePoolMachineClaimRequiresObservation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	five := 5
	fixture := newIdlePoolMachineFixture(t, ctx, "claim-requires-observation",
		idlePoolMachinePolicy{PoolMinutes: &five})
	backdateIdleMachineForTest(t, ctx, fixture, 10*time.Minute)
	_, err := fixture.Store.pool.Exec(ctx, `
UPDATE machines SET last_observed_at = NULL WHERE org_id = $1 AND id = $2
`, fixture.OrgID, fixture.MachineID)
	require.NoError(t, err, "clear idle machine observation")
	require.False(t, idleMachineListedForTest(t, ctx, fixture), "unobserved idle machine was listed")
	if _, claimed, err := fixture.Store.Execution().ClaimExpiredIdlePoolMachineDeletion(ctx, fixture.OrgID,
		fixture.MachineID); err != nil || claimed {
		t.Fatalf("claim unobserved idle machine claimed=%v err=%v", claimed, err)
	}
	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE machines SET last_observed_at = statement_timestamp() WHERE org_id = $1 AND id = $2
`, fixture.OrgID, fixture.MachineID)
	require.NoError(t, err, "observe idle machine")
	claim, claimed, err := fixture.Store.Execution().ClaimExpiredIdlePoolMachineDeletion(ctx, fixture.OrgID,
		fixture.MachineID)
	require.NoError(t, err, "claim observed idle machine claimed")
	require.True(t, claimed, "claim observed idle machine claimed")
	if claim.Machine.LifecycleState != "deleting" || claim.Machine.LifecycleReasonCode != "idle_timeout" {
		t.Fatalf("claimed idle machine = %+v, want deleting/idle_timeout", claim.Machine)
	}
}
