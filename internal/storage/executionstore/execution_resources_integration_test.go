//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

func TestInstallationIsSeededSingleton(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	var installationID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM installation WHERE singleton_key = 1`).Scan(&installationID),
		"get installation")
	require.NotEqual(t, uuid.Nil, installationID, "installation id is empty")
	_, err := pool.Exec(ctx, `INSERT INTO installation DEFAULT VALUES`)
	require.Error(t, err, "second installation was inserted")
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*)::int FROM installation`).Scan(&count), "count installations")
	require.Equal(t, 1, count, "installation count")
}

func TestInsertAgentMachineBindingRejectsDuplicateBinding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	now := time.Date(2026, 5, 18, 12, 45, 0, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "agent-machine-binding-replay@example.com",
		DisplayName: "Agent Machine Binding Replay Tester",
	})
	require.NoError(t, err, "create user")
	agentID := mustCreateAgent(t, ctx, store)
	machine := createContextMachine(t, ctx, store, testID("agent_machine_binding_replay"), user.ID, now)
	_, err = executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               agentID,
			ProjectMachineGrantID: machine.GrantID,
			BindingKind:           "explicit",
			Description:           "primary",
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err, "bind machine")
	_, err = executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               agentID,
			ProjectMachineGrantID: machine.GrantID,
			BindingKind:           "explicit",
			Description:           "primary",
			Cwd:                   "/work",
		},
	)
	require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict, "duplicate binding error")
	_, err = store.Execution().DeleteProjectMachineGrant(ctx, testOrgID, testProjectID, machine.GrantID)
	require.NoError(t, err, "revoke grant")
	_, err = executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               agentID,
			ProjectMachineGrantID: machine.GrantID,
			BindingKind:           "explicit",
			Description:           "primary",
			Cwd:                   "/work",
		},
	)
	require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict, "duplicate binding after grant revoke error")
}

