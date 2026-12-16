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
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/require"
)

func TestPoolMachineCreationAndGrantRevocationSerializePoolBeforeAgent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newMachineLifecycleLockOrderFixture(t, ctx, "create-revoke")

	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	controlQ := dbsqlc.New(controlTx)
	_, err := controlQ.LockMachinePoolForUpdate(ctx,
		dbsqlc.LockMachinePoolForUpdateParams{OrgID: testOrgID, ID: fixture.machinePool.ID})
	require.NoError(t, err, "lock machine pool for lifecycle order")

	createDone := integrationdb.RunAsync(func() (executionstore.CreatePoolMachineResult, error) {
		return executeToolCallOnceForLockOrder[executionstore.CreatePoolMachineResult](
			ctx,
			fixture.store,
			fixture.transaction(fixture.createToolCallID),
			executionstore.CreatePoolMachineForToolCall(
				executionstore.CreatePoolMachineInput{MachinePoolID: fixture.machinePool.ID},
				acceptedPoolMachineCompletionForTest,
			),
		)
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachinePoolForLifecycle", 1)

	agentLockCtx, cancelAgentLock := context.WithTimeout(ctx, 2*time.Second)
	defer cancelAgentLock()
	_, err = controlQ.LockAgentInProject(agentLockCtx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: fixture.agent.ID})
	require.NoError(t, err, "lock agent while pool-machine creation waits for pool")

	revokeDone := integrationdb.RunAsync(func() (executionstore.DeleteProjectMachinePoolGrantResult, error) {
		return fixture.store.Execution().IntegrationDeleteProjectMachinePoolGrantOnce(ctx, testOrgID, testProjectID,
			fixture.poolGrant.ID)
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachinePoolForUpdate", 1)

	require.NoError(t, controlTx.Commit(ctx), "release lifecycle lock control transaction")

	createOutcome := integrationdb.Await(t, createDone, "pool-machine creation")
	require.NoError(t, createOutcome.Err, "create pool machine in one transaction attempt")
	created := createOutcome.Value
	revokeOutcome := integrationdb.Await(t, revokeDone, "project machine-pool grant revocation")
	require.NoError(t, revokeOutcome.Err, "revoke project machine-pool grant")
	revoked := revokeOutcome.Value

	require.True(t, created.Created, "pool-machine creation result = %+v, want a new machine", created)
	require.Len(t, revoked.Machines, 1, "revoked machines")
	require.Equal(t, created.Machine.Machine.ID, revoked.Machines[0].ID, "revoked machines")
	assertPoolMachineRevokedAfterConcurrentCreate(t, ctx, fixture, created.Machine.Machine.ID)
}

func TestMultiPoolLaunchLocksEveryPoolBeforeAnyGrant(t *testing.T) {
	t.Parallel()
	for _, reverse := range []bool{false, true} {
		name := "forward source order"
		slug := "forward"
		if reverse {
			name = "reverse source order"
			slug = "reverse"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newMachineLifecycleLockOrderFixture(t, ctx, "multi-pool-"+slug)
			secondPool := createLaunchTestMachinePool(
				t,
				ctx,
				fixture.store,
				"Multi Pool "+slug,
				"test.provider",
				storagefixture.DefaultMachineFields{
					DefaultMachineProviderOptions: json.RawMessage(`{"image":"multi-pool"}`),
				},
				2,
				fixture.now.Add(6*time.Second),
			)
			secondGrant := mustGrantMachinePool(t, ctx, fixture.store, secondPool.ID, "multi-pool-grant-"+slug)
			type source struct {
				pool  executionstore.MachinePoolRecord
				grant executionstore.ProjectMachinePoolGrantRecord
			}
			sources := []source{
				{pool: fixture.machinePool, grant: fixture.poolGrant},
				{pool: secondPool, grant: secondGrant},
			}
			if reverse {
				sources[0], sources[1] = sources[1], sources[0]
			}
			profile := mustCreateConfigAndProfileBookmarkFromYAML(
				t,
				ctx,
				fixture.store,
				"multi-pool-profile-"+slug,
				"Multi Pool "+name,
				fmt.Sprintf(`
instruction: Validate pool lock classes.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: %s
    max_machines: 1
    initial_num_machines: 0
  - machine_pool_name: %s
    max_machines: 1
    initial_num_machines: 0
tools:
  run_command: {}
`, sources[0].pool.Name, sources[1].pool.Name),
			)

			controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
			controlQ := dbsqlc.New(controlTx)
			_, err := controlQ.LockMachinePoolForLifecycle(ctx,
				dbsqlc.LockMachinePoolForLifecycleParams{OrgID: testOrgID, ID: sources[1].pool.ID})
			require.NoError(t, err, "lock second source pool")

			launchDone := integrationdb.RunAsync(func() (executionstore.LaunchAgentResult, error) {
				return fixture.store.Execution().IntegrationLaunchAgentOnce(
					context.Background(),
					executionstore.LaunchAgentInput{
						ProjectID:      testProjectID,
						ProfileID:      profile.ID,
						AgentConfigID:  profile.CurrentConfigID,
						LaunchedBy:     identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: fixture.userID},
						IdempotencyKey: "multi-pool-launch-" + slug,
					},
				)
			})
			integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachinePoolForLifecycle", 1)

			grantLockCtx, cancelGrantLock := context.WithTimeout(ctx, 2*time.Second)
			defer cancelGrantLock()
			_, err = controlQ.LockProjectMachinePoolGrantForLifecycle(grantLockCtx,
				dbsqlc.LockProjectMachinePoolGrantForLifecycleParams{ID: sources[0].grant.ID})
			require.NoError(t, err, "lock first source grant while launch waits for second pool")
			require.NoError(t, controlTx.Commit(ctx), "release multi-pool control transaction")

			outcome := integrationdb.Await(t, launchDone, "multi-pool launch")
			require.NoError(t, outcome.Err, "launch multi-pool agent")
		})
	}
}

func TestDeletePoolMachineLocksMachineBeforeAgent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newMachineLifecycleLockOrderFixture(t, ctx, "tool-delete")
	created, err := fixture.createMachineOnce(ctx)
	require.NoError(t, err, "create pool machine")

	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	controlQ := dbsqlc.New(controlTx)
	_, err = controlQ.LockMachineForLifecycle(ctx,
		dbsqlc.LockMachineForLifecycleParams{OrgID: testOrgID, ID: created.Machine.Machine.ID})
	require.NoError(t, err, "lock machine for lifecycle order")

	deleteDone := integrationdb.RunAsync(func() (executionstore.PoolMachineRecord, error) {
		return executeToolCallOnceForLockOrder[executionstore.PoolMachineRecord](
			ctx,
			fixture.store,
			fixture.transaction(fixture.deleteToolCallID),
			executionstore.DeletePoolMachineForToolCall(
				executionstore.DeletePoolMachineInput{MachineID: created.Machine.Binding.MachineID},
				acceptedPoolMachineCompletionForTest,
			),
		)
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineForLifecycle", 1)

	agentLockCtx, cancelAgentLock := context.WithTimeout(ctx, 2*time.Second)
	defer cancelAgentLock()
	_, err = controlQ.LockAgentInProject(agentLockCtx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: fixture.agent.ID})
	require.NoError(t, err, "lock agent while tool deletion waits for machine")
	require.NoError(t, controlTx.Commit(ctx), "release machine lock control transaction")

	deleteOutcome := integrationdb.Await(t, deleteDone, "pool-machine tool deletion")
	require.NoError(t, deleteOutcome.Err, "delete pool machine in one transaction attempt")
	if deleteOutcome.Value.Machine.LifecycleState != "deleting" ||
		deleteOutcome.Value.Machine.LifecycleReasonCode != "machine_tool_delete" ||
		deleteOutcome.Value.Binding.DeleteToolCallID != fixture.deleteToolCallID {
		t.Fatalf("deleted pool machine = %+v", deleteOutcome.Value)
	}
}

