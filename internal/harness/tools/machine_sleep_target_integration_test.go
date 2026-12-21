//go:build integration

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/skills"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/skillstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationblob"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func TestRunCommandCommitsBeforeWakingAsleepMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := integrationdb.OpenMigratedPool(t, ctx, "../../../migrations")
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(integrationToolKeyWrapper(t)))
	now := time.Date(2026, 6, 6, 9, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(
		ctx,
		`INSERT INTO orgs(id, name, idempotency_key, created_at, updated_at) VALUES ($1, 'Tools Test Org', 'tools-sleep-org', $2, $2)`,
		toolsTestOrgID,
		now,
	); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	if _, err := pool.Exec(
		ctx,
		`INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at) VALUES ($1, $2, 'Tools Test Project', 'tools-sleep-project', $3, $3)`,
		toolsTestProjectID,
		toolsTestOrgID,
		now,
	); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	user, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{Email: "tools-sleep@example.com", DisplayName: "Tools Sleep"})
	require.NoError(t, err, "create user")
	ensureToolsProjectOperator(t, ctx, store, user.ID, now)

	binding := createExecutableBinding(t, ctx, store, user.ID, "asleep", now.Add(time.Second))
	launch := createToolsRuntimeAgentWithMachineSources(t, ctx, store, user.ID, "tools-sleep",
		[]toolsAgentMachineSource{{MachineName: binding.DisplayName, Cwd: "/asleep"}})
	require.Len(t, launch.MachineBindings, 1, "machine bindings")
	agent := launch.Agent
	agentBinding := launch.MachineBindings[0]

	_, err = pool.Exec(ctx,
		`UPDATE machines SET sandbox_url = 'https://tools-sleep.test/' WHERE org_id = $1 AND id = $2`, toolsTestOrgID,
		binding.MachineID)
	require.NoError(t, err, "set machine sandbox url")
	var tokenID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT id FROM machine_daemon_tokens WHERE org_id = $1 AND machine_id = $2 AND revoked_at IS NULL LIMIT 1`,
		toolsTestOrgID, binding.MachineID).Scan(&tokenID), "load daemon token")
	_, err = store.Execution().SleepDaemonRuntime(ctx, executionstore.DaemonRuntimeAuthority{
		OrgID:           toolsTestOrgID,
		MachineID:       binding.MachineID,
		DaemonRuntimeID: binding.RuntimeID,
		DaemonTokenID:   tokenID,
	})
	require.NoError(t, err, "sleep daemon runtime")

	executor := Executor{Store: store}
	turn := Turn{ProjectID: toolsTestProjectID, AgentID: agent.ID}
	resolved, err := executor.ResolveMachineExecutionTarget(ctx, turn, agentBinding.MachineID)
	require.NoError(t, err, "resolve asleep machine execution target")
	require.Equal(t, agentBinding.ID, resolved.ID, "resolved binding = %+v", resolved)
	require.Equal(t, binding.MachineID, resolved.MachineID, "resolved binding = %+v", resolved)

	input := json.RawMessage(
		`{"command":"pwd","machine_id":"` + machinePublicIDForTest(t, agentBinding.MachineID) + `","wait_ms":750}`,
	)
	toolCallID, lock, admitted, modelContext := createMachineToolCallForDirectStoreTest(t, ctx, store, launch.Agent.ID,
		user.ID, launch.AgentConfig.ID, "wake-run", "run_command", input, now.Add(5*time.Second))
	wakeCalls := make(chan uuid.UUID, 1)
	manager := testPoolMachineManager{wake: func(
		ctx context.Context,
		orgID, machineID uuid.UUID,
	) (bool, error) {
		process, found, err := store.Execution().GetProcessByToolCall(ctx, toolsTestProjectID, launch.Agent.ID,
			toolCallID)
		if err != nil {
			return false, err
		}
		if !found || process.State != executionstore.ProcessStateQueued || process.InitialWaitMS != 750 {
			return false, storeerr.ErrNotFound
		}
		if orgID != toolsTestOrgID || machineID != binding.MachineID {
			return false, storeerr.ErrNotFound
		}
		wakeCalls <- machineID
		return true, nil
	}}
	call := model.ToolCall{ID: "call_wake-run", Name: "run_command", Input: input}
	result, err := (Executor{
		Store:              store,
		MachinePoolManager: manager,
		BackgroundRunner:   immediateIntegrationBackgroundRunner(ctx),
	}).Dispatch(
		ctx,
		Turn{
			ProjectID:          toolsTestProjectID,
			AgentID:            launch.Agent.ID,
			SourceEventID:      admitted.Events[0].ID,
			RuntimeLockID:      lock.ID,
			ModelCallContextID: modelContext.ID,
			Tools: map[string]ToolSpec{
				"run_command": {Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)},
			},
		},
		call,
	)
	require.NoError(t, err, "dispatch run_command")
	require.Equal(t, DispatchDeferred, result.Disposition, "run_command disposition content=%s", result.ContentParts)
	select {
	case machineID := <-wakeCalls:
		require.Equal(t, binding.MachineID, machineID, "wake machine")
	default:
		t.Fatal("wake manager was not called")
	}
	var toolState string
	var runtimeReleased bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT state, runtime_lock_id IS NULL FROM tool_calls WHERE id = $1`,
		toolCallID).Scan(&toolState, &runtimeReleased), "load tool call")
	require.Equal(t, "waiting", toolState, "tool state")
	require.True(t, runtimeReleased, "tool state")

	wakeCtx, cancelWake := context.WithCancel(ctx)
	manager.wake = func(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
		cancelWake()
		return false, errors.New("wake failed")
	}
	cleanupErr := wakeProcessTool(wakeCtx, backgroundToolContext{
		Executor:   Executor{Store: store, MachinePoolManager: manager},
		Turn:       turn,
		ToolCallID: toolCallID,
	})
	require.ErrorIs(t, cleanupErr, context.Canceled, "cleanup error = %v, want context canceled", cleanupErr)
	manager.wake = func(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
		return false, nil
	}
	cleanupErr = wakeProcessTool(ctx, backgroundToolContext{
		Executor:   Executor{Store: store, MachinePoolManager: manager},
		Turn:       turn,
		ToolCallID: toolCallID,
	})
	require.ErrorIs(t, cleanupErr, storeerr.ErrMachineNotReachable, "cleanup error = %v, want machine not reachable",
		cleanupErr)
}