func TestAgentMachineObservationsTrackAttachedBYOGrantAvailability(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "agent-machine-observation@example.com",
		DisplayName: "Agent Machine Observation Tester",
	})
	require.NoError(t, err, "create user")
	agentID := mustCreateAgent(t, ctx, store)
	machine := createContextMachine(t, ctx, store, testID("agent_machine_observation"), user.ID, now)
	binding, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               agentID,
			ProjectMachineGrantID: machine.GrantID,
			BindingKind:           executionstore.MachineBindingKindExplicit,
			Description:           "developer machine",
			Cwd:                   "/workspace",
		},
	)
	require.NoError(t, err, "bind BYO machine")

	observations, err := store.Execution().ListAgentMachineObservations(ctx, testProjectID, agentID)
	require.NoError(t, err, "list offline BYO observation")
	require.Len(t, observations, 1, "offline BYO observations")
	offline := observations[0]
	if offline.MachineID != binding.MachineID || offline.SourceKind != executionstore.MachineSourceKindBYO ||
		offline.BindingKind != executionstore.MachineBindingKindExplicit ||
		offline.BindingState != executionstore.AgentMachineBindingStateAttached ||
		offline.DisplayName != machine.Machine.DisplayName || offline.MachinePoolName != "" ||
		offline.ConnectionState != executionstore.MachineConnectionStateOffline || offline.Executable ||
		offline.Description != "developer machine" || offline.Cwd != "/workspace" {
		t.Fatalf("offline BYO observation = %+v", offline)
	}

	token, err := store.Execution().CreateBYOMachineDaemonToken(ctx, executionstore.CreateBYOMachineDaemonTokenInput{
		OrgID:     testOrgID,
		MachineID: machine.Machine.ID,
		Name:      "observation daemon",
	})
	require.NoError(t, err, "create BYO daemon token")
	_, err = store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            testOrgID,
		MachineID:        machine.Machine.ID,
		DaemonTokenID:    token.Record.ID,
		DaemonInstanceID: testID("daemon_agent_machine_observation"),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "register BYO daemon runtime")
	online, err := executionstore.IntegrationGetAgentMachineObservationByMachineID(ctx, store.q, testProjectID, agentID,
		binding.MachineID)
	require.NoError(t, err, "inspect online BYO observation")
	if online.ConnectionState != executionstore.MachineConnectionStateOnline || !online.Executable {
		t.Fatalf("online BYO observation = %+v", online)
	}

	_, err = store.Execution().DeleteProjectMachineGrant(ctx, testOrgID, testProjectID, machine.GrantID)
	require.NoError(t, err, "revoke BYO machine grant")
	observations, err = store.Execution().ListAgentMachineObservations(ctx, testProjectID, agentID)
	require.NoError(t, err, "list BYO observations after grant revoke")
	require.Len(t, observations, 1, "revoked BYO observations")
	require.True(t, observations[0].ProjectGrantMissing, "revoked BYO observations")
	revoked, err := executionstore.IntegrationGetAgentMachineObservationByMachineID(ctx, store.q, testProjectID,
		agentID, binding.MachineID)
	require.NoError(t, err, "inspect BYO observation after grant revoke")
	if revoked.BindingState != executionstore.AgentMachineBindingStateAttached ||
		!revoked.ProjectGrantMissing || revoked.Executable {
		t.Fatalf("revoked BYO observation = %+v", revoked)
	}

	_, _, err = store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachineID:      machine.Machine.ID,
		IdempotencyKey: "idem-agent-machine-observation-regrant",
	})
	require.NoError(t, err, "regrant BYO machine")
	regranted, err := executionstore.IntegrationGetAgentMachineObservationByMachineID(ctx, store.q, testProjectID,
		agentID, binding.MachineID)
	require.NoError(t, err, "inspect BYO observation after regrant")
	require.False(t, regranted.ProjectGrantMissing, "regranted BYO observation = %+v, want executable", regranted)
	require.True(t, regranted.Executable, "regranted BYO observation = %+v, want executable", regranted)

	released, err := store.q.ReleaseExplicitAgentMachineBinding(ctx, dbsqlc.ReleaseExplicitAgentMachineBindingParams{
		ProjectID: testProjectID,
		AgentID:   agentID,
		MachineID: machine.Machine.ID,
	})
	require.NoError(t, err, "release explicit binding")
	require.Equal(t, int64(1), released, "release explicit binding")
	observations, err = store.Execution().ListAgentMachineObservations(ctx, testProjectID, agentID)
	require.NoError(t, err, "list BYO observations after release")
	require.Len(t, observations, 0, "released BYO observations")
	_, err = executionstore.IntegrationGetAgentMachineObservationByMachineID(ctx, store.q, testProjectID, agentID,
		binding.MachineID)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "inspect released BYO observation error")
}