func TestMachineDeletionLocksAllTerminalWorkAgentsInStableOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "terminal-agent-order")
	secondAgentID := mustCreateAgent(t, ctx, fixture.Store)
	secondBinding, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		fixture.Store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               secondAgentID,
			ProjectMachineGrantID: fixture.GrantID,
			BindingKind:           "explicit",
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err, "bind second agent to machine")
	secondLock, err := fixture.Store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, secondAgentID,
		testWorkerProcessID, testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire second agent runtime lock")
	second := fixture
	second.AgentID = secondAgentID
	second.BindingID = secondBinding.ID
	second.Lock = secondLock
	lower, higher := fixture, second
	if higher.AgentID.String() < lower.AgentID.String() {
		lower, higher = higher, lower
	}

	higherToolCallID := createToolCallForProcessTest(t, ctx, higher, "terminal-agent-order-running", "run_command")
	higherProcess, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       higher.AgentID,
		ToolCallID:    higherToolCallID,
		RuntimeLockID: higher.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("sleep 3600", "sh", ""),
		AgentMachineBindingID: higher.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start higher-ID process")
	fixture.mustAcceptProcess(t, ctx, higherProcess.ID)
	markProcessStartedForTest(t, ctx, higher, higherProcess, fixture.Now)

	lowerToolCallID := createToolCallForProcessTest(t, ctx, lower, "terminal-agent-order-queued", "run_command")
	lowerProcess, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       lower.AgentID,
		ToolCallID:    lowerToolCallID,
		RuntimeLockID: lower.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("sleep 3600", "sh", ""),
		AgentMachineBindingID: lower.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "queue lower-ID process")

	controlTx := integrationdb.BeginTx(t, ctx, fixture.Store.pool)
	controlQ := dbsqlc.New(controlTx)
	_, err = controlQ.LockAgentInProject(ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: lower.AgentID})
	require.NoError(t, err, "lock lower-ID agent")

	deleteDone := integrationdb.RunAsyncError(func() error {
		_, deleteErr := fixture.Store.Execution().IntegrationDeleteMachineOnce(context.Background(),
			executionstore.DeleteMachineInput{OrgID: fixture.OrgID, MachineID: fixture.MachineID})
		return deleteErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.Store.pool, "LockAgentInProject", 1)

	probeCtx, cancelProbe := context.WithTimeout(ctx, 2*time.Second)
	defer cancelProbe()
	_, err = controlQ.LockAgentInProject(probeCtx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: higher.AgentID})
	require.NoError(t, err, "lock higher-ID agent while deletion waits for lower-ID agent")
	require.NoError(t, controlTx.Commit(ctx), "release agent-order control transaction")
	require.NoError(t, integrationdb.Await(t, deleteDone, "machine deletion"), "delete machine in one transaction attempt")

	currentHigher, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, higher.AgentID, higherProcess.ID)
	require.NoError(t, err, "load higher-ID process")
	require.Equal(t, executionstore.ProcessStateUnknown, currentHigher.State, "higher-ID process state")
	currentLower, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, lower.AgentID, lowerProcess.ID)
	require.NoError(t, err, "load lower-ID process")
	require.Equal(t, executionstore.ProcessStateFailed, currentLower.State, "lower-ID process state")
}

func TestCompletePoolMachineDeletionLocksPoolBeforeMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newMachineLifecycleLockOrderFixture(t, ctx, "complete-delete")
	created, err := fixture.createMachineOnce(ctx)
	require.NoError(t, err, "create pool machine")
	deleted, err := executeToolCallOnceForLockOrder[executionstore.PoolMachineRecord](
		ctx,
		fixture.store,
		fixture.transaction(fixture.deleteToolCallID),
		executionstore.DeletePoolMachineForToolCall(
			executionstore.DeletePoolMachineInput{MachineID: created.Machine.Binding.MachineID},
			acceptedPoolMachineCompletionForTest,
		),
	)
	require.NoError(t, err, "request pool machine deletion")
	deleting, claimed, err := fixture.store.Execution().ClaimPoolMachineDeletion(
		ctx,
		executionstore.MachineDeletingInput{
			OrgID:                    testOrgID,
			MachineID:                deleted.Machine.ID,
			LifecycleReasonCode:      "machine_tool_delete",
			LifecycleReasonMessage:   "deleted by machine tool",
			ExpectedLifecycleVersion: deleted.Machine.LifecycleVersion,
		},
	)
	require.NoError(t, err, "claim pool machine deletion claimed")
	require.True(t, claimed, "claim pool machine deletion claimed")

	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	controlQ := dbsqlc.New(controlTx)
	_, err = controlQ.LockMachinePoolForLifecycle(ctx,
		dbsqlc.LockMachinePoolForLifecycleParams{OrgID: testOrgID, ID: fixture.machinePool.ID})
	require.NoError(t, err, "lock pool before deletion completion")

	completeDone := integrationdb.RunAsyncError(func() error {
		return fixture.store.Execution().CompletePoolMachineDeletion(ctx, testOrgID, deleted.Machine.ID,
			deleting.Machine.DeleteAttempts)
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachinePoolForLifecycle", 1)

	machineLockCtx, cancelMachineLock := context.WithTimeout(ctx, 2*time.Second)
	defer cancelMachineLock()
	_, err = controlQ.LockMachineForLifecycle(machineLockCtx,
		dbsqlc.LockMachineForLifecycleParams{OrgID: testOrgID, ID: deleted.Machine.ID})
	require.NoError(t, err, "lock machine while deletion completion waits for pool")
	require.NoError(t, controlTx.Commit(ctx), "release pool lock control transaction")
	require.NoError(t, integrationdb.Await(t, completeDone, "pool-machine deletion completion"),
		"complete pool machine deletion")
	current, err := fixture.store.Execution().GetMachine(ctx, testOrgID, deleted.Machine.ID)
	require.NoError(t, err, "load completed pool-machine deletion")
	if current.LifecycleState != "deleted" || current.DeletedAt == nil {
		t.Fatalf("completed pool-machine deletion = %+v", current)
	}
}

func TestBYODaemonTokenCreationSerializesWithMachineDeletion(t *testing.T) {
	t.Parallel()
	for _, tokenWins := range []bool{true, false} {
		name := "deletion wins"
		slug := "deletion-wins"
		if tokenWins {
			name = "token wins"
			slug = "token-wins"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newMachineLifecycleLockOrderFixture(t, ctx, "daemon-token-delete-"+slug)
			machine, err := fixture.store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
				OrgID:          testOrgID,
				DisplayName:    "Daemon Token Deletion",
				IdempotencyKey: "daemon-token-delete-" + slug,
			})
			require.NoError(t, err, "create BYO machine")

			controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
			_, err = dbsqlc.New(controlTx).LockMachineForLifecycle(ctx,
				dbsqlc.LockMachineForLifecycleParams{OrgID: testOrgID, ID: machine.ID})
			require.NoError(t, err, "lock machine for daemon token contention")

			var tokenDone, deleteDone <-chan error
			startToken := func() {
				tokenDone = integrationdb.RunAsyncError(func() error {
					_, tokenErr := fixture.store.Execution().CreateBYOMachineDaemonToken(
						context.Background(),
						executionstore.CreateBYOMachineDaemonTokenInput{
							OrgID:     testOrgID,
							MachineID: machine.ID,
							Name:      "contention token",
						},
					)
					return tokenErr
				})
			}
			startDelete := func() {
				deleteDone = integrationdb.RunAsyncError(func() error {
					_, deleteErr := fixture.store.Execution().IntegrationDeleteMachineOnce(context.Background(),
						executionstore.DeleteMachineInput{OrgID: testOrgID, MachineID: machine.ID})
					return deleteErr
				})
			}
			if tokenWins {
				startToken()
				integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineForLifecycle", 1)
				startDelete()
			} else {
				startDelete()
				integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineForLifecycle", 1)
				startToken()
			}
			integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineForLifecycle", 2)
			require.NoError(t, controlTx.Commit(ctx), "release machine lock control transaction")

			tokenErr := integrationdb.Await(t, tokenDone, "daemon token creation")
			if tokenWins && tokenErr != nil {
				t.Fatalf("create daemon token before deletion: %v", tokenErr)
			}
			if !tokenWins && !errors.Is(tokenErr, storeerr.ErrNotFound) {
				t.Fatalf("create daemon token after deletion error = %v, want not found", tokenErr)
			}
			require.NoError(t, integrationdb.Await(t, deleteDone, "BYO machine deletion"), "delete BYO machine")

			var tokenCount, revokedCount int
			require.NoError(t, fixture.pool.QueryRow(
				ctx,
				`SELECT count(*)::integer,
				        count(*) FILTER (WHERE revoked_at IS NOT NULL)::integer
				 FROM machine_daemon_tokens
				 WHERE org_id = $1 AND machine_id = $2`,
				testOrgID,
				machine.ID,
			).Scan(&tokenCount, &revokedCount), "count daemon tokens after deletion")
			if tokenWins && (tokenCount != 1 || revokedCount != 1) {
				t.Fatalf("daemon token counts = total %d revoked %d, want 1 and 1", tokenCount, revokedCount)
			}
			if !tokenWins && tokenCount != 0 {
				t.Fatalf("daemon token count after deletion won = %d, want 0", tokenCount)
			}
		})
	}
}