func TestSkillToolBroadcastsExecutableBindingsAndReportsOutcomes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := integrationdb.OpenMigratedPool(t, ctx, "../../../migrations")
	store := storage.NewStore(pool, storage.WithBlobStore(integrationblob.MustOpen(t, ctx)),
		storage.WithSecretKeyWrapper(integrationToolKeyWrapper(t)))
	now := time.Date(2026, 6, 6, 10, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(
		ctx,
		`INSERT INTO orgs(id, name, idempotency_key, created_at, updated_at) VALUES ($1, 'Tools Test Org', 'tools-skill-wake-org', $2, $2)`,
		toolsTestOrgID,
		now,
	); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	if _, err := pool.Exec(
		ctx,
		`INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at) VALUES ($1, $2, 'Tools Test Project', 'tools-skill-wake-project', $3, $3)`,
		toolsTestProjectID,
		toolsTestOrgID,
		now,
	); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	user, err := storagetest.CreateVerifiedUser(ctx, pool, storagetest.CreateVerifiedUserInput{
		Email:       "tools-skill-wake@example.com",
		DisplayName: "Tools Skill Wake",
	})
	require.NoError(t, err, "create user")
	ensureToolsProjectOperator(t, ctx, store, user.ID, now)

	first := createExecutableBinding(t, ctx, store, user.ID, "skill-wake-first", now.Add(time.Second))
	second := createExecutableBinding(t, ctx, store, user.ID, "skill-wake-second", now.Add(2*time.Second))
	skill, err := store.Skills().CreateSkillRevision(ctx, skillstore.CreateSkillInput{
		OrgID:          toolsTestOrgID,
		OwnerKind:      skillstore.SkillOwnerProject,
		OwnerProjectID: toolsTestProjectID,
		Name:           "wake-skill",
		Description:    "wake skill",
		SkillMd:        "# Wake skill\nUse the installed files.",
		ArchiveBytes:   []byte("wake skill archive"),
		Actor:          toolsTestUserPrincipal(user.ID),
	})
	require.NoError(t, err, "create skill")
	skillPublicID, err := publicid.Encode(publicid.KindSkill, skill.ID)
	require.NoError(t, err, "encode skill id")
	launch := createToolsRuntimeAgentWithMachineSourcesAndSkills(
		t,
		ctx,
		store,
		user.ID,
		"tools-skill-wake",
		[]toolsAgentMachineSource{
			{MachineName: first.DisplayName, Cwd: "/first"},
			{MachineName: second.DisplayName, Cwd: "/second"},
		},
		[]string{skillPublicID},
	)
	_, _, _, modelContext := createMachineToolCallForDirectStoreTest(t, ctx, store, launch.Agent.ID, user.ID,
		launch.AgentConfig.ID, "skill-wake", "skill", json.RawMessage(`{"name":"wake-skill"}`), now.Add(5*time.Second))

	broadcastCalls := 0
	broadcaster := skillBroadcasterFunc(func(
		_ context.Context,
		_, _, _ string,
		targets []skills.BroadcastTarget,
		_ time.Duration,
	) ([]skills.BroadcastOutcome, error) {
		broadcastCalls++
		require.Len(t, targets, 2, "broadcast targets")
		require.Equal(t, toolsTestOrgID, targets[0].OrgID, "broadcast targets")
		require.Equal(t, first.MachineID, targets[0].MachineID, "broadcast targets")
		require.Equal(t, toolsTestOrgID, targets[1].OrgID, "broadcast targets")
		require.Equal(t, second.MachineID, targets[1].MachineID, "broadcast targets")
		return []skills.BroadcastOutcome{
			{Target: targets[0], State: skills.BroadcastStateReady},
			{Target: targets[1], State: skills.BroadcastStateOffline, Error: "wake failed"},
		}, nil
	})
	call := asyncToolContext{
		Executor: Executor{Store: store, SkillBroadcaster: broadcaster},
		Turn: Turn{
			ProjectID:          toolsTestProjectID,
			AgentID:            launch.Agent.ID,
			ModelCallContextID: modelContext.ID,
		},
		Call: model.ToolCall{Name: "skill", Input: json.RawMessage(`{"name":"wake-skill"}`)},
	}
	result, err := runSkillTool(ctx, call)
	require.NoError(t, err, "run skill tool")
	completed, ok := result.(completeAsync)
	require.True(t, ok, "skill result = %T, want completeAsync", result)
	require.Equal(t, 1, broadcastCalls, "broadcast calls")
	content := asyncCompletionContent(t, completed)
	for _, want := range []string{"Installed on:", "Skill install failed"} {
		require.Contains(t, string(content), want, "skill result missing %q: %s", want, content)
	}
}

func TestMachineExecutableAcceptsOnlineAndAsleep(t *testing.T) {
	record := executionstore.PoolMachineRecord{}
	record.Binding.State = "attached"
	record.Machine.LifecycleState = "active"
	for state, want := range map[string]bool{"online": true, "asleep": true, "offline": false} {
		record.Machine.ConnectionState = executionstore.MachineConnectionState(state)
		if machineExecutable(record) != want {
			t.Fatalf("machineExecutable(%s) = %v, want %v", state, !want, want)
		}
	}
}

type skillBroadcasterFunc func(
	context.Context,
	string,
	string,
	string,
	[]skills.BroadcastTarget,
	time.Duration,
) ([]skills.BroadcastOutcome, error)

func (f skillBroadcasterFunc) BroadcastAndAwait(
	ctx context.Context,
	skillPublicID string,
	revisionPublicID string,
	archiveDigest string,
	targets []skills.BroadcastTarget,
	timeout time.Duration,
) ([]skills.BroadcastOutcome, error) {
	return f(ctx, skillPublicID, revisionPublicID, archiveDigest, targets, timeout)
}