func TestReleasedAgentMachineBindingCanReattach(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	now := time.Date(2026, 5, 18, 12, 46, 0, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "agent-machine-binding-history@example.com",
		DisplayName: "Agent Machine Binding History Tester",
	})
	require.NoError(t, err, "create user")
	firstAgentID := mustCreateAgent(t, ctx, store)
	secondAgentID := mustCreateAgent(t, ctx, store)
	machine := createContextMachine(t, ctx, store, testID("agent_machine_binding_history"), user.ID, now)
	_, err = executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               firstAgentID,
			ProjectMachineGrantID: machine.GrantID,
			BindingKind:           "pool",
		},
	)
	require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict, "pool binding to BYO machine error")
	first, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               firstAgentID,
			ProjectMachineGrantID: machine.GrantID,
			BindingKind:           "explicit",
		},
	)
	require.NoError(t, err, "bind first agent")
	second, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               secondAgentID,
			ProjectMachineGrantID: machine.GrantID,
			BindingKind:           "explicit",
		},
	)
	require.NoError(t, err, "bind second agent to shared machine")
	updated, err := store.q.ReleaseExplicitAgentMachineBinding(ctx, dbsqlc.ReleaseExplicitAgentMachineBindingParams{
		ProjectID: testProjectID,
		AgentID:   firstAgentID,
		MachineID: machine.Machine.ID,
	})
	require.NoError(t, err, "release first binding")
	require.Equal(t, int64(1), updated, "release first binding")
	rebound, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               firstAgentID,
			ProjectMachineGrantID: machine.GrantID,
			BindingKind:           "explicit",
		},
	)
	require.NoError(t, err, "reattach first agent")
	if rebound.ID == first.ID || rebound.MachineID != first.MachineID {
		t.Fatalf("reattached binding reused history: first=%+v rebound=%+v", first, rebound)
	}
	released := getAgentMachineBindingForTest(t, ctx, store, testProjectID, firstAgentID, first.ID)
	shared := getAgentMachineBindingForTest(t, ctx, store, testProjectID, secondAgentID, second.ID)
	require.Equal(t, executionstore.AgentMachineBindingState("released"), released.State, "binding states after reattach")
	require.Equal(t, executionstore.AgentMachineBindingState("attached"), shared.State, "binding states after reattach")
	var historyCount int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*)::integer
		FROM agent_machine_bindings
		WHERE project_id = $1 AND agent_id = $2 AND machine_id = $3
	`, testProjectID, firstAgentID, machine.Machine.ID).Scan(&historyCount), "count binding history")
	require.Equal(t, 2, historyCount, "binding history count")
}

func TestUpdateMachineRejectsBindingEnvironmentConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	secretID := createMachinePoolProviderAuthSecretForTest(t, ctx, store, "secret-value")
	machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Machine Binding Conflict",
		IdempotencyKey: "idem-machine-binding-conflict",
	})
	require.NoError(t, err, "create machine")
	_, _, err = store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachineID:      machine.ID,
		IdempotencyKey: "idem-machine-binding-conflict-grant",
	})
	require.NoError(t, err, "grant machine")
	agentID := mustCreateAgent(t, ctx, store)
	bindingTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin binding transaction")
	defer func() { _ = bindingTx.Rollback(ctx) }()
	qtx := dbsqlc.New(bindingTx)
	literal := "binding"
	sources := []executionstore.IntegrationLaunchMachineSource{{
		Index:    0,
		Contract: agentconfig.RuntimeMachine{MachineID: machine.ID, EnvOverlay: map[string]*string{"TOKEN": &literal}},
	}}
	require.NoError(t, store.Execution().IntegrationResolveLaunchMachineSourcesTx(ctx, bindingTx, qtx, testOrgID,
		testProjectID, sources), "resolve binding environment")
	envOverlay, secretEnvOverlay, err := executionstore.MachineEnvironmentOverlayToColumns(
		sources[0].BindingConfig.EnvironmentOverlay,
	)
	require.NoError(t, err, "prepare binding environment")
	_, err = executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		qtx,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               agentID,
			ProjectMachineGrantID: sources[0].GrantID,
			BindingKind:           executionstore.MachineBindingKindExplicit,
			EnvOverlay:            envOverlay,
			SecretEnvOverlay:      secretEnvOverlay,
		},
	)
	require.NoError(t, err, "bind machine")
	secretEnv := json.RawMessage(`{"TOKEN":"` + secretID.String() + `"}`)
	updateDone := make(chan error, 1)
	go func() {
		_, updateErr := store.Execution().UpdateMachine(ctx, executionstore.UpdateMachineInput{
			OrgID:     testOrgID,
			MachineID: machine.ID,
			SecretEnv: &secretEnv,
		})
		updateDone <- updateErr
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockMachineExecutionDefaults", 1)
	select {
	case updateErr := <-updateDone:
		t.Fatalf("machine update completed before binding commit: %v", updateErr)
	default:
	}
	require.NoError(t, bindingTx.Commit(ctx), "commit binding")
	select {
	case updateErr := <-updateDone:
		require.Error(t, updateErr, "conflicting baseline update error")
		require.Contains(t, updateErr.Error(), "env and secret_env cannot both set key", "conflicting baseline update error")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for machine update after binding commit")
	}
	unchanged, err := store.Execution().GetMachine(ctx, testOrgID, machine.ID)
	require.NoError(t, err, "load machine after rejected update")
	require.True(t, sameJSON(unchanged.SecretEnv, json.RawMessage(`{}`)),
		"rejected baseline update persisted secret_env %s", unchanged.SecretEnv)
}

func TestReleasedAgentMachineBindingRejectsReplay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	now := time.Date(2026, 5, 18, 12, 47, 0, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "agent-machine-binding-released-replay@example.com",
		DisplayName: "Agent Machine Binding Released Replay Tester",
	})
	require.NoError(t, err, "create user")
	agentID := mustCreateAgent(t, ctx, store)
	machine := createContextMachine(t, ctx, store, testID("agent_machine_binding_released_replay"), user.ID, now)
	binding, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               agentID,
			ProjectMachineGrantID: machine.GrantID,
			BindingKind:           "explicit",
			Description:           "primary",
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err, "bind machine")
	_, err = store.Execution().DeleteMachine(ctx,
		executionstore.DeleteMachineInput{OrgID: testOrgID, MachineID: machine.Machine.ID})
	require.NoError(t, err, "delete machine")
	deleted, err := store.Execution().GetMachine(ctx, testOrgID, machine.Machine.ID)
	require.NoError(t, err, "get deleted machine")
	require.NotNil(t, deleted.DeletedAt, "deleted machine has no deleted_at: %+v", deleted)
	deletedAt := *deleted.DeletedAt
	released := getAgentMachineBindingForTest(t, ctx, store, testProjectID, agentID, binding.ID)
	require.Equal(t, executionstore.AgentMachineBindingState("released"), released.State,
		"released binding state/updated_at /%s, want released no earlier than %s", released.UpdatedAt, deletedAt)
	require.False(t, released.UpdatedAt.Before(deletedAt),
		"released binding state/updated_at /%s, want released no earlier than %s", released.UpdatedAt, deletedAt)
	releasedAt := released.UpdatedAt
	_, err = executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               agentID,
			ProjectMachineGrantID: machine.GrantID,
			BindingKind:           "explicit",
			Description:           "primary",
			Cwd:                   "/work",
		},
	)
	require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict, "released binding replay error")
	afterReplay := getAgentMachineBindingForTest(t, ctx, store, testProjectID, agentID, binding.ID)
	require.Equal(t, executionstore.AgentMachineBindingState("released"), afterReplay.State,
		"binding after replay state/updated_at /%s, want released/%s", afterReplay.UpdatedAt, releasedAt)
	require.True(t, afterReplay.UpdatedAt.Equal(releasedAt), "binding after replay state/updated_at /%s, want released/%s",
		afterReplay.UpdatedAt, releasedAt)
}

func TestCreateProjectMachineGrantMissingMachineReturnsNotFound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)

	_, _, err := store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachineID:      testID("missing_project_machine_grant_machine"),
		IdempotencyKey: "idem-missing-project-machine-grant-machine",
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "create project machine grant error = %v, want ErrNotFound", err)
}

func TestCreateProjectMachineGrantDoesNotMutateExistingBindings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	now := time.Date(2026, 5, 18, 12, 48, 0, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "agent-machine-binding-retarget-scope@example.com",
		DisplayName: "Agent Machine Binding Retarget Scope Tester",
	})
	require.NoError(t, err, "create user")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: user.ID, Role: "owner"})
	require.NoError(t, err, "add org membership")
	otherProject, err := store.Identity().CreateProjectForPrincipal(ctx, identitystore.CreateProjectForPrincipalInput{
		OrgID:          testOrgID,
		Creator:        userPrincipal(user.ID),
		Name:           "Retarget Scope Project",
		IdempotencyKey: "idem-retarget-scope-project",
	})
	require.NoError(t, err, "create other project")
	agentID := mustCreateAgent(t, ctx, store)
	otherConfigID := mustCreateAgentConfig(t, ctx, store, otherProject.ID)
	otherAgent, err := store.Execution().CreateAgentFixture(ctx,
		executionstore.AgentFixtureInput{ProjectID: otherProject.ID, CurrentConfigID: otherConfigID})
	require.NoError(t, err, "create other project agent")
	machine := createContextMachine(t, ctx, store, testID("agent_machine_binding_retarget_scope"), user.ID, now)
	otherGrant, _, err := store.Execution().CreateProjectMachineGrant(
		ctx,
		executionstore.CreateProjectMachineGrantInput{
			OrgID:          testOrgID,
			ProjectID:      otherProject.ID,
			MachineID:      machine.Machine.ID,
			IdempotencyKey: "idem-retarget-scope-other-grant",
		},
	)
	require.NoError(t, err, "create other project grant")
	binding, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               agentID,
			ProjectMachineGrantID: machine.GrantID,
			BindingKind:           "explicit",
			Description:           "primary",
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err, "bind machine")
	otherBinding, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             otherProject.ID,
			AgentID:               otherAgent.ID,
			ProjectMachineGrantID: otherGrant.ID,
			BindingKind:           "explicit",
			Description:           "other",
			Cwd:                   "/other",
		},
	)
	require.NoError(t, err, "bind other project machine")
	_, err = store.Execution().DeleteProjectMachineGrant(ctx, testOrgID, testProjectID, machine.GrantID)
	require.NoError(t, err, "revoke default project grant")
	replacement, _, err := store.Execution().CreateProjectMachineGrant(
		ctx,
		executionstore.CreateProjectMachineGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachineID:      machine.Machine.ID,
			IdempotencyKey: "idem-retarget-scope-replacement",
		},
	)
	require.NoError(t, err, "create replacement grant")
	require.NotEqual(t, machine.GrantID, replacement.ID, "replacement grant reused original grant id")
	afterReplacement := getAgentMachineBindingForTest(t, ctx, store, testProjectID, agentID, binding.ID)
	if afterReplacement.State != "attached" ||
		afterReplacement.MachineID != machine.Machine.ID ||
		!afterReplacement.UpdatedAt.Equal(binding.UpdatedAt) {
		t.Fatalf("binding after replacement grant = %+v, want unchanged binding %+v", afterReplacement, binding)
	}
	otherAfterReplacement := getAgentMachineBindingForTest(t, ctx, store, otherProject.ID, otherAgent.ID,
		otherBinding.ID)
	require.Equal(t, executionstore.AgentMachineBindingState("attached"), otherAfterReplacement.State,
		"other project binding after replacement grant = state updated_at %s updated_at %s", otherAfterReplacement.UpdatedAt,
		otherBinding.UpdatedAt)
	require.Equal(t, machine.Machine.ID, otherAfterReplacement.MachineID,
		"other project binding after replacement grant = state updated_at %s updated_at %s", otherAfterReplacement.UpdatedAt,
		otherBinding.UpdatedAt)
	require.True(t, otherAfterReplacement.UpdatedAt.Equal(otherBinding.UpdatedAt),
		"other project binding after replacement grant = state updated_at %s updated_at %s", otherAfterReplacement.UpdatedAt,
		otherBinding.UpdatedAt)
}

type contextMachine struct {
	Machine executionstore.MachineRecord
	GrantID uuid.UUID
}

func createContextMachine(
	t *testing.T,
	ctx context.Context,
	store *Store,
	id uuid.UUID,
	userID uuid.UUID,
	now time.Time,
) contextMachine {
	t.Helper()
	machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    id.String(),
		IdempotencyKey: "idem-" + id.String(),
	})
	require.NoError(t, err, "create machine %s", id)
	grantID := testID("project_machine_grant_" + id.String())
	grant, _, err := store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachineID:      machine.ID,
		IdempotencyKey: "idem-" + grantID.String(),
	})
	require.NoError(t, err, "grant machine %s", id)
	return contextMachine{Machine: machine, GrantID: grant.ID}
}