func TestProjectAndMachineDeletionSerializeOnExplicitMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newMachineLifecycleLockOrderFixture(t, ctx, "project-machine-delete")
	machine, err := fixture.store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Project Deletion Explicit Machine",
		IdempotencyKey: "project-deletion-explicit-machine",
	})
	require.NoError(t, err, "create explicit machine")
	grant, _, err := fixture.store.Execution().CreateProjectMachineGrant(
		ctx,
		executionstore.CreateProjectMachineGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachineID:      machine.ID,
			IdempotencyKey: "project-deletion-explicit-grant",
		},
	)
	require.NoError(t, err, "create explicit machine grant")
	binding, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		fixture.store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               fixture.agent.ID,
			ProjectMachineGrantID: grant.ID,
			BindingKind:           executionstore.MachineBindingKindExplicit,
		},
	)
	require.NoError(t, err, "bind explicit machine")
	actor, err := executionstore.OmnaraActorParams(testOrgID,
		identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: fixture.userID})
	require.NoError(t, err, "build project deletion actor")

	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	controlQ := dbsqlc.New(controlTx)
	_, err = controlQ.LockMachineForLifecycle(ctx,
		dbsqlc.LockMachineForLifecycleParams{OrgID: testOrgID, ID: machine.ID})
	require.NoError(t, err, "lock explicit machine for lifecycle order")

	projectDeleteDone := integrationdb.RunAsyncError(func() error {
		_, deleteErr := fixture.store.Organizations().DeleteProjectOnceForIntegration(ctx, testOrgID, testProjectID,
			actor)
		return deleteErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineForLifecycle", 1)

	machineDeleteDone := integrationdb.RunAsyncError(func() error {
		_, deleteErr := fixture.store.Execution().IntegrationDeleteMachineOnce(ctx,
			executionstore.DeleteMachineInput{OrgID: testOrgID, MachineID: machine.ID})
		return deleteErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineForLifecycle", 2)

	require.NoError(t, controlTx.Commit(ctx), "release explicit machine lock control transaction")
	for label, done := range map[string]<-chan error{
		"project deletion": projectDeleteDone,
		"machine deletion": machineDeleteDone,
	} {
		require.NoError(t, integrationdb.Await(t, done, label), "%s after machine lock release", label)
	}

	_, err = fixture.store.Identity().GetProject(ctx, testOrgID, testProjectID)
	require.True(t, storeerr.IsNotFound(err), "deleted project lookup error = %v, want not found", err)
	deletedMachine, err := fixture.store.Execution().GetMachine(ctx, testOrgID, machine.ID)
	require.NoError(t, err, "load deleted explicit machine")
	if deletedMachine.LifecycleState != "deleted" || deletedMachine.DeletedAt == nil {
		t.Fatalf("deleted explicit machine = %+v", deletedMachine)
	}
	var grantCount int
	var bindingState string
	require.NoError(t, fixture.pool.QueryRow(
		ctx,
		`SELECT
		   (SELECT count(*)::integer FROM project_machine_grants WHERE id = $1),
		   state
		 FROM agent_machine_bindings
		 WHERE id = $2`,
		grant.ID,
		binding.ID,
	).Scan(&grantCount, &bindingState), "load explicit relationship outcome")
	require.Equal(t, 0, grantCount, "explicit relationship outcome")
	require.Equal(t, "released", bindingState, "explicit relationship outcome")
}

func TestAgentLaunchEntersProjectLifecycleBeforeLockingProfile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "project-profile-order@example.com", "Project Profile Order")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(
		t,
		ctx,
		store,
		"project-profile-order",
		"Project Profile Order",
		`
instruction: Verify project lifecycle admission precedes profile locking.
model:
  provider_config: openai-prod
  name: gpt-test
`,
	)

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	controlQ := dbsqlc.New(controlTx)
	require.NoError(t, controlQ.LockProjectLifecycleExclusive(ctx,
		dbsqlc.LockProjectLifecycleExclusiveParams{ProjectID: testProjectID}), "lock project lifecycle exclusively")

	launchDone := integrationdb.RunAsync(func() (executionstore.LaunchAgentResult, error) {
		return store.Execution().IntegrationLaunchAgentOnce(ctx, executionstore.LaunchAgentInput{
			ProjectID:      testProjectID,
			ProfileID:      profile.ID,
			AgentConfigID:  profile.CurrentConfigID,
			LaunchedBy:     identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: user.ID},
			IdempotencyKey: "project-profile-order",
		})
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockProjectLifecycleShared", 1)

	profileLockCtx, cancelProfileLock := context.WithTimeout(ctx, 2*time.Second)
	defer cancelProfileLock()
	_, err := controlQ.LockAgentProfile(profileLockCtx,
		dbsqlc.LockAgentProfileParams{ProjectID: testProjectID, ProfileID: profile.ID})
	require.NoError(t, err, "lock profile while launch waits for project lifecycle")
	require.NoError(t, controlTx.Commit(ctx), "release project lifecycle control transaction")

	outcome := integrationdb.Await(t, launchDone, "agent launch")
	require.NoError(t, outcome.Err, "launch after project lifecycle release")
	require.True(t, outcome.Value.Created, "launch result = %+v, want a new agent", outcome.Value)
}

func TestLaunchAndConfigReconciliationSerializePoolBeforeMachineEnvironment(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newMachineLifecycleLockOrderFixture(t, ctx, "launch-config-environment")
	machine, err := fixture.store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Shared Environment Machine",
		IdempotencyKey: "shared-environment-machine",
	})
	require.NoError(t, err, "create shared environment machine")
	_, _, err = fixture.store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachineID:      machine.ID,
		IdempotencyKey: "shared-environment-grant",
	})
	require.NoError(t, err, "grant shared environment machine")
	sourceYAML := fmt.Sprintf(`
instruction: Exercise machine source lock ordering.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_name: %s
  - machine_pool_name: %s
    max_machines: 1
    initial_num_machines: 0
tools:
  run_command: {}
`, machine.DisplayName, fixture.machinePool.Name)
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, fixture.store, "shared-environment-launch",
		"Shared Environment Launch", sourceYAML)
	nextConfig := mustCreateAgentConfigFromYAML(t, ctx, fixture.store, sourceYAML)

	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	controlQ := dbsqlc.New(controlTx)
	_, err = controlQ.LockMachinePoolForUpdate(ctx,
		dbsqlc.LockMachinePoolForUpdateParams{OrgID: testOrgID, ID: fixture.machinePool.ID})
	require.NoError(t, err, "lock shared machine pool")

	launchDone := integrationdb.RunAsync(func() (executionstore.LaunchAgentResult, error) {
		return fixture.store.Execution().IntegrationLaunchAgentOnce(ctx, executionstore.LaunchAgentInput{
			ProjectID:      testProjectID,
			ProfileID:      profile.ID,
			AgentConfigID:  profile.CurrentConfigID,
			LaunchedBy:     identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: fixture.userID},
			IdempotencyKey: "shared-environment-launch",
		})
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachinePoolForLifecycle", 1)

	environmentCtx, cancelEnvironment := context.WithTimeout(ctx, 2*time.Second)
	defer cancelEnvironment()
	require.NoError(t, controlQ.LockMachineEnvironmentKey(
		environmentCtx,
		dbsqlc.LockMachineEnvironmentKeyParams{MachineID: machine.ID},
	), "lock machine environment while launch waits for pool")

	configDone := integrationdb.RunAsync(func() (executionstore.ChangeAgentConfigResult, error) {
		return fixture.store.Execution().IntegrationChangeAgentConfigOnce(ctx, executionstore.ChangeAgentConfigInput{
			CreateAgentConfigInput: changeInputFromRecord(nextConfig),
			AgentID:                fixture.agent.ID,
			ActorType:              identitystore.PrincipalTypeUser,
			ActorID:                fixture.userID,
			IdempotencyKey:         "shared-environment-change",
		})
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachinePoolForLifecycle", 2)

	require.NoError(t, controlTx.Commit(ctx), "release pool and environment lock control transaction")
	launchOutcome := integrationdb.Await(t, launchDone, "launch")
	require.NoError(t, launchOutcome.Err, "launch after pool lock release")
	launched := launchOutcome.Value
	configOutcome := integrationdb.Await(t, configDone, "configuration reconciliation")
	require.NoError(t, configOutcome.Err, "configuration reconciliation after pool lock release")
	changed := configOutcome.Value

	require.Len(t, launched.MachineBindings, 1, "launched machine bindings")
	require.Equal(t, machine.ID, launched.MachineBindings[0].MachineID, "launched machine bindings")
	require.Equal(t, nextConfig.ID, changed.AgentConfig.ID, "changed config")
	_, err = fixture.store.q.GetAgentMachineBindingByMachine(ctx, dbsqlc.GetAgentMachineBindingByMachineParams{
		ProjectID:   testProjectID,
		AgentID:     fixture.agent.ID,
		MachineID:   machine.ID,
		BindingKind: string(executionstore.MachineBindingKindExplicit),
	})
	require.NoError(t, err, "load reconciled explicit machine binding")
}

func TestAgentLaunchAndExplicitGrantRevocationSerialize(t *testing.T) {
	t.Parallel()
	t.Run("launch wins", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fixture := newMachineLifecycleLockOrderFixture(t, ctx, "explicit-launch-wins")
		explicit := createExplicitGrantLifecycleFixture(t, ctx, fixture, "explicit-launch-wins")
		profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, fixture.store, "explicit-launch-wins",
			"Explicit Launch Wins", explicit.configYAML)

		controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
		require.NoError(t, dbsqlc.New(controlTx).LockMachineEnvironmentKey(
			ctx,
			dbsqlc.LockMachineEnvironmentKeyParams{MachineID: explicit.machine.ID},
		), "lock explicit machine environment")

		launchDone := integrationdb.RunAsync(func() (executionstore.LaunchAgentResult, error) {
			return fixture.store.Execution().IntegrationLaunchAgentOnce(ctx, executionstore.LaunchAgentInput{
				ProjectID:      testProjectID,
				ProfileID:      profile.ID,
				AgentConfigID:  profile.CurrentConfigID,
				LaunchedBy:     identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: fixture.userID},
				IdempotencyKey: "explicit-launch-wins",
			})
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineEnvironmentKey", 1)

		revokeDone := integrationdb.RunAsync(func() (executionstore.ProjectMachineGrantRecord, error) {
			return fixture.store.Execution().IntegrationDeleteProjectMachineGrantOnce(ctx, testOrgID, testProjectID,
				explicit.grant.ID)
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineForLifecycle", 1)
		require.NoError(t, controlTx.Commit(ctx), "release explicit launch control transaction")

		launched := integrationdb.AwaitSuccess(t, launchDone, "launch in one transaction attempt")
		require.True(t, launched.Created, "launch result = %+v", launched)
		require.Len(t, launched.MachineBindings, 1, "launch result = %+v", launched)
		require.Equal(t, explicit.machine.ID, launched.MachineBindings[0].MachineID, "launch result = %+v", launched)
		revoked := integrationdb.AwaitSuccess(t, revokeDone, "grant revocation in one transaction attempt")
		require.Equal(t, explicit.grant.ID, revoked.ID, "revoked grant")
		assertExplicitGrantLifecycleOutcome(t, ctx, fixture, explicit, launched.Agent.ID, 0, 1)
	})

	t.Run("revocation wins", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fixture := newMachineLifecycleLockOrderFixture(t, ctx, "explicit-revoke-launch")
		explicit := createExplicitGrantLifecycleFixture(t, ctx, fixture, "explicit-revoke-launch")
		profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, fixture.store, "explicit-revoke-launch",
			"Explicit Revoke Launch", explicit.configYAML)

		controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
		_, err := dbsqlc.New(controlTx).LockMachineForLifecycle(ctx,
			dbsqlc.LockMachineForLifecycleParams{OrgID: testOrgID, ID: explicit.machine.ID})
		require.NoError(t, err, "lock explicit machine")

		revokeDone := integrationdb.RunAsync(func() (executionstore.ProjectMachineGrantRecord, error) {
			return fixture.store.Execution().IntegrationDeleteProjectMachineGrantOnce(ctx, testOrgID, testProjectID,
				explicit.grant.ID)
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineForLifecycle", 1)

		launchDone := integrationdb.RunAsync(func() (executionstore.LaunchAgentResult, error) {
			return fixture.store.Execution().IntegrationLaunchAgentOnce(ctx, executionstore.LaunchAgentInput{
				ProjectID:      testProjectID,
				ProfileID:      profile.ID,
				AgentConfigID:  profile.CurrentConfigID,
				LaunchedBy:     identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: fixture.userID},
				IdempotencyKey: "explicit-revoke-launch",
			})
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineForLifecycle", 2)
		require.NoError(t, controlTx.Commit(ctx), "release explicit revocation control transaction")

		integrationdb.AwaitSuccess(t, revokeDone, "grant revocation in one transaction attempt")
		require.ErrorIs(t, integrationdb.Await(t, launchDone, "rejected launch").Err, storeerr.ErrNotFound,
			"launch after revocation error")
		assertExplicitGrantLifecycleOutcome(t, ctx, fixture, explicit, uuid.Nil, 0, 0)
		var agentCount int
		require.NoError(t, fixture.pool.QueryRow(ctx,
			`SELECT count(*)::integer FROM agents WHERE project_id = $1 AND idempotency_key = $2`, testProjectID,
			"explicit-revoke-launch").Scan(&agentCount), "count rejected launch agents")
		require.Equal(t, 0, agentCount, "rejected launch agents")
	})
}

func TestConfigReconciliationAndExplicitGrantRevocationSerialize(t *testing.T) {
	t.Parallel()
	t.Run("configuration wins", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fixture := newMachineLifecycleLockOrderFixture(t, ctx, "explicit-config-wins")
		explicit := createExplicitGrantLifecycleFixture(t, ctx, fixture, "explicit-config-wins")
		nextConfig := mustCreateAgentConfigFromYAML(t, ctx, fixture.store, explicit.configYAML)

		controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
		require.NoError(t, dbsqlc.New(controlTx).LockMachineEnvironmentKey(
			ctx,
			dbsqlc.LockMachineEnvironmentKeyParams{MachineID: explicit.machine.ID},
		), "lock explicit machine environment")

		configDone := integrationdb.RunAsync(func() (executionstore.ChangeAgentConfigResult, error) {
			return fixture.store.Execution().IntegrationChangeAgentConfigOnce(
				ctx,
				executionstore.ChangeAgentConfigInput{
					CreateAgentConfigInput: changeInputFromRecord(nextConfig),
					AgentID:                fixture.agent.ID,
					ActorType:              identitystore.PrincipalTypeUser,
					ActorID:                fixture.userID,
					IdempotencyKey:         "explicit-config-wins",
				},
			)
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineEnvironmentKey", 1)

		revokeDone := integrationdb.RunAsync(func() (executionstore.ProjectMachineGrantRecord, error) {
			return fixture.store.Execution().IntegrationDeleteProjectMachineGrantOnce(ctx, testOrgID, testProjectID,
				explicit.grant.ID)
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineForLifecycle", 1)
		require.NoError(t, controlTx.Commit(ctx), "release explicit config control transaction")

		changed := integrationdb.AwaitSuccess(t, configDone, "config change in one transaction attempt")
		require.Equal(t, nextConfig.ID, changed.AgentConfig.ID, "activated config")
		integrationdb.AwaitSuccess(t, revokeDone, "grant revocation in one transaction attempt")
		assertExplicitGrantLifecycleOutcome(t, ctx, fixture, explicit, fixture.agent.ID, 0, 1)
		assertAgentCurrentConfig(t, ctx, fixture, fixture.agent.ID, nextConfig.ID)
	})

	t.Run("revocation wins", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fixture := newMachineLifecycleLockOrderFixture(t, ctx, "explicit-revoke-config")
		explicit := createExplicitGrantLifecycleFixture(t, ctx, fixture, "explicit-revoke-config")
		nextConfig := mustCreateAgentConfigFromYAML(t, ctx, fixture.store, explicit.configYAML)

		controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
		_, err := dbsqlc.New(controlTx).LockMachineForLifecycle(ctx,
			dbsqlc.LockMachineForLifecycleParams{OrgID: testOrgID, ID: explicit.machine.ID})
		require.NoError(t, err, "lock explicit machine")

		revokeDone := integrationdb.RunAsync(func() (executionstore.ProjectMachineGrantRecord, error) {
			return fixture.store.Execution().IntegrationDeleteProjectMachineGrantOnce(ctx, testOrgID, testProjectID,
				explicit.grant.ID)
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineForLifecycle", 1)

		configDone := integrationdb.RunAsync(func() (executionstore.ChangeAgentConfigResult, error) {
			return fixture.store.Execution().IntegrationChangeAgentConfigOnce(
				ctx,
				executionstore.ChangeAgentConfigInput{
					CreateAgentConfigInput: changeInputFromRecord(nextConfig),
					AgentID:                fixture.agent.ID,
					ActorType:              identitystore.PrincipalTypeUser,
					ActorID:                fixture.userID,
					IdempotencyKey:         "explicit-revoke-config",
				},
			)
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachineForLifecycle", 2)
		require.NoError(t, controlTx.Commit(ctx), "release explicit config revocation control transaction")

		integrationdb.AwaitSuccess(t, revokeDone, "grant revocation in one transaction attempt")
		require.ErrorIs(t, integrationdb.Await(t, configDone,
			"rejected config change").Err, storeerr.ErrNotFound, "config change after revocation error")
		assertExplicitGrantLifecycleOutcome(t, ctx, fixture, explicit, fixture.agent.ID, 0, 0)
		assertAgentCurrentConfig(t, ctx, fixture, fixture.agent.ID, fixture.agent.CurrentConfigID)
	})
}

type explicitGrantLifecycleFixture struct {
	machine    executionstore.MachineRecord
	grant      executionstore.ProjectMachineGrantRecord
	configYAML string
}

func createExplicitGrantLifecycleFixture(
	t *testing.T,
	ctx context.Context,
	fixture machineLifecycleLockOrderFixture,
	label string,
) explicitGrantLifecycleFixture {
	t.Helper()
	machine, err := fixture.store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Explicit Lifecycle " + label,
		IdempotencyKey: "explicit-lifecycle-machine-" + label,
	})
	require.NoError(t, err, "create explicit lifecycle machine")
	grant, _, err := fixture.store.Execution().CreateProjectMachineGrant(
		ctx,
		executionstore.CreateProjectMachineGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachineID:      machine.ID,
			IdempotencyKey: "explicit-lifecycle-grant-" + label,
		},
	)
	require.NoError(t, err, "create explicit lifecycle grant")
	return explicitGrantLifecycleFixture{
		machine: machine,
		grant:   grant,
		configYAML: fmt.Sprintf(`
instruction: Exercise explicit machine lifecycle admission.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_name: %s
tools:
  run_command: {}
`, machine.DisplayName),
	}
}

func assertExplicitGrantLifecycleOutcome(
	t *testing.T,
	ctx context.Context,
	fixture machineLifecycleLockOrderFixture,
	explicit explicitGrantLifecycleFixture,
	agentID uuid.UUID,
	wantGrants, wantBindings int,
) {
	t.Helper()
	var grantCount, bindingCount int
	require.NoError(t, fixture.pool.QueryRow(
		ctx,
		`SELECT
		   (SELECT count(*)::integer FROM project_machine_grants WHERE id = $1),
		   (SELECT count(*)::integer
		    FROM agent_machine_bindings
		    WHERE project_id = $2
		      AND machine_id = $3
		      AND ($4::uuid = '00000000-0000-0000-0000-000000000000' OR agent_id = $4)
		      AND state = 'attached')`,
		explicit.grant.ID,
		testProjectID,
		explicit.machine.ID,
		agentID,
	).Scan(&grantCount, &bindingCount), "load explicit grant lifecycle outcome")
	require.Equal(t, wantGrants, grantCount, "explicit lifecycle outcome grants")
	require.Equal(t, wantBindings, bindingCount, "explicit lifecycle outcome grants")
}

func assertAgentCurrentConfig(
	t *testing.T,
	ctx context.Context,
	fixture machineLifecycleLockOrderFixture,
	agentID, wantConfigID uuid.UUID,
) {
	t.Helper()
	var configID uuid.UUID
	require.NoError(t, fixture.pool.QueryRow(ctx,
		`SELECT current_config_id FROM agents WHERE project_id = $1 AND id = $2`, testProjectID,
		agentID).Scan(&configID), "load agent current config")
	require.Equal(t, wantConfigID, configID, "agent current config")
}

func TestProjectDeletionWaitsForConcurrentAgentArchive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := runScopeDeletionAfterConcurrentAgentArchive(
		t,
		ctx,
		"project-archive",
		"LockProjectLifecycleExclusive",
		func(
			fixture machineLifecycleLockOrderFixture,
			actor *executionstore.ActorParams,
			_ identitystore.PrincipalRecord,
		) error {
			_, err := fixture.store.Organizations().DeleteProjectOnceForIntegration(ctx, testOrgID, testProjectID,
				actor)
			return err
		},
	)
	_, err := fixture.store.Identity().GetProject(ctx, testOrgID, testProjectID)
	require.True(t, storeerr.IsNotFound(err), "deleted project lookup error = %v, want not found", err)
}

func TestOrganizationDeletionWaitsForConcurrentAgentArchive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := runScopeDeletionAfterConcurrentAgentArchive(
		t,
		ctx,
		"organization-archive",
		"LockOrganizationLifecycleExclusive",
		func(
			fixture machineLifecycleLockOrderFixture,
			_ *executionstore.ActorParams,
			owner identitystore.PrincipalRecord,
		) error {
			_, err := fixture.store.Organizations().DeleteOrganizationOnceForIntegration(ctx, testOrgID, owner)
			return err
		},
	)
	_, err := fixture.store.Identity().GetOrg(ctx, testOrgID)
	require.True(t, storeerr.IsNotFound(err), "deleted organization lookup error = %v, want not found", err)
}

func TestPoolMachineToolOperationsEnterProjectLifecycle(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"create", "delete"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newMachineLifecycleLockOrderFixture(t, ctx, "project-tool-"+operation)
			var runOperation func() error
			if operation == "create" {
				runOperation = func() error {
					_, err := fixture.createMachineOnce(ctx)
					return err
				}
			} else {
				created, err := fixture.createMachineOnce(ctx)
				require.NoError(t, err, "create machine before delete operation")
				runOperation = func() error {
					_, err := executeToolCallOnceForLockOrder[executionstore.PoolMachineRecord](
						ctx,
						fixture.store,
						fixture.transaction(fixture.deleteToolCallID),
						executionstore.DeletePoolMachineForToolCall(
							executionstore.DeletePoolMachineInput{MachineID: created.Machine.Binding.MachineID},
							acceptedPoolMachineCompletionForTest,
						),
					)
					return err
				}
			}

			controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
			_, err := dbsqlc.New(controlTx).LockAgentInProject(ctx,
				dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: fixture.agent.ID})
			require.NoError(t, err, "lock agent for project deletion")

			actor := scopeDeletionActor(t, fixture)
			deleteDone := integrationdb.RunAsyncError(func() error {
				_, deleteErr := fixture.store.Organizations().DeleteProjectOnceForIntegration(context.Background(),
					testOrgID, testProjectID, actor)
				return deleteErr
			})
			integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentInProject", 1)

			operationDone := integrationdb.RunAsyncError(runOperation)
			integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockProjectLifecycleShared", 1)
			require.NoError(t, controlTx.Commit(ctx), "release project tool control transaction")
			require.NoError(t, integrationdb.Await(t, deleteDone, "project deletion"), "delete project")
			require.ErrorIs(t, integrationdb.Await(t, operationDone, "pool machine "+operation), storeerr.ErrNotFound, "%s",
				operation)
		})
	}
}

func TestProjectGrantCreationWaitingBehindDeletionRejectsInactiveProject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newMachineLifecycleLockOrderFixture(t, ctx, "project-admission")
	targetPool := createLaunchTestMachinePool(
		t,
		ctx,
		fixture.store,
		"Project Admission Target",
		"test.provider",
		storagefixture.DefaultMachineFields{
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"project-admission"}`),
		},
		2,
		fixture.now.Add(6*time.Second),
	)
	targetMachine, err := fixture.store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Project Admission Target",
		IdempotencyKey: "project-admission-target",
	})
	require.NoError(t, err, "create project admission target machine")

	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	controlQ := dbsqlc.New(controlTx)
	_, err = controlQ.LockAgentInProject(ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: fixture.agent.ID})
	require.NoError(t, err, "lock agent for project deletion")

	actor := scopeDeletionActor(t, fixture)
	deleteDone := integrationdb.RunAsyncError(func() error {
		_, deleteErr := fixture.store.Organizations().DeleteProjectOnceForIntegration(ctx, testOrgID, testProjectID,
			actor)
		return deleteErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentInProject", 1)

	poolGrantDone := integrationdb.RunAsyncError(func() error {
		_, createErr := fixture.store.Execution().CreateProjectMachinePoolGrant(
			ctx,
			executionstore.CreateProjectMachinePoolGrantInput{
				OrgID:          testOrgID,
				ProjectID:      testProjectID,
				MachinePoolID:  targetPool.ID,
				IdempotencyKey: "project-admission-pool-grant",
			},
		)
		return createErr
	})
	explicitGrantDone := integrationdb.RunAsyncError(func() error {
		_, _, createErr := fixture.store.Execution().CreateProjectMachineGrant(
			ctx,
			executionstore.CreateProjectMachineGrantInput{
				OrgID:          testOrgID,
				ProjectID:      testProjectID,
				MachineID:      targetMachine.ID,
				IdempotencyKey: "project-admission-explicit-grant",
			},
		)
		return createErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockProjectLifecycleShared", 2)

	require.NoError(t, controlTx.Commit(ctx), "release source lock control transaction")
	require.NoError(t, integrationdb.Await(t, deleteDone, "project deletion"), "delete project")
	for label, done := range map[string]<-chan error{
		"machine-pool grant": poolGrantDone,
		"explicit grant":     explicitGrantDone,
	} {
		require.ErrorIs(t, integrationdb.Await(t, done, label+" creation"), storeerr.ErrNotFound, "%s", label)
	}

	var poolGrantCount, explicitGrantCount int
	require.NoError(t, fixture.pool.QueryRow(
		ctx,
		`SELECT
		   (SELECT count(*)::int FROM project_machine_pool_grants
		    WHERE project_id = $1 AND machine_pool_id = $2),
		   (SELECT count(*)::int FROM project_machine_grants
		    WHERE project_id = $1 AND machine_id = $3)`,
		testProjectID,
		targetPool.ID,
		targetMachine.ID,
	).Scan(&poolGrantCount, &explicitGrantCount), "count relationships beneath deleted project")
	require.Equal(t, 0, poolGrantCount, "relationships beneath deleted project: pool grants")
	require.Equal(t, 0, explicitGrantCount, "relationships beneath deleted project: pool grants")
}

func TestMCPReconciliationWaitingBehindProjectDeletionRejectsInactiveProject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newMachineLifecycleLockOrderFixture(t, ctx, "mcp-project-delete")

	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	_, err := dbsqlc.New(controlTx).LockAgentInProject(ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: fixture.agent.ID})
	require.NoError(t, err, "lock agent for project deletion")

	actor := scopeDeletionActor(t, fixture)
	deleteDone := integrationdb.RunAsyncError(func() error {
		_, deleteErr := fixture.store.Organizations().DeleteProjectOnceForIntegration(ctx, testOrgID, testProjectID,
			actor)
		return deleteErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentInProject", 1)

	reconcileDone := integrationdb.RunAsyncError(func() error {
		_, reconcileErr := fixture.store.Execution().ReconcileAgentMCPConnections(ctx, testProjectID, fixture.agent.ID,
			[]agentconfig.RuntimeMCPServer{{ServerKey: "project-delete-race", URL: "https://example.com/mcp"}})
		return reconcileErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockProjectLifecycleShared", 1)

	require.NoError(t, controlTx.Commit(ctx), "release source lock control transaction")
	require.NoError(t, integrationdb.Await(t, deleteDone, "project deletion"), "delete project")
	require.ErrorIs(t, integrationdb.Await(t, reconcileDone, "mcp reconciliation"), storeerr.ErrNotFound,
		"mcp reconciliation after project deletion error")

	var connectionCount int
	require.NoError(t, fixture.pool.QueryRow(
		ctx,
		`SELECT count(*)::int
		 FROM agent_mcp_connections
		 WHERE agent_id = $1 AND server_key = 'project-delete-race'`,
		fixture.agent.ID,
	).Scan(&connectionCount), "count mcp connections after project deletion race")
	require.Equal(t, 0, connectionCount, "mcp connections created beneath deleted project")
}

func TestMCPReconciliationWaitingBehindAgentArchiveRejectsArchivedAgent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newMachineLifecycleLockOrderFixture(t, ctx, "mcp-archive")

	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	_, err := dbsqlc.New(controlTx).LockAgentInProject(ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: fixture.agent.ID})
	require.NoError(t, err, "lock agent before archive")

	actor := scopeDeletionActor(t, fixture)
	archiveDone := integrationdb.RunAsyncError(func() error {
		_, _, archiveErr := fixture.store.Execution().IntegrationArchiveAgentOnce(ctx, testProjectID, fixture.agent.ID,
			actor)
		return archiveErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentExclusiveInProject", 1)

	reconcileDone := integrationdb.RunAsyncError(func() error {
		_, reconcileErr := fixture.store.Execution().ReconcileAgentMCPConnections(ctx, testProjectID, fixture.agent.ID,
			[]agentconfig.RuntimeMCPServer{{ServerKey: "archive-race", URL: "https://example.com/mcp"}})
		return reconcileErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentExclusiveInProject", 2)

	require.NoError(t, controlTx.Commit(ctx), "release agent lock control transaction")
	require.NoError(t, integrationdb.Await(t, archiveDone, "agent archival"), "archive agent")
	require.ErrorIs(t, integrationdb.Await(t, reconcileDone,
		"mcp reconciliation"), storeerr.ErrStateTransitionConflict, "mcp reconciliation after archive error")

	var connectionCount int
	require.NoError(t, fixture.pool.QueryRow(
		ctx,
		`SELECT count(*)::int
		 FROM agent_mcp_connections
		 WHERE agent_id = $1 AND server_key = 'archive-race'`,
		fixture.agent.ID,
	).Scan(&connectionCount), "count mcp connections after archive race")
	require.Equal(t, 0, connectionCount, "mcp connections created beneath archived agent")
}

func TestConfigChangeWaitingBehindAgentArchiveRejectsNewAdmission(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	fixture := newMachineLifecycleLockOrderFixture(t, ctx, "config-archive")
	config := mustCreateAgentConfigFromYAML(t, ctx, fixture.store, `
instruction: Verify archived agents reject new config changes.
model:
  provider_config: openai-prod
  name: gpt-test
`)
	acceptedInput := executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(config),
		AgentID:                fixture.agent.ID,
		ActorType:              identitystore.PrincipalTypeUser,
		ActorID:                fixture.userID,
		IdempotencyKey:         "config-before-archive",
	}
	accepted, err := fixture.store.Execution().ChangeAgentConfig(ctx, acceptedInput)
	require.NoError(t, err, "change config before archive")

	releaseArchive := startAgentArchiveBlockedAtAgent(t, ctx, fixture)

	rejectedInput := acceptedInput
	rejectedInput.IdempotencyKey = "config-after-archive"
	changeDone := integrationdb.RunAsyncError(func() error {
		_, changeErr := fixture.store.Execution().IntegrationChangeAgentConfigOnce(ctx, rejectedInput)
		return changeErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentMachineSources", 1)

	releaseArchive()
	require.ErrorIs(t, integrationdb.Await(t, changeDone,
		"rejected config change"), storeerr.ErrStateTransitionConflict, "new config change after archive error")

	replayed, err := fixture.store.Execution().ChangeAgentConfig(ctx, acceptedInput)
	require.NoError(t, err, "replay config change after archive")
	if replayed.ConfigChange.AgentInput.ID != accepted.ConfigChange.AgentInput.ID ||
		replayed.ConfigChange.Event.ID != accepted.ConfigChange.Event.ID {
		t.Fatalf("archived config replay = %+v, want %+v", replayed.ConfigChange, accepted.ConfigChange)
	}
	var state string
	var currentConfigID uuid.UUID
	var rejectedInputs int
	var hasWakeup bool
	require.NoError(t, fixture.pool.QueryRow(
		ctx,
		`SELECT agent.state,
		        agent.current_config_id,
		        count(input.id)::integer,
		        EXISTS (SELECT 1 FROM agent_wakeups wake WHERE wake.agent_id = agent.id)
		 FROM agents agent
		 LEFT JOIN agent_inputs input ON input.agent_id = agent.id
		   AND input.idempotency_scope = 'agent_config_change'
		   AND input.input_idempotency_key = $2
		 WHERE agent.id = $1
		 GROUP BY agent.id`,
		fixture.agent.ID,
		rejectedInput.IdempotencyKey,
	).Scan(&state, &currentConfigID, &rejectedInputs, &hasWakeup), "load config archive outcome")
	require.Equal(t, string(executionstore.AgentStateArchived), state, "config archive outcome")
	require.Equal(t, config.ID, currentConfigID, "config archive outcome")
	require.Equal(t, 0, rejectedInputs, "config archive outcome")
	require.False(t, hasWakeup, "config archive outcome")
}

func TestPoolMachineCreationWaitingBehindAgentArchiveRejectsArchivedAgent(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	fixture := newMachineLifecycleLockOrderFixture(t, ctx, "pool-machine-archive")

	releaseArchive := startAgentArchiveBlockedAtAgent(t, ctx, fixture)

	createDone := integrationdb.RunAsyncError(func() error {
		_, createErr := fixture.createMachineOnce(ctx)
		return createErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentMachineSources", 1)

	releaseArchive()
	require.ErrorIs(t, integrationdb.Await(
		t, createDone, "rejected pool-machine creation",
	), storeerr.ErrStateTransitionConflict, "pool-machine creation after archive error")

	var machineCount, bindingCount int
	require.NoError(t, fixture.pool.QueryRow(
		ctx,
		`SELECT
		   (SELECT count(*)::integer FROM machines WHERE machine_pool_id = $1),
		   (SELECT count(*)::integer FROM agent_machine_bindings
		    WHERE agent_id = $2 AND create_tool_call_id = $3)`,
		fixture.machinePool.ID,
		fixture.agent.ID,
		fixture.createToolCallID,
	).Scan(&machineCount, &bindingCount), "load pool-machine archive outcome")
	require.Equal(t, 0, machineCount, "pool-machine archive outcome")
	require.Equal(t, 0, bindingCount, "pool-machine archive outcome")
	toolCall, err := fixture.store.Execution().GetToolCall(ctx, testProjectID, fixture.agent.ID,
		fixture.createToolCallID)
	require.NoError(t, err, "load archived create-machine tool call")
	require.Equal(t, executionstore.ToolCallStateCompleted, toolCall.State, "archived create-machine tool call state")
}

func startAgentArchiveBlockedAtAgent(
	t *testing.T,
	ctx context.Context,
	fixture machineLifecycleLockOrderFixture,
) func() {
	t.Helper()
	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	_, err := dbsqlc.New(controlTx).LockAgentInProject(ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: fixture.agent.ID})
	require.NoError(t, err, "lock agent before archive")
	actor := scopeDeletionActor(t, fixture)
	archiveDone := integrationdb.RunAsyncError(func() error {
		_, _, archiveErr := fixture.store.Execution().IntegrationArchiveAgentOnce(ctx, testProjectID, fixture.agent.ID,
			actor)
		return archiveErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentExclusiveInProject", 1)
	return func() {
		t.Helper()
		require.NoError(t, controlTx.Commit(ctx), "release agent archive control transaction")
		require.NoError(t, integrationdb.Await(t, archiveDone, "agent archive"), "archive agent after source lock")
	}
}

func runScopeDeletionAfterConcurrentAgentArchive(
	t *testing.T,
	ctx context.Context,
	label string,
	deletionGateQuery string,
	deleteScope func(machineLifecycleLockOrderFixture, *executionstore.ActorParams, identitystore.PrincipalRecord) error,
) machineLifecycleLockOrderFixture {
	t.Helper()
	fixture := newMachineLifecycleLockOrderFixture(t, ctx, label)
	owner := userPrincipal(createSecretTestUser(t, ctx, fixture.store, label+" owner", "owner").ID)
	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	controlQ := dbsqlc.New(controlTx)
	_, err := controlQ.LockAgentInProject(ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: fixture.agent.ID})
	require.NoError(t, err, "lock agent before archive")

	actor := scopeDeletionActor(t, fixture)
	archiveDone := integrationdb.RunAsyncError(func() error {
		_, _, archiveErr := fixture.store.Execution().IntegrationArchiveAgentOnce(ctx, testProjectID, fixture.agent.ID,
			actor)
		return archiveErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentExclusiveInProject", 1)

	deleteDone := integrationdb.RunAsyncError(func() error { return deleteScope(fixture, actor, owner) })
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, deletionGateQuery, 1)
	require.NoError(t, controlTx.Commit(ctx), "release archive control transaction")
	require.NoError(t, integrationdb.Await(t, archiveDone, "agent archival"), "archive agent that won the source gate")
	require.NoError(t, integrationdb.Await(t, deleteDone, "scope deletion"),
		"delete scope after concurrent agent archival")
	return fixture
}

type machineLifecycleLockOrderFixture struct {
	pool             *pgxpool.Pool
	store            *Store
	now              time.Time
	userID           uuid.UUID
	machinePool      executionstore.MachinePoolRecord
	poolGrant        executionstore.ProjectMachinePoolGrantRecord
	agent            executionstore.AgentRecord
	runtimeLock      executionstore.AgentRuntimeLockRecord
	createToolCallID uuid.UUID
	deleteToolCallID uuid.UUID
}

func newMachineLifecycleLockOrderFixture(
	t *testing.T,
	ctx context.Context,
	label string,
) machineLifecycleLockOrderFixture {
	t.Helper()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	user := mustCreateProjectDeveloperUser(t, ctx, store, fmt.Sprintf("machine-lifecycle-%s@example.com", label),
		"Machine Lifecycle "+label)
	machinePool := createLaunchTestMachinePool(t, ctx, store, "Machine Lifecycle "+label, "test.provider",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"lock-order"}`)},
		2, now.Add(time.Second))
	poolGrant := mustGrantMachinePool(t, ctx, store, machinePool.ID, "machine-lifecycle-grant-"+label)
	config := mustCreateAgentConfigFromYAML(t, ctx, store, fmt.Sprintf(`
instruction: Exercise pool-machine lifecycle locking.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: %s
    max_machines: 2
    initial_num_machines: 0
tools:
  create_machine:
    type: built_in
  delete_machine:
    type: built_in
`, machinePool.Name))
	agent, err := store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
		ProjectID:       testProjectID,
		CurrentConfigID: config.ID,
	})
	require.NoError(t, err, "create lifecycle lock-order agent")
	runtimeLock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire lifecycle lock-order runtime")
	toolCalls := createPoolMachineToolCalls(
		t,
		ctx,
		store,
		agent.ID,
		user.ID,
		config.ID,
		runtimeLock,
		"machine-lifecycle-"+label,
		[]poolMachineToolCallSpec{
			{Label: "create", Name: "create_machine", Input: json.RawMessage(`{}`)},
			{Label: "delete", Name: "delete_machine", Input: json.RawMessage(`{}`)},
		},
	)
	return machineLifecycleLockOrderFixture{
		pool:             pool,
		store:            store,
		now:              now,
		userID:           user.ID,
		machinePool:      machinePool,
		poolGrant:        poolGrant,
		agent:            agent,
		runtimeLock:      runtimeLock,
		createToolCallID: toolCalls["create"],
		deleteToolCallID: toolCalls["delete"],
	}
}

func (f machineLifecycleLockOrderFixture) transaction(toolCallID uuid.UUID) executionstore.ExecuteToolCallInput {
	return executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       f.agent.ID,
		ToolCallID:    toolCallID,
		RuntimeLockID: f.runtimeLock.ID,
	}
}

func (f machineLifecycleLockOrderFixture) createMachineOnce(
	ctx context.Context,
) (executionstore.CreatePoolMachineResult, error) {
	return executeToolCallOnceForLockOrder[executionstore.CreatePoolMachineResult](
		ctx,
		f.store,
		f.transaction(f.createToolCallID),
		executionstore.CreatePoolMachineForToolCall(
			executionstore.CreatePoolMachineInput{MachinePoolID: f.machinePool.ID},
			acceptedPoolMachineCompletionForTest,
		),
	)
}

func executeToolCallOnceForLockOrder[T any](
	ctx context.Context,
	store *Store,
	input executionstore.ExecuteToolCallInput,
	command executionstore.ToolCallCommand,
) (T, error) {
	executed, err := store.Execution().IntegrationExecuteToolCallOnce(ctx, input, command)
	if err != nil {
		var zero T
		return zero, err
	}
	result, ok := executed.CommandResult.(T)
	if !ok {
		var zero T
		return zero, fmt.Errorf("tool call command returned %T", executed.CommandResult)
	}
	return result, nil
}

func assertPoolMachineRevokedAfterConcurrentCreate(
	t *testing.T,
	ctx context.Context,
	fixture machineLifecycleLockOrderFixture,
	machineID uuid.UUID,
) {
	t.Helper()
	_, err := fixture.store.Execution().GetProjectMachinePoolGrant(ctx, testOrgID, testProjectID, fixture.poolGrant.ID)
	require.True(t, storeerr.IsNotFound(err), "revoked project machine-pool grant lookup error = %v, want not found", err)
	machine, err := fixture.store.Execution().GetMachine(ctx, testOrgID, machineID)
	require.NoError(t, err, "load concurrently created and revoked machine")
	if machine.LifecycleState != "deleting" || machine.LifecycleReasonCode != "pool_grant_revoked" {
		t.Fatalf("concurrently created and revoked machine = %+v", machine)
	}
	toolCall, err := fixture.store.Execution().GetToolCall(ctx, testProjectID, fixture.agent.ID,
		fixture.createToolCallID)
	require.NoError(t, err, "load concurrently completed create-machine tool call")
	require.Equal(t, executionstore.ToolCallStateCompleted, toolCall.State, "create-machine tool call state")
}
