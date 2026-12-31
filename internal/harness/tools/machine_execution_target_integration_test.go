//go:build integration

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/machinepool"
	"github.com/omnara-ai/omnara/internal/machinepool/provideroptions"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/patch"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

var (
	toolsTestOrgID     = toolsTestID("org")
	toolsTestProjectID = toolsTestID("project")
	toolsTestWorkerID  = toolsTestID("worker_process_instance")
)

func toolsTestClaimInput() executionstore.ClaimNextAgentWorkInput {
	return executionstore.ClaimNextAgentWorkInput{
		WorkerProcessID: toolsTestWorkerID,
		LeaseDuration:   executionpolicy.DefaultLeaseDuration,
	}
}

func toolsTestID(seed string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("omnara-tools-integration:"+seed))
}

type toolsTestMachinePoolProviders struct{}

func (toolsTestMachinePoolProviders) ResolveMachineProviderOptions(
	_ string,
	defaultOptions map[string]json.RawMessage,
	projectOptions map[string]json.RawMessage,
	agentOptions map[string]json.RawMessage,
) (map[string]json.RawMessage, error) {
	return provideroptions.Merge(defaultOptions, projectOptions, agentOptions), nil
}

func (toolsTestMachinePoolProviders) ValidatePool(
	_ string,
	_ executionstore.MachinePoolProviderPolicy,
) error {
	return nil
}

func (providers toolsTestMachinePoolProviders) BuildMachineProvisioningIntent(
	provider string,
	policy executionstore.MachinePoolProviderPolicy,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (executionstore.MachineProvisioningConfig, error) {
	if err := providers.ValidatePool(provider, policy); err != nil {
		return executionstore.MachineProvisioningConfig{}, err
	}
	return machineProvisioning, nil
}

func TestResolveMachineExecutionTargetUsesMachineIDSelection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := integrationdb.OpenMigratedPool(t, ctx, "../../../migrations")
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(integrationToolKeyWrapper(t)),
		storage.WithMachinePoolProviders(toolsTestMachinePoolProviders{}))
	now := time.Date(2026, 6, 5, 9, 0, 0, 0, time.UTC)
	user, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{Email: "tools-target@example.com", DisplayName: "Tools Target"})
	require.NoError(t, err, "create user")
	if _, err := pool.Exec(
		ctx,
		`INSERT INTO orgs(id, name, idempotency_key, created_at, updated_at) VALUES ($1, 'Tools Test Org', 'tools-test-org', $2, $2)`,
		toolsTestOrgID,
		now,
	); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	if _, err := pool.Exec(
		ctx,
		`INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at) VALUES ($1, $2, 'Tools Test Project', 'tools-test-project', $3, $3)`,
		toolsTestProjectID,
		toolsTestOrgID,
		now,
	); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	ensureToolsProjectOperator(t, ctx, store, user.ID, now)

	firstBinding := createExecutableBinding(t, ctx, store, user.ID, "first", now.Add(time.Second))
	secondBinding := createExecutableBinding(t, ctx, store, user.ID, "second", now.Add(2*time.Second))
	launch := createToolsRuntimeAgentWithMachineSources(
		t,
		ctx,
		store,
		user.ID,
		"tools-target",
		[]toolsAgentMachineSource{
			{MachineName: firstBinding.DisplayName, Cwd: "/first"},
			{MachineName: secondBinding.DisplayName, Cwd: "/second"},
		},
	)
	require.Len(t, launch.MachineBindings, 2, "machine bindings")
	agent := launch.Agent
	firstAgentBinding := launch.MachineBindings[0]
	secondAgentBinding := launch.MachineBindings[1]

	executor := Executor{Store: store}
	turn := Turn{ProjectID: toolsTestProjectID, AgentID: agent.ID}
	_, err = executor.ResolveMachineExecutionTarget(ctx, turn, uuid.Nil)
	require.ErrorIs(t, err, ErrMachineSelectionRequired, "omitted selector with multiple bindings error")
	binding, err := executor.ResolveMachineExecutionTarget(ctx, turn, firstAgentBinding.MachineID)
	require.NoError(t, err, "resolve explicit first binding")
	require.Equal(t, firstAgentBinding.ID, binding.ID, "resolved wrong explicit binding: %+v", binding)
	require.Equal(t, "/first", binding.Cwd, "resolved wrong explicit binding: %+v", binding)
	_, err = executor.ResolveMachineExecutionTarget(ctx, turn, integrationToolTestID("missing"))
	require.ErrorIs(t, err, ErrMachineIDUnavailable, "unavailable selector error")
	singleLaunch := createToolsRuntimeAgentWithMachineSources(t, ctx, store, user.ID, "tools-target-single",
		[]toolsAgentMachineSource{{MachineName: firstBinding.DisplayName, Cwd: "/only"}})
	require.Len(t, singleLaunch.MachineBindings, 1, "single machine bindings")
	singleAgent := singleLaunch.Agent
	singleBinding := singleLaunch.MachineBindings[0]
	binding, err = executor.ResolveMachineExecutionTarget(ctx,
		Turn{ProjectID: toolsTestProjectID, AgentID: singleAgent.ID}, uuid.Nil)
	require.NoError(t, err, "resolve omitted single binding")
	require.Equal(t, singleBinding.ID, binding.ID, "resolved wrong single binding: %+v", binding)
	require.NotEqual(t, uuid.Nil, binding.MachineID, "resolved wrong single binding: %+v", binding)
	_ = secondAgentBinding
}

func TestMachineObservationToolsIncludeAttachedBYOMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newMachineDispatchFixture(t, ctx, "observe-byo")
	byo := createExecutableBinding(t, ctx, fixture.Store, fixture.UserID, "observe-byo", fixture.Now.Add(5*time.Second))
	sourceYAML := `instruction: Test BYO machine observation.
model:
  provider_config: openai-prod
  name: tools-test
machine_sources:
  - machine_name: ` + byo.DisplayName + `
    cwd: /checkout
    description: local checkout
  - machine_pool_name: ` + fixture.MachinePool.Name + `
    max_machines: 1
    initial_num_machines: 0
tools:
  create_machine: {}
  list_machines: {}
  inspect_machine: {}
`
	compiled := compileToolsAgentYAMLResolved(t, ctx, fixture.Store, fixture.UserID, sourceYAML)
	config, err := fixture.Store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               toolsTestProjectID,
		Source:                  sourceYAML,
		SourceFormat:            "yaml",
		ConfiguredModelID:       parseConfiguredModelID(t, compiled),
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.NoError(t, err, "create BYO observation config")
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      toolsTestProjectID,
		AgentConfigID:  config.ID,
		LaunchedBy:     toolsTestUserPrincipal(fixture.UserID),
		IdempotencyKey: "tools-machine-observation-launch-observe-byo",
	})
	require.NoError(t, err, "launch BYO observation agent")
	require.Len(t, launch.MachineBindings, 1, "BYO observation launch bindings")
	require.Equal(t, byo.MachineID, launch.MachineBindings[0].MachineID, "BYO observation launch bindings")
	require.Equal(t, executionstore.MachineBindingKindExplicit, launch.MachineBindings[0].BindingKind,
		"BYO observation launch bindings")
	machineID := machinePublicIDForTest(t, launch.MachineBindings[0].MachineID)

	listCall := model.ToolCall{ID: "call_observe-byo-list", Name: "list_machines", Input: json.RawMessage(`{}`)}
	continuationListCall := model.ToolCall{
		ID: "call_observe-byo-list-next", Name: "list_machines",
		Input: json.RawMessage(`{"offset":2}`), // one pool plus one machine
	}
	inspectCall := model.ToolCall{ID: "call_observe-byo-inspect", Name: "inspect_machine", Input: json.RawMessage(`{}`)}
	mixedInspectCall := model.ToolCall{
		ID:    "call_observe-byo-mixed-inspect",
		Name:  "inspect_machine",
		Input: json.RawMessage(`{}`),
	}
	createPoolCall := model.ToolCall{ID: "call_observe-byo-create-pool", Name: "create_machine", Input: json.RawMessage(`{}`)}
	alwaysAllowMixedInspectCall := model.ToolCall{
		ID:    "call_observe-byo-always-allow-mixed-inspect",
		Name:  "inspect_machine",
		Input: json.RawMessage(`{}`),
	}
	staleInspectCall := model.ToolCall{
		ID:    "call_observe-byo-stale-inspect",
		Name:  "inspect_machine",
		Input: json.RawMessage(`{"machine_id":"mch_aaaaaaaaaaaaaaaaaaaaaaaaae"}`),
	}
	toolCalls, lock, admitted, contextRecord := recordMachineToolCallsForDirectStoreTest(
		t,
		ctx,
		fixture.Store,
		launch.Agent.ID,
		fixture.UserID,
		config.ID,
		"observe-byo",
		[]model.ToolCall{
			listCall,
			inspectCall,
			mixedInspectCall,
			createPoolCall,
			alwaysAllowMixedInspectCall,
			staleInspectCall,
			continuationListCall,
		},
		fixture.Now.Add(7*time.Second),
	)
	for _, index := range []int{0, 3, 4, 5, 6} {
		if _, err := fixture.Store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
			ProjectID:     toolsTestProjectID,
			AgentID:       launch.Agent.ID,
			ID:            toolCalls[index].ID,
			RuntimeLockID: lock.ID,
		}); err != nil {
			t.Fatalf("allow %s: %v", toolCalls[index].ProviderCallID, err)
		}
	}
	turn := Turn{
		ProjectID:          toolsTestProjectID,
		AgentID:            launch.Agent.ID,
		SourceEventID:      admitted.Events[0].ID,
		RuntimeLockID:      lock.ID,
		ModelCallContextID: contextRecord.ID,
		Tools: map[string]ToolSpec{
			"list_machines":   {Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)},
			"inspect_machine": {Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)},
		},
	}
	executor := Executor{Store: fixture.Store}
	require.NoError(t, executor.PrepareToolCallPermission(ctx, turn, inspectCall), "prepare inspect_machine permission")

	listResult, err := executor.Dispatch(ctx, turn, listCall)
	require.NoError(t, err, "dispatch list_machines")
	listBody := toolResultMapFromTestParts(t, listResult.ContentParts)
	machines, ok := listBody["machines"].([]any)
	require.True(t, ok, "list_machines result = %+v, want one machine", listBody)
	require.Len(t, machines, 1, "list_machines result = %+v, want one machine", listBody)
	if pools, ok := listBody["machine_pools"].([]any); !ok || len(pools) != 1 ||
		listBody["has_more"] != false || listBody["next_offset"] != nil {
		t.Fatalf("list_machines result = %+v, want one pool and no more pages", listBody)
	}
	listed, ok := machines[0].(map[string]any)
	if !ok {
		t.Fatalf("list_machines entry = %+v", machines[0])
	}
	assertBYOMachineObservationResult(t, listed, machineID, byo.DisplayName)

	continued, err := executor.Dispatch(ctx, turn, continuationListCall)
	require.NoError(t, err, "dispatch list continuation")
	continuedBody := toolResultMapFromTestParts(t, continued.ContentParts)
	remaining, ok := continuedBody["machines"].([]any)
	remainingPools, poolsOK := continuedBody["machine_pools"].([]any)
	if !ok || len(remaining) != 0 || !poolsOK || len(remainingPools) != 0 ||
		continuedBody["has_more"] != false || continuedBody["next_offset"] != nil {
		t.Fatalf("unexpected final machine page: %+v", continuedBody)
	}

	interaction, found, err := fixture.Store.Execution().GetAgentInteractionByToolCallKind(ctx, toolsTestProjectID,
		launch.Agent.ID, toolCalls[1].ID, "permission")
	require.NoError(t, err, "load inspect_machine permission")
	require.True(t, found, "inspect_machine permission interaction not found")
	approveToolPermissionForTest(t, ctx, fixture.Store.Execution(), interaction, fixture.UserID)
	inspectResult, err := executor.Dispatch(ctx, turn, inspectCall)
	require.NoError(t, err, "dispatch inspect_machine")
	inspected := toolResultMapFromTestParts(t, inspectResult.ContentParts)
	assertBYOMachineObservationResult(t, inspected, machineID, byo.DisplayName)

	_, err = storagetest.ExecuteToolCallCommand[executionstore.CreatePoolMachineResult](
		ctx,
		fixture.Store.Execution(),
		executionstore.ExecuteToolCallInput{
			ProjectID:     toolsTestProjectID,
			AgentID:       launch.Agent.ID,
			ToolCallID:    toolCalls[3].ID,
			RuntimeLockID: lock.ID,
		},
		executionstore.CreatePoolMachineForToolCall(
			executionstore.CreatePoolMachineInput{MachinePoolID: fixture.MachinePool.ID},
			func(executionstore.CreatePoolMachineResult) (executionstore.ToolCallCompletionInput, error) {
				return executionstore.ToolCallCompletionInput{
					Outcome:            executionstore.ToolResultOutcomeSucceeded,
					ResultContentParts: json.RawMessage(`[{"type":"text","text":"accepted"}]`),
				}, nil
			},
		),
	)
	require.NoError(t, err, "create pool machine for mixed observation")
	require.NoError(t, executor.PrepareToolCallPermission(ctx, turn, mixedInspectCall),
		"prepare mixed-source inspect_machine permission")
	mixedResult, err := executor.Dispatch(ctx, turn, mixedInspectCall)
	require.NoError(t, err, "dispatch mixed-source inspect_machine")
	mixedBody := toolResultMapFromTestParts(t, mixedResult.ContentParts)
	if mixedBody["error_code"] != ErrMachineSelectionRequired.Error() ||
		mixedBody["error"] != "machine_id is required when multiple machines are available" ||
		mixedBody["next_action"] != toolcatalog.ToolNameListMachines {
		t.Fatalf("mixed-source inspect_machine result = %+v", mixedBody)
	}
	alwaysAllowTurn := turn
	alwaysAllowTurn.Tools = map[string]ToolSpec{
		"inspect_machine": {Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)},
	}

	alwaysAllowMixedResult, err := executor.Dispatch(ctx, alwaysAllowTurn, alwaysAllowMixedInspectCall)
	require.NoError(t, err, "dispatch always-allow mixed-source inspect_machine")
	alwaysAllowMixedBody := toolResultMapFromTestParts(t, alwaysAllowMixedResult.ContentParts)
	require.Equal(t, "", cmp.Diff(mixedBody, alwaysAllowMixedBody),
		"always-allow mixed-source inspect_machine result mismatch (-want +got)")
	staleResult, err := executor.Dispatch(ctx, alwaysAllowTurn, staleInspectCall)
	require.NoError(t, err, "dispatch stale inspect_machine")
	staleBody := toolResultMapFromTestParts(t, staleResult.ContentParts)
	if staleBody["error_code"] != ErrMachineIDUnavailable.Error() ||
		staleBody["error"] != "machine_id is unavailable; "+
			"it may be provisioning, offline, failed, deleted, or not attached to this agent" ||
		staleBody["next_action"] != toolcatalog.ToolNameListMachines {
		t.Fatalf("stale inspect_machine result = %+v", staleBody)
	}
}

func assertBYOMachineObservationResult(
	t *testing.T,
	result map[string]any,
	machineID, displayName string,
) {
	t.Helper()
	if result["machine_id"] != machineID || result["source_kind"] != "byo" ||
		result["binding_kind"] != "explicit" || result["binding_state"] != "attached" ||
		result["display_name"] != displayName || result["cwd"] != "/checkout" ||
		result["connection_state"] != "online" || result["executable"] != true {
		t.Fatalf("BYO machine observation = %+v", result)
	}
	_, found := result["machine_pool_name"]
	require.False(t, found, "BYO machine observation includes machine_pool_name: %+v", result)
}

func TestApprovedImplicitMachineTargetChangeFailsTerminally(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newMachineDispatchFixture(t, ctx, "approved-target-change")
	first := createExecutableBinding(t, ctx, fixture.Store, fixture.UserID, "approved-target-first",
		fixture.Now.Add(5*time.Second))
	second := createExecutableBinding(t, ctx, fixture.Store, fixture.UserID, "approved-target-second",
		fixture.Now.Add(6*time.Second))
	_, err := fixture.Pool.Exec(
		ctx,
		`INSERT INTO agent_machine_bindings(
		   org_id, project_id, agent_id, machine_id, binding_kind, state, created_at, updated_at
		 )
		 VALUES ($1, $2, $3, $4, 'explicit', 'attached', $5, $5)`,
		toolsTestOrgID,
		toolsTestProjectID,
		fixture.Launch.Agent.ID,
		first.MachineID,
		fixture.Now.Add(7*time.Second),
	)
	require.NoError(t, err, "attach first machine")

	toolCallID, lock, admitted, contextRecord := recordMachineToolCallForDirectStoreTest(t, ctx, fixture.Store,
		fixture.Launch.Agent.ID, fixture.UserID, fixture.Config.ID, "approved-machine-target-change", "run_command",
		json.RawMessage(`{"command":"pwd"}`), fixture.Now.Add(8*time.Second))
	call := model.ToolCall{
		ID:    "call_approved-machine-target-change",
		Name:  "run_command",
		Input: json.RawMessage(`{"command":"pwd"}`),
	}
	turn := Turn{
		ProjectID:          toolsTestProjectID,
		AgentID:            fixture.Launch.Agent.ID,
		SourceEventID:      admitted.Events[0].ID,
		RuntimeLockID:      lock.ID,
		ModelCallContextID: contextRecord.ID,
		Tools: map[string]ToolSpec{
			"run_command": {Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)},
		},
	}
	executor := Executor{Store: fixture.Store}
	require.NoError(t, executor.PrepareToolCallPermission(ctx, turn, call), "prepare run permission")
	interaction, found, err := fixture.Store.Execution().GetAgentInteractionByToolCallKind(ctx, toolsTestProjectID,
		fixture.Launch.Agent.ID, toolCallID, "permission")
	require.NoError(t, err, "list run permission")
	require.True(t, found, "run permission interaction not found")
	approveToolPermissionForTest(t, ctx, fixture.Store.Execution(), interaction, fixture.UserID)
	_, err = fixture.Pool.Exec(
		ctx,
		`UPDATE agent_machine_bindings
		 SET state = 'released', updated_at = $1
		 WHERE project_id = $2 AND agent_id = $3 AND machine_id = $4`,
		fixture.Now.Add(11*time.Second),
		toolsTestProjectID,
		fixture.Launch.Agent.ID,
		first.MachineID,
	)
	require.NoError(t, err, "release approved machine target")
	_, err = fixture.Pool.Exec(
		ctx,
		`INSERT INTO agent_machine_bindings(
		   org_id, project_id, agent_id, machine_id, binding_kind, state, created_at, updated_at
		 )
		 VALUES ($1, $2, $3, $4, 'explicit', 'attached', $5, $5)`,
		toolsTestOrgID,
		toolsTestProjectID,
		fixture.Launch.Agent.ID,
		second.MachineID,
		fixture.Now.Add(11*time.Second),
	)
	require.NoError(t, err, "attach replacement machine target")

	result, err := executor.Dispatch(ctx, turn, call)
	require.NoError(t, err, "dispatch after approved target change")
	var parts []struct {
		Value struct {
			ErrorCode string `json:"error_code"`
		} `json:"value"`
	}
	require.NoError(t, json.Unmarshal(result.ContentParts, &parts), "decode invalidated authorization result")
	require.Len(t, parts, 1, "invalidated authorization result = %s", result.ContentParts)
	require.Equal(t, ErrToolAuthorizationInvalidated.Error(), parts[0].Value.ErrorCode,
		"invalidated authorization result = %s", result.ContentParts)
	record, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Launch.Agent.ID, toolCallID)
	require.NoError(t, err, "load invalidated tool call")
	var retainedRuntimeOwnership bool
	require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT runtime_lock_id IS NOT NULL FROM tool_calls WHERE id = $1`,
		toolCallID).Scan(&retainedRuntimeOwnership), "load invalidated tool ownership")
	require.Equal(t, executionstore.ToolCallState("completed"), record.State, "invalidated tool call state")
	require.False(t, retainedRuntimeOwnership, "invalidated tool call state")
}

func TestProcessToolMachineSelectionFailureKeepsStructuredPayload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := integrationdb.OpenMigratedPool(t, ctx, "../../../migrations")
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(integrationToolKeyWrapper(t)),
		storage.WithMachinePoolProviders(toolsTestMachinePoolProviders{}))
	now := time.Date(2026, 6, 5, 9, 30, 0, 0, time.UTC)
	user, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{Email: "tools-selection@example.com", DisplayName: "Tools Selection"})
	require.NoError(t, err, "create user")
	if _, err := pool.Exec(
		ctx,
		`INSERT INTO orgs(id, name, idempotency_key, created_at, updated_at) VALUES ($1, 'Tools Test Org', 'tools-test-org-selection', $2, $2)`,
		toolsTestOrgID,
		now,
	); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	if _, err := pool.Exec(
		ctx,
		`INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at) VALUES ($1, $2, 'Tools Test Project', 'tools-test-project-selection', $3, $3)`,
		toolsTestProjectID,
		toolsTestOrgID,
		now,
	); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	ensureToolsProjectOperator(t, ctx, store, user.ID, now)
	firstBinding := createExecutableBinding(t, ctx, store, user.ID, "selection-first", now.Add(time.Second))
	secondBinding := createExecutableBinding(t, ctx, store, user.ID, "selection-second", now.Add(2*time.Second))
	launch := createToolsRuntimeAgentWithMachineSources(t, ctx, store, user.ID, "tools-selection",
		[]toolsAgentMachineSource{{MachineName: firstBinding.DisplayName}, {MachineName: secondBinding.DisplayName}})
	require.Len(t, launch.MachineBindings, 2, "machine bindings")
	agent := launch.Agent

	producer, err := executionstore.OmnaraActorParams(toolsTestOrgID, toolsTestUserPrincipal(user.ID))
	require.NoError(t, err, "omnara actor params")
	input, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      toolsTestProjectID,
		AgentID:        agent.ID,
		Actor:          producer,
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"run pwd"}]`),
		IdempotencyKey: "tools-selection-input",
	})
	require.NoError(t, err, "create agent input")
	claim, found, err := store.Execution().ClaimNextAgentWork(ctx, toolsTestClaimInput())
	require.NoError(t, err, "claim input work")
	require.True(t, found, "expected input admission")
	require.Equal(t, executionstore.AgentWorkModel, claim.Kind, "expected input admission")
	lock := claim.RuntimeLock
	admitted := claim.Model.AdmittedInputTurn
	snapshot, err := store.Execution().CaptureAgentConfigForEventWatermark(ctx, toolsTestProjectID, agent.ID,
		admitted.Events[0].Sequence)
	require.NoError(t, err, "capture config snapshot")
	modelCall := claimNormalModelCallForToolsTest(t, ctx, store, toolsTestProjectID, agent.ID, lock,
		[]uuid.UUID{input.ID}, snapshot.AgentConfig.ID, admitted.Events[0].Sequence, uuid.Nil)
	contextRecord := modelCall.Context
	call := model.ToolCall{ID: "call_selection", Name: "run_command", Input: json.RawMessage(`{"command":"pwd"}`)}
	providerResponse, err := model.NewResponseEnvelopeForStorage(
		"tools-test",
		modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantDefault,
		model.Response{
			ID:         "resp_tools_selection",
			StopReason: model.StopReasonToolUse,
			Content:    modeltest.ResponsePartsForToolCalls([]model.ToolCall{call}),
		},
	)
	require.NoError(t, err, "provider response")
	_, records, err := store.Execution().RecordToolCallSourceAndCompleteContext(
		ctx,
		executionstore.RecordToolCallSourceAndCompleteContextInput{
			ProjectID:          toolsTestProjectID,
			AgentID:            agent.ID,
			RuntimeLockID:      lock.ID,
			ModelCallContextID: contextRecord.ID,
			ProviderResponse:   providerResponse,
			ToolCallBindings: []executionstore.ToolCallBindingInput{
				{ProviderCallID: call.ID, Type: toolcatalog.ToolTypeBuiltIn},
			},
		},
	)
	require.NoError(t, err, "record tool call source")
	require.Equal(t, 1, len(records), "recorded tool calls")
	_, err = store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
		ProjectID:     toolsTestProjectID,
		AgentID:       agent.ID,
		ID:            records[0].ID,
		RuntimeLockID: lock.ID,
	})
	require.NoError(t, err, "mark permission allowed")
	result, err := (Executor{Store: store}).Dispatch(
		ctx,
		Turn{
			ProjectID:          toolsTestProjectID,
			AgentID:            agent.ID,
			SourceEventID:      admitted.Events[0].ID,
			RuntimeLockID:      lock.ID,
			ModelCallContextID: contextRecord.ID,
		},
		call,
	)
	require.NoError(t, err, "dispatch error")
	completed, err := store.Execution().GetToolCall(ctx, toolsTestProjectID, agent.ID, records[0].ID)
	require.NoError(t, err, "load completed tool call")
	if completed.State != executionstore.ToolCallStateCompleted ||
		completed.Outcome != executionstore.ToolResultOutcomeFailed {
		t.Fatalf("tool call = %+v, want failed completion", completed)
	}
	var resultContent any
	require.NoError(t, json.Unmarshal(result.ContentParts, &resultContent), "decode dispatch result parts raw=%s",
		result.ContentParts)
	var completedContent any
	require.NoError(t, json.Unmarshal(completed.ResultContentParts, &completedContent),
		"decode completed result parts raw=%s", completed.ResultContentParts)
	require.Equal(t, "", cmp.Diff(completedContent, resultContent),
		"dispatch and persisted result content mismatch (-want +got)")
	var parts []struct {
		Type  string          `json:"type"`
		Value json.RawMessage `json:"value"`
	}
	require.NoError(t, json.Unmarshal(result.ContentParts, &parts), "decode result content parts raw=%s",
		result.ContentParts)
	require.Len(t, parts, 1, "unexpected result content parts")
	require.Equal(t, "structured_data", parts[0].Type, "unexpected result content parts")
	var body map[string]any
	if unmarshalErr := json.Unmarshal(parts[0].Value, &body); unmarshalErr != nil {
		t.Fatalf("decode result content: %v; raw=%s", unmarshalErr, parts[0].Value)
	}
	if body["error_code"] != ErrMachineSelectionRequired.Error() ||
		body["error"] != "machine_id is required when multiple machines are available" ||
		body["next_action"] != toolcatalog.ToolNameListMachines {
		t.Fatalf("unexpected structured machine selection result: %+v", body)
	}
}

func TestCreateMachineRejectsInvalidOverridesBeforeApproval(t *testing.T) {
	ctx := context.Background()
	fixture := newMachineDispatchFixture(t, ctx, "create-approval-sizing")
	calls := []model.ToolCall{
		{ID: "cpu-too-large", Name: "create_machine", Input: json.RawMessage(`{"cpu":2}`)},
		{ID: "memory-too-large", Name: "create_machine", Input: json.RawMessage(`{"memory_mb":2048}`)},
		{ID: "valid-size", Name: "create_machine", Input: json.RawMessage(`{"cpu":1,"memory_mb":1024}`)},
	}
	toolCalls, lock, admitted, contextRecord := recordMachineToolCallsForDirectStoreTest(t, ctx, fixture.Store,
		fixture.Launch.Agent.ID, fixture.UserID, fixture.Config.ID, "create-approval-sizing", calls,
		fixture.Now.Add(5*time.Second))
	turn := Turn{
		ProjectID: toolsTestProjectID, AgentID: fixture.Launch.Agent.ID,
		SourceEventID: admitted.Events[0].ID, RuntimeLockID: lock.ID, ModelCallContextID: contextRecord.ID,
		Tools: map[string]ToolSpec{
			"create_machine": {Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)},
		},
	}
	executor := Executor{Store: fixture.Store}
	for i, call := range calls {
		t.Run(call.ID, func(t *testing.T) {
			require.NoError(t, executor.PrepareToolCallPermission(ctx, turn, call), "prepare create permission")
			interaction, found, err := fixture.Store.Execution().GetAgentInteractionByToolCallKind(ctx,
				toolsTestProjectID, fixture.Launch.Agent.ID, toolCalls[i].ID,
				executionstore.AgentInteractionKindPermission)
			valid := call.ID == "valid-size"
			require.NoError(t, err, "permission interaction")
			require.Equal(t, valid, found, "permission interaction")
			if valid {
				var request toolpermission.Request
				require.NoError(t, json.Unmarshal(interaction.Request, &request))
				require.JSONEq(t,
					`{"machine_pool_id":"`+poolPublicIDForTest(t, fixture.MachinePool.ID)+`","cpu":1,"memory_mb":1024}`,
					string(request.Authorization.Input))
			}
			record, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Launch.Agent.ID,
				toolCalls[i].ID)
			require.NoError(t, err)
			if valid {
				require.Equal(t, executionstore.ToolCallStateAwaitingPermission, record.State, "valid tool call state")
			} else if record.State != executionstore.ToolCallStateCompleted ||
				record.Outcome != executionstore.ToolResultOutcomeFailed {
				t.Fatalf("invalid tool call state=%s outcome=%s", record.State, record.Outcome)
			}
		})
	}
}

func TestCreateMachineCompletesWithDurableProvisioningIntent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newMachineDispatchFixture(t, ctx, "create-boundary")
	_, err := fixture.Store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
		OrgID: toolsTestOrgID, ID: fixture.MachinePool.ID,
		MaxMachineCPU:      patch.NullableInt{Set: true, Value: new(2)},
		MaxMachineMemoryMB: patch.NullableInt{Set: true, Value: new(2048)},
	})
	require.NoError(t, err)
	call := model.ToolCall{ID: "call_create-boundary", Name: "create_machine", Input: json.RawMessage(`{"cpu":2,"memory_mb":2048}`)}
	badCall := model.ToolCall{
		ID:    "call_create-boundary-invalid-pool",
		Name:  "create_machine",
		Input: json.RawMessage(`{"machine_pool_id":"mpo_aaaaaaaaaaaaaaaaaaaaaaaaae"}`),
	}
	toolCalls, lock, admitted, contextRecord := createMachineToolCallsForDirectStoreTest(t, ctx, fixture.Store,
		fixture.Launch.Agent.ID, fixture.UserID, fixture.Config.ID, "create-boundary", []model.ToolCall{call, badCall},
		fixture.Now.Add(5*time.Second))
	toolCallID := toolCalls[0].ID
	turn := Turn{
		ProjectID:          toolsTestProjectID,
		AgentID:            fixture.Launch.Agent.ID,
		SourceEventID:      admitted.Events[0].ID,
		RuntimeLockID:      lock.ID,
		ModelCallContextID: contextRecord.ID,
		Tools: map[string]ToolSpec{
			"create_machine": {Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)},
		},
	}
	provisionCalls := make(chan uuid.UUID, 1)
	manager := testPoolMachineManager{
		provision: func(ctx context.Context, orgID, machineID uuid.UUID) error {
			if orgID != toolsTestOrgID {
				return errors.New("provision manager received the wrong organization")
			}
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <
				machinepool.DefaultImmediateProvisioningTimeout+machinepool.DefaultImmediateDeletionTimeout {
				return errors.New("deadline is too short to provision and clean up")
			}
			record, err := fixture.Store.Execution().GetPoolMachineByCreateToolCall(ctx, toolsTestProjectID,
				fixture.Launch.Agent.ID, toolCallID)
			if err != nil {
				return err
			}
			if record.Machine.ID != machineID || record.Machine.LifecycleState != "provisioning" {
				return errors.New("machine intent was not committed before reconciliation")
			}
			var completedWithoutRuntime bool
			if err := fixture.Pool.QueryRow(ctx,
				`SELECT state = 'completed' AND runtime_lock_id IS NULL FROM tool_calls WHERE id = $1`,
				toolCallID).Scan(&completedWithoutRuntime); err != nil {
				return err
			}
			if !completedWithoutRuntime {
				return errors.New("reconciliation started before transactional tool completion")
			}
			provisionCalls <- machineID
			return nil
		},
	}
	backgroundRunner, err := NewBackgroundExecutionRunner(ctx, nil, 1, nil)
	require.NoError(t, err, "new background runner")
	defer backgroundRunner.Shutdown()
	executor := Executor{
		Store:              fixture.Store,
		MachinePoolManager: manager,
		BackgroundRunner:   backgroundRunner,
	}
	result, err := executor.Dispatch(ctx, turn, call)
	require.NoError(t, err, "dispatch create machine")
	require.Equal(t, DispatchCompleted, result.Disposition, "create machine retained runtime ownership for reconciliation")
	body := toolResultMapFromTestParts(t, result.ContentParts)
	if body["cpu"] != float64(2) || body["memory_mb"] != float64(2048) {
		t.Fatalf("machine size = %+v", body)
	}
	if body["lifecycle_state"] != "provisioning" ||
		body["connection_state"] != "offline" || body["ready"] != false {
		t.Fatalf("create machine result = %+v", body)
	}
	machine, err := fixture.Store.Execution().GetPoolMachineByCreateToolCall(ctx, toolsTestProjectID,
		fixture.Launch.Agent.ID, toolCallID)
	require.NoError(t, err, "load provisioning machine")
	if machine.Machine.CPU == nil || *machine.Machine.CPU != 2 ||
		machine.Machine.MemoryMB == nil || *machine.Machine.MemoryMB != 2048 {
		t.Fatalf("persisted size = %+v", machine.Machine)
	}
	if machine.Machine.LifecycleState != "provisioning" || machine.Machine.ProvisionAttempts != 0 {
		t.Fatalf("machine intent = %+v", machine.Machine)
	}
	select {
	case machineID := <-provisionCalls:
		require.Equal(t, machine.Machine.ID, machineID, "provision machine")
	case <-time.After(5 * time.Second):
		t.Fatal("create machine did not start background reconciliation")
	}

	badResult, err := executor.Dispatch(ctx, turn, badCall)
	require.NoError(t, err, "dispatch invalid create machine")
	require.Equal(t, DispatchCompleted, badResult.Disposition,
		"transactionally rejected create machine started async execution")
	select {
	case <-provisionCalls:
		t.Fatal("transactionally rejected create machine invoked manager")
	default:
	}
}

func TestManagedWorkAdmissionProducesDurableToolFailures(t *testing.T) {
	t.Parallel()
	t.Run("create machine", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()
		fixture := newManagedMachineDispatchFixture(t, ctx, "managed-create-denied")
		call := model.ToolCall{
			ID:    "call_managed-create-denied",
			Name:  "create_machine",
			Input: json.RawMessage(`{}`),
		}
		toolCalls, lock, admitted, contextRecord := createMachineToolCallsForDirectStoreTest(t, ctx, fixture.Store,
			fixture.Launch.Agent.ID, fixture.UserID, fixture.Config.ID, "managed-create-denied", []model.ToolCall{call},
			fixture.Now.Add(5*time.Second))
		closeManagedWorkAdmissionForToolsTest(t, ctx, fixture.Pool)
		result, err := (Executor{Store: fixture.Store}).Dispatch(ctx, Turn{
			ProjectID:          toolsTestProjectID,
			AgentID:            fixture.Launch.Agent.ID,
			SourceEventID:      admitted.Events[0].ID,
			RuntimeLockID:      lock.ID,
			ModelCallContextID: contextRecord.ID,
			Tools: map[string]ToolSpec{
				"create_machine": {Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)},
			},
		}, call)
		require.NoError(t, err, "dispatch denied create_machine")
		assertManagedWorkAdmissionToolFailure(t, ctx, fixture, toolCalls[0].ID, result)
		var machines int
		require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)::integer
FROM machines
WHERE org_id = $1 AND machine_pool_id = $2 AND deleted_at IS NULL
`, toolsTestOrgID, fixture.MachinePool.ID).Scan(&machines), "count machines after denied create_machine")
		require.Equal(t, 0, machines, "machines after denied create_machine")
	})

	t.Run("run command", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()
		fixture := newManagedMachineDispatchFixture(t, ctx, "managed-run-denied")
		createCall := model.ToolCall{
			ID:    "call_managed-run-machine",
			Name:  "create_machine",
			Input: json.RawMessage(`{}`),
		}
		runCall := model.ToolCall{
			ID:    "call_managed-run-denied",
			Name:  "run_command",
			Input: json.RawMessage(`{"command":"true"}`),
		}
		toolCalls, lock, admitted, contextRecord := createMachineToolCallsForDirectStoreTest(t, ctx, fixture.Store,
			fixture.Launch.Agent.ID, fixture.UserID, fixture.Config.ID, "managed-run-denied",
			[]model.ToolCall{createCall, runCall}, fixture.Now.Add(5*time.Second))
		turn := Turn{
			ProjectID:          toolsTestProjectID,
			AgentID:            fixture.Launch.Agent.ID,
			SourceEventID:      admitted.Events[0].ID,
			RuntimeLockID:      lock.ID,
			ModelCallContextID: contextRecord.ID,
			Tools: map[string]ToolSpec{
				"create_machine": {Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)},
				"run_command":    {Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)},
			},
		}
		executor := Executor{Store: fixture.Store}
		_, err := executor.Dispatch(ctx, turn, createCall)
		require.NoError(t, err, "dispatch admitted create_machine")
		closeManagedWorkAdmissionForToolsTest(t, ctx, fixture.Pool)
		activateProvisioningMachineForToolsTest(t, ctx, fixture, toolCalls[0].ID, "managed-run-denied")
		result, err := executor.Dispatch(ctx, turn, runCall)
		require.NoError(t, err, "dispatch denied run_command")
		assertManagedWorkAdmissionToolFailure(t, ctx, fixture, toolCalls[1].ID, result)
		var processes int
		require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)::integer
FROM processes
WHERE project_id = $1 AND agent_id = $2
`, toolsTestProjectID, fixture.Launch.Agent.ID).Scan(&processes), "count processes after denied run_command")
		require.Equal(t, 0, processes, "processes after denied run_command")
	})
}

func closeManagedWorkAdmissionForToolsTest(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
) {
	t.Helper()
	_, err := pool.Exec(ctx, `
INSERT INTO org_managed_work_admission(org_id, new_managed_work_allowed)
VALUES ($1, false)
`, toolsTestOrgID)
	require.NoError(t, err, "close managed work admission")
}

func activateProvisioningMachineForToolsTest(
	t *testing.T,
	ctx context.Context,
	fixture machineDispatchFixture,
	toolCallID uuid.UUID,
	label string,
) {
	t.Helper()
	provisioning, err := fixture.Store.Execution().GetPoolMachineByCreateToolCall(ctx, toolsTestProjectID,
		fixture.Launch.Agent.ID, toolCallID)
	require.NoError(t, err, "load admitted provisioning machine")
	claim, found, err := fixture.Store.Execution().ClaimPoolMachineForProvisioning(ctx, toolsTestOrgID,
		provisioning.Machine.ID)
	require.NoError(t, err, "claim admitted provisioning machine found")
	require.True(t, found, "claim admitted provisioning machine found")
	_, err = fixture.Store.Execution().AdmitPoolMachineProvisioning(
		ctx,
		executionstore.AdmitPoolMachineProvisioningInput{
			OrgID:            toolsTestOrgID,
			MachineID:        claim.Machine.ID,
			MachinePoolID:    claim.Machine.MachinePoolID,
			ProvisionAttempt: claim.Machine.ProvisionAttempts,
			Facts:            executionstore.MachineResourceFacts{CPU: claim.Machine.CPU, MemoryMB: claim.Machine.MemoryMB},
		},
	)
	require.NoError(t, err, "admit claimed machine provisioning")
	start, err := fixture.Store.Execution().BeginPoolMachineProviderProvisioning(
		ctx,
		executionstore.BeginPoolMachineProviderProvisioningInput{
			OrgID:            toolsTestOrgID,
			MachineID:        claim.Machine.ID,
			ProvisionAttempt: claim.Machine.ProvisionAttempts,
			TokenName:        "tools managed admission",
		},
	)
	require.NoError(t, err, "begin admitted provider provisioning")
	providerResourceID := "provider-" + label
	_, err = fixture.Store.Execution().RecordPoolMachineProvisioningResource(
		ctx,
		executionstore.RecordPoolMachineProvisioningResourceInput{
			OrgID:              toolsTestOrgID,
			MachineID:          claim.Machine.ID,
			ProviderResourceID: providerResourceID,
			ProvisionAttempt:   claim.Machine.ProvisionAttempts,
		},
	)
	require.NoError(t, err, "record admitted provider resource")
	require.NoError(t, fixture.Store.Execution().CompletePoolMachineProvisioning(ctx, toolsTestOrgID, claim.Machine.ID,
		providerResourceID, "", claim.Machine.ProvisionAttempts), "complete admitted provider provisioning")
	_, err = fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            toolsTestOrgID,
			MachineID:        claim.Machine.ID,
			DaemonTokenID:    start.DaemonToken.Record.ID,
			DaemonInstanceID: toolsTestID("daemon-" + label),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     time.Hour,
		},
	)
	require.NoError(t, err, "register admitted provisioning machine runtime")
	active, err := fixture.Store.Execution().GetPoolMachineByCreateToolCall(ctx, toolsTestProjectID,
		fixture.Launch.Agent.ID, toolCallID)
	require.NoError(t, err, "reload admitted provisioning machine")
	if active.Machine.LifecycleState != executionstore.MachineLifecycleStateActive ||
		active.Machine.ConnectionState != executionstore.MachineConnectionStateOnline {
		t.Fatalf("admitted provisioning machine = %+v, want active and online", active.Machine)
	}
}

func assertManagedWorkAdmissionToolFailure(
	t *testing.T,
	ctx context.Context,
	fixture machineDispatchFixture,
	toolCallID uuid.UUID,
	result Result,
) {
	t.Helper()
	require.Equal(t, DispatchCompleted, result.Disposition, "denied tool disposition")
	body := toolResultMapFromTestParts(t, result.ContentParts)
	if body["error_code"] != storeerr.ManagedWorkAdmissionDeniedCode ||
		body["error"] != "Insufficient Omnara credits." ||
		body["message"] != nil ||
		body["retryable"] != false {
		t.Fatalf("denied tool result = %+v", body)
	}
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Launch.Agent.ID, toolCallID)
	require.NoError(t, err, "load denied tool call")
	require.Equal(t, executionstore.ToolCallStateCompleted, toolCall.State, "durable denied tool call = %+v", toolCall)
	require.Equal(t, executionstore.ToolResultOutcomeFailed, toolCall.Outcome, "durable denied tool call = %+v", toolCall)
	require.Equal(t, uuid.Nil, toolCall.RuntimeLockID, "durable denied tool call = %+v", toolCall)
	require.True(t, reflect.DeepEqual(toolResultMapFromTestParts(t, toolCall.ResultContentParts), body),
		"durable denied tool call = %+v", toolCall)
}

func TestApprovedMachineDeletionCanBeReconciled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newMachineDispatchFixture(t, ctx, "runtime-interruption")
	pool := fixture.Pool
	store := fixture.Store
	now := fixture.Now
	launch := fixture.Launch
	config := fixture.Config
	machinePool := fixture.MachinePool
	userID := fixture.UserID
	var err error
	createToolCallID, lock, admitted, createContext := createMachineToolCallForDirectStoreTest(t, ctx, store,
		launch.Agent.ID, userID, config.ID, "delete-replay-create", "create_machine", json.RawMessage(`{}`),
		now.Add(5500*time.Millisecond))
	created, err := storagetest.ExecuteToolCallCommand[executionstore.CreatePoolMachineResult](
		ctx,
		store.Execution(),
		executionstore.ExecuteToolCallInput{
			ProjectID:     toolsTestProjectID,
			AgentID:       launch.Agent.ID,
			ToolCallID:    createToolCallID,
			RuntimeLockID: lock.ID,
		},
		executionstore.CreatePoolMachineForToolCall(
			executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID},
			func(executionstore.CreatePoolMachineResult) (executionstore.ToolCallCompletionInput, error) {
				return executionstore.ToolCallCompletionInput{
					Outcome:            executionstore.ToolResultOutcomeSucceeded,
					ResultContentParts: json.RawMessage(`[{"type":"text","text":"accepted"}]`),
				}, nil
			},
		),
	)
	require.NoError(t, err, "create pool machine")
	continuationFrontier, err := store.Execution().MaxEventSequence(ctx, toolsTestProjectID, launch.Agent.ID)
	require.NoError(t, err, "load delete continuation frontier")
	modelCall := claimNormalModelCallForToolsTest(t, ctx, store, toolsTestProjectID, launch.Agent.ID, lock,
		[]uuid.UUID{admitted.Inputs[0].ID}, config.ID, continuationFrontier, createContext.ID)
	contextRecord := modelCall.Context
	call := model.ToolCall{
		ID:    "call_delete_replay",
		Name:  "delete_machine",
		Input: json.RawMessage(`{"machine_id":"` + machinePublicIDForTest(t, created.Machine.Binding.MachineID) + `"}`),
	}
	providerResponse, err := model.NewResponseEnvelopeForStorage(
		"tools-test",
		modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantDefault,
		model.Response{
			ID:         "resp_tools_delete_replay",
			StopReason: model.StopReasonToolUse,
			Content:    modeltest.ResponsePartsForToolCalls([]model.ToolCall{call}),
		},
	)
	require.NoError(t, err, "build delete provider response")
	_, records, err := store.Execution().RecordToolCallSourceAndCompleteContext(
		ctx,
		executionstore.RecordToolCallSourceAndCompleteContextInput{
			ProjectID:          toolsTestProjectID,
			AgentID:            launch.Agent.ID,
			RuntimeLockID:      lock.ID,
			ModelCallContextID: contextRecord.ID,
			ProviderResponse:   providerResponse,
			ToolCallBindings: []executionstore.ToolCallBindingInput{
				{ProviderCallID: call.ID, Type: toolcatalog.ToolTypeBuiltIn},
			},
		},
	)
	require.NoError(t, err, "record delete tool call")
	require.Equal(t, 1, len(records), "recorded delete tool calls")
	turn := Turn{
		ProjectID:          toolsTestProjectID,
		AgentID:            launch.Agent.ID,
		SourceEventID:      admitted.Events[0].ID,
		RuntimeLockID:      lock.ID,
		ModelCallContextID: contextRecord.ID,
		Tools: map[string]ToolSpec{
			"delete_machine": {Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)},
		},
	}
	executor := Executor{Store: store}
	require.NoError(t, executor.PrepareToolCallPermission(ctx, turn, call), "prepare delete permission")
	interaction, found, err := store.Execution().GetAgentInteractionByToolCallKind(ctx, toolsTestProjectID,
		launch.Agent.ID, records[0].ID, executionstore.AgentInteractionKindPermission)
	require.NoError(t, err, "load delete permission")
	require.True(t, found, "load delete permission")
	approveToolPermissionForTest(t, ctx, store.Execution(), interaction, userID)
	dispatchResult, err := executor.Dispatch(ctx, turn, call)
	require.NoError(t, err, "dispatch delete machine")
	require.Equal(t, DispatchCompleted, dispatchResult.Disposition,
		"delete machine retained runtime ownership for reconciliation")
	deleted, err := store.Execution().GetPoolMachineByDeleteToolCall(ctx, toolsTestProjectID, launch.Agent.ID,
		records[0].ID)
	require.NoError(t, err, "load deleting machine tool result=%s", dispatchResult.ContentParts)
	var completedWithoutRuntime bool
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT state = 'completed' AND runtime_lock_id IS NULL FROM tool_calls WHERE id = $1`,
		records[0].ID).Scan(&completedWithoutRuntime), "load delete tool ownership")
	require.True(t, completedWithoutRuntime, "delete manager started before transactional tool completion")
	deleting, ok, err := store.Execution().ClaimPoolMachineDeletion(ctx, executionstore.MachineDeletingInput{
		OrgID:                    toolsTestOrgID,
		MachineID:                created.Machine.Machine.ID,
		LifecycleReasonCode:      "machine_tool_delete",
		LifecycleReasonMessage:   "deleted by machine tool",
		ExpectedLifecycleVersion: deleted.Machine.LifecycleVersion,
	})
	require.NoError(t, err, "claim machine deletion after missed background dispatch ok")
	require.True(t, ok, "claim machine deletion after missed background dispatch ok")
	require.NoError(t, store.Execution().CompletePoolMachineDeletion(ctx, toolsTestOrgID, created.Machine.Machine.ID,
		deleting.Machine.DeleteAttempts), "complete pool machine deletion after missed background dispatch")
	toolCall, err := store.Execution().GetToolCall(ctx, toolsTestProjectID, launch.Agent.ID, records[0].ID)
	require.NoError(t, err, "load accepted delete tool call")
	require.Equal(t, executionstore.ToolCallState("completed"), toolCall.State, "interrupted delete tool call = %+v",
		toolCall)
	accepted := toolResultMapFromTestParts(t, toolCall.ResultContentParts)
	if accepted["lifecycle_state"] != "deleting" ||
		accepted["deletion_in_progress"] != true || accepted["deleted"] != false {
		t.Fatalf("accepted delete result = %+v", accepted)
	}
	machine, err := store.Execution().GetPoolMachineByDeleteToolCall(ctx, toolsTestProjectID, launch.Agent.ID,
		records[0].ID)
	require.NoError(t, err, "load deleted machine by tool call")
	require.Equal(t, executionstore.MachineLifecycleState("deleted"), machine.Machine.LifecycleState,
		"machine lifecycle after reconciliation")
	result, err := executor.Dispatch(ctx, turn, call)
	require.NoError(t, err, "read accepted delete result")
	var parts []struct {
		Type  string          `json:"type"`
		Value json.RawMessage `json:"value"`
	}
	require.NoError(t, json.Unmarshal(result.ContentParts, &parts), "decode replayed delete result parts raw=%s",
		result.ContentParts)
	require.Len(t, parts, 1, "unexpected replayed delete result parts")
	require.Equal(t, "structured_data", parts[0].Type, "unexpected replayed delete result parts")
	var body map[string]any
	if err := json.Unmarshal(parts[0].Value, &body); err != nil {
		t.Fatalf("decode replayed delete result body: %v; raw=%s", err, parts[0].Value)
	}
	if body["lifecycle_state"] != "deleting" ||
		body["deletion_in_progress"] != true || body["deleted"] != false {
		t.Fatalf("unexpected accepted delete result body: %+v", body)
	}
}

func TestReadProcessAfterTerminalWakesAsleepMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := integrationdb.OpenMigratedPool(t, ctx, "../../../migrations")
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(integrationToolKeyWrapper(t)),
		storage.WithMachinePoolProviders(toolsTestMachinePoolProviders{}))
	now := time.Date(2026, 6, 5, 10, 0, 0, 0, time.UTC)
	user, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{Email: "tools-replay@example.com", DisplayName: "Tools Replay"})
	require.NoError(t, err, "create user")
	if _, err := pool.Exec(
		ctx,
		`INSERT INTO orgs(id, name, idempotency_key, created_at, updated_at) VALUES ($1, 'Tools Test Org', 'tools-test-org-replay', $2, $2)`,
		toolsTestOrgID,
		now,
	); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	if _, err := pool.Exec(
		ctx,
		`INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at) VALUES ($1, $2, 'Tools Test Project', 'tools-test-project-replay', $3, $3)`,
		toolsTestProjectID,
		toolsTestOrgID,
		now,
	); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	ensureToolsProjectOperator(t, ctx, store, user.ID, now)
	binding := createExecutableBinding(t, ctx, store, user.ID, "replay", now.Add(time.Second))
	launch := createToolsRuntimeAgentWithMachineSources(t, ctx, store, user.ID, "tools-replay",
		[]toolsAgentMachineSource{{MachineName: binding.DisplayName, Cwd: "/replay"}})
	require.Len(t, launch.MachineBindings, 1, "machine bindings")
	agent := launch.Agent
	agentBinding := launch.MachineBindings[0]
	producer, err := executionstore.OmnaraActorParams(toolsTestOrgID, toolsTestUserPrincipal(user.ID))
	require.NoError(t, err, "omnara actor params")
	input, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      toolsTestProjectID,
		AgentID:        agent.ID,
		Actor:          producer,
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"read process"}]`),
		IdempotencyKey: "tools-replay-input",
	})
	require.NoError(t, err, "create agent input")
	claim, found, err := store.Execution().ClaimNextAgentWork(ctx, toolsTestClaimInput())
	require.NoError(t, err, "claim input work")
	require.True(t, found, "expected input admission")
	require.Equal(t, executionstore.AgentWorkModel, claim.Kind, "expected input admission")
	lock := claim.RuntimeLock
	admitted := claim.Model.AdmittedInputTurn
	snapshot, err := store.Execution().CaptureAgentConfigForEventWatermark(ctx, toolsTestProjectID, agent.ID,
		admitted.Events[0].Sequence)
	require.NoError(t, err, "capture config snapshot")
	runModelCall := claimNormalModelCallForToolsTest(t, ctx, store, toolsTestProjectID, agent.ID, lock,
		[]uuid.UUID{input.ID}, snapshot.AgentConfig.ID, admitted.Events[0].Sequence, uuid.Nil)
	contextRecord := runModelCall.Context
	runCall := model.ToolCall{
		ID:    "call_replay_run",
		Name:  "run_command",
		Input: json.RawMessage(`{"command":"printf done"}`),
	}
	runProviderResponse, err := model.NewResponseEnvelopeForStorage(
		"tools-test",
		modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantDefault,
		model.Response{
			ID:         "resp_tools_replay_run",
			StopReason: model.StopReasonToolUse,
			Content:    modeltest.ResponsePartsForToolCalls([]model.ToolCall{runCall}),
		},
	)
	require.NoError(t, err, "run provider response")
	_, runRecords, err := store.Execution().RecordToolCallSourceAndCompleteContext(
		ctx,
		executionstore.RecordToolCallSourceAndCompleteContextInput{
			ProjectID:          toolsTestProjectID,
			AgentID:            agent.ID,
			RuntimeLockID:      lock.ID,
			ModelCallContextID: contextRecord.ID,
			ProviderResponse:   runProviderResponse,
			ToolCallBindings: []executionstore.ToolCallBindingInput{
				{ProviderCallID: runCall.ID, Type: toolcatalog.ToolTypeBuiltIn},
			},
		},
	)
	require.NoError(t, err, "record run tool call")
	require.Equal(t, 1, len(runRecords), "recorded run tool calls")
	_, err = store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
		ProjectID:     toolsTestProjectID,
		AgentID:       agent.ID,
		ID:            runRecords[0].ID,
		RuntimeLockID: lock.ID,
	})
	require.NoError(t, err, "mark run permission allowed")
	process, err := storagetest.StartProcessForToolCall(
		ctx,
		store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     toolsTestProjectID,
			AgentID:       agent.ID,
			ToolCallID:    runRecords[0].ID,
			RuntimeLockID: lock.ID,
		},
		executionstore.CreateProcessInput{
			ExecutionSpec:         processcmd.ForShell("printf done", "sh", "pipe"),
			AgentMachineBindingID: agentBinding.ID,
			Cwd:                   "/replay",
		},
	)
	require.NoError(t, err, "start process")
	accepted, found, err := store.Execution().AcceptDaemonProcess(ctx, executionstore.AcceptDaemonProcessInput{
		Authority: executionstore.DaemonRuntimeAuthority{
			OrgID:           toolsTestOrgID,
			MachineID:       binding.MachineID,
			DaemonRuntimeID: binding.RuntimeID,
			DaemonTokenID:   binding.DaemonTokenID,
		},
		ProcessID: process.ID,
	})
	require.NoError(t, err, "accept process")
	require.True(t, found, "expected process offer")
	_, err = store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		ProjectID: toolsTestProjectID,
		AgentID:   agent.ID,
		ID:        accepted.Process.ID,
		Authority: executionstore.DaemonRuntimeAuthority{
			OrgID:           toolsTestOrgID,
			MachineID:       binding.MachineID,
			DaemonRuntimeID: binding.RuntimeID,
			DaemonTokenID:   binding.DaemonTokenID,
		},
		SourceStartedAt: now.Add(12 * time.Second),
	})
	require.NoError(t, err, "mark process started")
	endedAt := now.Add(13 * time.Second)
	exitCode := 0
	_, err = store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		ProjectID: toolsTestProjectID,
		AgentID:   agent.ID,
		ID:        accepted.Process.ID,
		Authority: executionstore.DaemonRuntimeAuthority{
			OrgID:           toolsTestOrgID,
			MachineID:       binding.MachineID,
			DaemonRuntimeID: binding.RuntimeID,
			DaemonTokenID:   binding.DaemonTokenID,
		},
		State:         executionstore.ProcessStateExited,
		ExitCode:      &exitCode,
		Result:        json.RawMessage(`{"output":"done"}`),
		SourceEndedAt: endedAt,
	})
	require.NoError(t, err, "complete daemon process")
	_, err = pool.Exec(ctx,
		`UPDATE machines SET sandbox_url = 'https://tools-terminal-read.test/' WHERE org_id = $1 AND id = $2`,
		toolsTestOrgID, binding.MachineID)
	require.NoError(t, err, "set machine sandbox url")
	_, err = store.Execution().SleepDaemonRuntime(ctx, executionstore.DaemonRuntimeAuthority{
		OrgID:           toolsTestOrgID,
		MachineID:       binding.MachineID,
		DaemonRuntimeID: binding.RuntimeID,
		DaemonTokenID:   binding.DaemonTokenID,
	})
	require.NoError(t, err, "sleep daemon runtime")
	processHandle, err := encodeProcessID(accepted.Process.ID)
	require.NoError(t, err, "encode process id")
	readFrontier, err := store.Execution().MaxEventSequence(ctx, toolsTestProjectID, agent.ID)
	require.NoError(t, err, "load read continuation frontier")
	readModelCall := claimNormalModelCallForToolsTest(t, ctx, store, toolsTestProjectID, agent.ID, lock,
		[]uuid.UUID{input.ID}, snapshot.AgentConfig.ID, readFrontier, contextRecord.ID)
	readContextRecord := readModelCall.Context
	readCall := model.ToolCall{
		ID:    "call_replay_read",
		Name:  "read_process",
		Input: json.RawMessage(`{"process_id":"` + processHandle + `","offset_byte":0}`),
	}
	readProviderResponse, err := model.NewResponseEnvelopeForStorage(
		"tools-test",
		modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantDefault,
		model.Response{
			ID:         "resp_tools_replay_read",
			StopReason: model.StopReasonToolUse,
			Content:    modeltest.ResponsePartsForToolCalls([]model.ToolCall{readCall}),
		},
	)
	require.NoError(t, err, "read provider response")
	_, readRecords, err := store.Execution().RecordToolCallSourceAndCompleteContext(
		ctx,
		executionstore.RecordToolCallSourceAndCompleteContextInput{
			ProjectID:          toolsTestProjectID,
			AgentID:            agent.ID,
			RuntimeLockID:      lock.ID,
			ModelCallContextID: readContextRecord.ID,
			ProviderResponse:   readProviderResponse,
			ToolCallBindings: []executionstore.ToolCallBindingInput{
				{ProviderCallID: readCall.ID, Type: toolcatalog.ToolTypeBuiltIn},
			},
		},
	)
	require.NoError(t, err, "record read tool call")
	require.Equal(t, 1, len(readRecords), "recorded read tool calls")
	_, err = store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
		ProjectID:     toolsTestProjectID,
		AgentID:       agent.ID,
		ID:            readRecords[0].ID,
		RuntimeLockID: lock.ID,
	})
	require.NoError(t, err, "mark read permission allowed")
	wakeCalls := 0
	manager := testPoolMachineManager{wake: func(
		_ context.Context,
		orgID, machineID uuid.UUID,
	) (bool, error) {
		if orgID != toolsTestOrgID || machineID != binding.MachineID {
			return false, storeerr.ErrNotFound
		}
		wakeCalls++
		return true, nil
	}}
	result, err := (Executor{
		Store:              store,
		MachinePoolManager: manager,
		BackgroundRunner:   immediateIntegrationBackgroundRunner(ctx),
	}).Dispatch(
		ctx,
		Turn{
			ProjectID:          toolsTestProjectID,
			AgentID:            agent.ID,
			SourceEventID:      admitted.Events[0].ID,
			RuntimeLockID:      lock.ID,
			ModelCallContextID: readContextRecord.ID,
			Tools: map[string]ToolSpec{
				"read_process": {Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)},
			},
		},
		readCall,
	)
	require.NoError(t, err, "dispatch read action after process terminal")
	require.Equal(t, DispatchDeferred, result.Disposition, "terminal read disposition content=%s", result.ContentParts)
	require.Equal(t, 1, wakeCalls, "wake calls")
	action, found, err := store.Execution().GetProcessActionByToolCall(ctx, toolsTestProjectID, agent.ID,
		readRecords[0].ID)
	require.NoError(t, err, "load terminal read action")
	if !found ||
		action.ActionKind != executionstore.ProcessActionKindRead ||
		action.State != executionstore.ProcessActionStateQueued {
		t.Fatalf("terminal read action found=%t action=%+v", found, action)
	}
	toolCall, err := store.Execution().GetToolCall(ctx, toolsTestProjectID, agent.ID, readRecords[0].ID)
	require.NoError(t, err, "load read tool call")
	require.Equal(t, executionstore.ToolCallStateWaiting, toolCall.State, "read tool call state")
	wakeErr := errors.New("wake failed")
	manager.wake = func(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
		return false, wakeErr
	}
	cleanupErr := wakeReadProcess(ctx, backgroundToolContext{
		Executor:   Executor{Store: store, MachinePoolManager: manager},
		Turn:       Turn{ProjectID: toolsTestProjectID, AgentID: agent.ID},
		Call:       readCall,
		ToolCallID: readRecords[0].ID,
	})
	require.ErrorIs(t, cleanupErr, wakeErr, "read wake cleanup error = %v, want wake failure", cleanupErr)
	action, found, err = store.Execution().GetProcessActionByToolCall(ctx, toolsTestProjectID, agent.ID,
		readRecords[0].ID)
	require.NoError(t, err, "load failed terminal read action")
	if !found || action.State != executionstore.ProcessActionStateFailed ||
		action.StateReasonCode != executionstore.ProcessToolReasonMachineUnreachable {
		t.Fatalf("failed terminal read action found=%t action=%+v", found, action)
	}
	toolCall, err = store.Execution().GetToolCall(ctx, toolsTestProjectID, agent.ID, readRecords[0].ID)
	require.NoError(t, err, "load failed read tool call")
	require.Equal(t, executionstore.ToolCallStateCompleted, toolCall.State, "failed read tool call state")
}

type machineDispatchEnvironment struct {
	Pool        *pgxpool.Pool
	Store       *storage.Store
	UserID      uuid.UUID
	MachinePool executionstore.MachinePoolRecord
	Config      executionstore.AgentConfigRecord
	Now         time.Time
}

type machineDispatchFixture struct {
	machineDispatchEnvironment
	Launch executionstore.LaunchAgentResult
}

type testPoolMachineManager struct {
	provision func(context.Context, uuid.UUID, uuid.UUID) error
	delete    func(context.Context, executionstore.PoolMachineCleanupCandidate) error
	wake      func(context.Context, uuid.UUID, uuid.UUID) (bool, error)
}

func (m testPoolMachineManager) ProvisionMachine(
	ctx context.Context,
	orgID, machineID uuid.UUID,
) error {
	if m.provision == nil {
		return nil
	}
	return m.provision(ctx, orgID, machineID)
}

func (m testPoolMachineManager) StartLaunchProvisioning(
	context.Context,
	*slog.Logger,
	uuid.UUID,
	[]uuid.UUID,
) {
}

func (m testPoolMachineManager) DeleteMachine(
	ctx context.Context,
	candidate executionstore.PoolMachineCleanupCandidate,
) error {
	if m.delete == nil {
		return nil
	}
	return m.delete(ctx, candidate)
}

func (m testPoolMachineManager) DeleteMachines(
	ctx context.Context,
	machines []executionstore.MachineRecord,
) (int, error) {
	for _, machine := range machines {
		if err := m.DeleteMachine(ctx, executionstore.PoolMachineCleanupCandidate{Machine: machine}); err != nil {
			return 0, err
		}
	}
	return len(machines), nil
}

func (m testPoolMachineManager) WakeMachine(
	ctx context.Context,
	orgID, machineID uuid.UUID,
) (bool, error) {
	if m.wake == nil {
		return false, nil
	}
	return m.wake(ctx, orgID, machineID)
}

func newMachineDispatchFixture(
	t *testing.T,
	ctx context.Context,
	label string,
) machineDispatchFixture {
	t.Helper()
	return newMachineDispatchFixtureWithManagement(t, ctx, label, management.Tenant)
}

func newManagedMachineDispatchFixture(
	t *testing.T,
	ctx context.Context,
	label string,
) machineDispatchFixture {
	t.Helper()
	return newMachineDispatchFixtureWithManagement(t, ctx, label, management.Cluster)
}

func newMachineDispatchFixtureWithManagement(
	t *testing.T,
	ctx context.Context,
	label string,
	managementKind management.Kind,
) machineDispatchFixture {
	t.Helper()
	environment := newMachineDispatchEnvironment(t, ctx, label, managementKind)
	launch, err := environment.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: toolsTestProjectID, AgentConfigID: environment.Config.ID,
		LaunchedBy: toolsTestUserPrincipal(environment.UserID), IdempotencyKey: "tools-machine-dispatch-launch-" + label,
	})
	require.NoError(t, err, "launch machine dispatch agent")
	return machineDispatchFixture{machineDispatchEnvironment: environment, Launch: launch}
}

func newMachineDispatchEnvironment(
	t *testing.T,
	ctx context.Context,
	label string,
	managementKind management.Kind,
) machineDispatchEnvironment {
	t.Helper()
	pool := integrationdb.OpenMigratedPool(t, ctx, "../../../migrations")
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(integrationToolKeyWrapper(t)),
		storage.WithMachinePoolProviders(toolsTestMachinePoolProviders{}))
	now := time.Date(2026, 6, 5, 9, 45, 0, 0, time.UTC)
	user, err := storagetest.CreateVerifiedUser(ctx, pool, storagetest.CreateVerifiedUserInput{
		Email:       "tools-machine-dispatch-" + label + "@example.com",
		DisplayName: "Tools Machine Dispatch",
	})
	require.NoError(t, err, "create machine dispatch user")
	_, err = pool.Exec(
		ctx,
		`INSERT INTO orgs(id, name, idempotency_key, created_at, updated_at)
VALUES ($1, 'Tools Test Org', $2, $3, $3)`,
		toolsTestOrgID,
		"tools-machine-dispatch-org-"+label,
		now,
	)
	require.NoError(t, err, "seed machine dispatch org")
	_, err = pool.Exec(
		ctx,
		`INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at)
VALUES ($1, $2, 'Tools Test Project', $3, $4, $4)`,
		toolsTestProjectID,
		toolsTestOrgID,
		"tools-machine-dispatch-project-"+label,
		now,
	)
	require.NoError(t, err, "seed machine dispatch project")
	ensureToolsProjectOperator(t, ctx, store, user.ID, now)
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: toolsTestOrgID, UserID: user.ID, Role: "admin"})
	require.NoError(t, err, "promote machine dispatch org membership")
	machinePoolName := "Machine Dispatch Pool " + label
	var machinePool executionstore.MachinePoolRecord
	if managementKind == management.Cluster {
		tx, err := pool.Begin(ctx)
		require.NoError(t, err, "begin managed machine dispatch pool provisioning")
		defer func() { _ = tx.Rollback(ctx) }()
		require.NoError(t, store.Execution().ProvisionOrganizationDefaultsTx(
			ctx,
			tx,
			toolsTestOrgID,
			toolsTestProjectID,
			[]executionstore.DefaultMachinePoolTemplate{{
				Name:                          machinePoolName,
				Provider:                      "test.provider",
				DefaultMachineCPU:             new(1),
				DefaultMachineMemoryMB:        new(1024),
				DefaultMachineProviderOptions: json.RawMessage(`{"image":"machine-dispatch"}`),
				ProviderAuthEnvVar:            "TOOLS_TEST_PROVIDER_TOKEN",
				MaxTotalMachines:              2,
				MaxTotalCPU:                   new(2),
				MaxTotalMemoryMB:              new(2048),
				MaxMachineCPU:                 new(1),
				MaxMachineMemoryMB:            new(1024),
			}},
		), "provision managed machine dispatch pool")
		require.NoError(t, tx.Commit(ctx), "commit managed machine dispatch pool")
		var machinePoolID uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `
SELECT id
FROM machine_pools
WHERE org_id = $1 AND name = $2 AND deleted_at IS NULL
`, toolsTestOrgID, machinePoolName).Scan(&machinePoolID), "load managed machine dispatch pool id")
		machinePool, err = store.Execution().GetMachinePool(ctx, toolsTestOrgID, machinePoolID)
		require.NoError(t, err, "load managed machine dispatch pool")
	} else {
		providerAuthSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
			OrgID:     toolsTestOrgID,
			OwnerKind: secretstore.SecretOwnerOrg,
			Name:      "tools-machine-dispatch-provider-auth-" + label,
			Material:  secrets.GenericMaterial{Value: "test-token"},
			Actor:     toolsTestUserPrincipal(user.ID),
		})
		require.NoError(t, err, "create machine dispatch provider auth secret")
		machinePool, err = store.Execution().CreateMachinePool(ctx, executionstore.CreateMachinePoolInput{
			OrgID:                         toolsTestOrgID,
			Name:                          machinePoolName,
			Provider:                      "test.provider",
			DefaultMachineCPU:             new(1),
			DefaultMachineMemoryMB:        new(1024),
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"machine-dispatch"}`),
			ProviderAuthSecretID:          providerAuthSecret.ID,
			MaxTotalMachines:              2,
			MaxTotalCPU:                   new(2),
			MaxTotalMemoryMB:              new(2048),
			MaxMachineCPU:                 new(1),
			MaxMachineMemoryMB:            new(1024),
		})
		require.NoError(t, err, "create machine dispatch pool")
		_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          toolsTestOrgID,
			ProjectID:      toolsTestProjectID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "tools-machine-dispatch-pool-grant-" + label,
		})
		require.NoError(t, err, "create machine dispatch pool grant")
	}
	sourceYAML := `instruction: Test machine dispatch.
model:
  provider_config: openai-prod
  name: tools-test
machine_sources:
  - machine_pool_name: ` + machinePool.Name + `
    max_machines: 1
    initial_num_machines: 0
tools:
  create_machine:
    permission:
      mode: always_allow
      parameters: {}
  delete_machine:
    permission:
      mode: always_allow
      parameters: {}
  list_machines:
    permission:
      mode: always_allow
      parameters: {}
  inspect_machine:
    permission:
      mode: always_allow
      parameters: {}
`
	compiled := compileToolsAgentYAMLResolved(t, ctx, store, user.ID, sourceYAML)
	config, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               toolsTestProjectID,
		Source:                  sourceYAML,
		SourceFormat:            "yaml",
		ConfiguredModelID:       parseConfiguredModelID(t, compiled),
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.NoError(t, err, "create machine dispatch config")
	return machineDispatchEnvironment{
		Pool:        pool,
		Store:       store,
		UserID:      user.ID,
		MachinePool: machinePool,
		Config:      config,
		Now:         now,
	}
}

type executableBindingFixture struct {
	GrantID       uuid.UUID
	MachineID     uuid.UUID
	RuntimeID     uuid.UUID
	DaemonTokenID uuid.UUID
	DisplayName   string
}

func createMachineToolCallForDirectStoreTest(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	agentID, userID, configID uuid.UUID,
	label, name string,
	inputJSON json.RawMessage,
	now time.Time,
) (
	uuid.UUID,
	executionstore.AgentRuntimeLockRecord,
	executionstore.AdmittedAgentInputTurn,
	executionstore.ModelCallContextRecord,
) {
	t.Helper()
	call := model.ToolCall{ID: "call_" + label, Name: name, Input: inputJSON}
	toolCalls, lock, admitted, contextRecord := createMachineToolCallsForDirectStoreTest(t, ctx, store, agentID, userID,
		configID, label, []model.ToolCall{call}, now)
	return toolCalls[0].ID, lock, admitted, contextRecord
}

func createMachineToolCallsForDirectStoreTest(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	agentID, userID, configID uuid.UUID,
	label string,
	calls []model.ToolCall,
	now time.Time,
) (
	[]executionstore.ToolCallRecord,
	executionstore.AgentRuntimeLockRecord,
	executionstore.AdmittedAgentInputTurn,
	executionstore.ModelCallContextRecord,
) {
	t.Helper()
	toolCalls, lock, admitted, contextRecord := recordMachineToolCallsForDirectStoreTest(t, ctx, store, agentID, userID,
		configID, label, calls, now)
	for index, toolCall := range toolCalls {
		ready, err := store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
			ProjectID:     toolsTestProjectID,
			AgentID:       agentID,
			ID:            toolCall.ID,
			RuntimeLockID: lock.ID,
		})
		require.NoError(t, err, "allow machine tool call %s", toolCall.ProviderCallID)
		toolCalls[index] = ready
	}
	return toolCalls, lock, admitted, contextRecord
}

func recordMachineToolCallForDirectStoreTest(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	agentID, userID, configID uuid.UUID,
	label, name string,
	inputJSON json.RawMessage,
	now time.Time,
) (
	uuid.UUID,
	executionstore.AgentRuntimeLockRecord,
	executionstore.AdmittedAgentInputTurn,
	executionstore.ModelCallContextRecord,
) {
	t.Helper()
	call := model.ToolCall{ID: "call_" + label, Name: name, Input: inputJSON}
	toolCalls, lock, admitted, contextRecord := recordMachineToolCallsForDirectStoreTest(t, ctx, store, agentID, userID,
		configID, label, []model.ToolCall{call}, now)
	return toolCalls[0].ID, lock, admitted, contextRecord
}

func recordMachineToolCallsForDirectStoreTest(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	agentID, userID, configID uuid.UUID,
	label string,
	calls []model.ToolCall,
	now time.Time,
) (
	[]executionstore.ToolCallRecord,
	executionstore.AgentRuntimeLockRecord,
	executionstore.AdmittedAgentInputTurn,
	executionstore.ModelCallContextRecord,
) {
	t.Helper()
	require.NotEqual(t, 0, len(calls), "machine tool fixture requires at least one tool proposal")
	producer, err := executionstore.OmnaraActorParams(toolsTestOrgID, toolsTestUserPrincipal(userID))
	require.NoError(t, err, "omnara actor params")
	input, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      toolsTestProjectID,
		AgentID:        agentID,
		Actor:          producer,
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"seed machine tool call"}]`),
		IdempotencyKey: "tools-machine-tool-input-" + label,
	})
	require.NoError(t, err, "create machine tool seed input")
	claim, found, err := store.Execution().ClaimNextAgentWork(ctx, toolsTestClaimInput())
	require.NoError(t, err, "claim machine tool seed input")
	require.True(t, found, "expected machine tool seed input admission")
	require.Equal(t, executionstore.AgentWorkModel, claim.Kind, "expected machine tool seed input admission")
	lock := claim.RuntimeLock
	admitted := claim.Model.AdmittedInputTurn
	modelCall := claimNormalModelCallForToolsTest(t, ctx, store, toolsTestProjectID, agentID, lock,
		[]uuid.UUID{input.ID}, configID, admitted.Events[0].Sequence, uuid.Nil)
	contextRecord := modelCall.Context
	providerResponse, err := model.NewResponseEnvelopeForStorage(
		"tools-test",
		modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantDefault,
		model.Response{
			ID:         "resp_tools_machine_tool_" + label,
			StopReason: model.StopReasonToolUse,
			Content:    modeltest.ResponsePartsForToolCalls(calls),
		},
	)
	require.NoError(t, err, "build machine tool provider response")
	bindings := make([]executionstore.ToolCallBindingInput, 0, len(calls))
	for _, call := range calls {
		bindings = append(bindings, executionstore.ToolCallBindingInput{
			ProviderCallID: call.ID,
			Type:           toolcatalog.ToolTypeBuiltIn,
		})
	}
	_, records, err := store.Execution().RecordToolCallSourceAndCompleteContext(
		ctx,
		executionstore.RecordToolCallSourceAndCompleteContextInput{
			ProjectID:          toolsTestProjectID,
			AgentID:            agentID,
			RuntimeLockID:      lock.ID,
			ModelCallContextID: contextRecord.ID,
			ProviderResponse:   providerResponse,
			ToolCallBindings:   bindings,
		},
	)
	require.NoError(t, err, "record machine tool seed output")
	require.Equal(t, len(calls), len(records), "recorded machine tool calls")
	return records, lock, admitted, contextRecord
}

type toolsAgentMachineSource struct {
	MachineName string
	Cwd         string
}

func createToolsRuntimeAgentWithMachineSources(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	userID uuid.UUID,
	name string,
	machineSources []toolsAgentMachineSource,
) executionstore.LaunchAgentResult {
	t.Helper()
	return createToolsRuntimeAgentWithMachineSourcesAndSkills(t, ctx, store, userID, name, machineSources, nil)
}

func createToolsRuntimeAgentWithMachineSourcesAndSkills(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	userID uuid.UUID,
	name string,
	machineSources []toolsAgentMachineSource,
	skillIDs []string,
) executionstore.LaunchAgentResult {
	t.Helper()
	sourceYAML := `instruction: Test tool execution.
model:
  provider_config: openai-prod
  name: tools-test
`
	if len(machineSources) > 0 {
		sourceYAML += "machine_sources:\n"
		for _, source := range machineSources {
			sourceYAML += "  - machine_name: " + source.MachineName + "\n"
			if source.Cwd != "" {
				sourceYAML += "    cwd: " + source.Cwd + "\n"
			}
		}
	}
	if len(skillIDs) > 0 {
		sourceYAML += "skills:\n"
		for _, skillID := range skillIDs {
			sourceYAML += "  - " + skillID + "\n"
		}
	}
	sourceYAML += `tools:
  run_command:
    permission:
      mode: always_allow
      parameters: {}
`
	compiled := compileToolsAgentYAMLResolved(t, ctx, store, userID, sourceYAML)
	config, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               toolsTestProjectID,
		Source:                  sourceYAML,
		SourceFormat:            "yaml",
		ConfiguredModelID:       parseConfiguredModelID(t, compiled),
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.NoError(t, err, "create %s config", name)
	profile, err := store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
		ProjectID:       toolsTestProjectID,
		Name:            name,
		CurrentConfigID: config.ID,
		IdempotencyKey:  "tools-profile-" + name,
	})
	require.NoError(t, err, "create %s profile", name)
	launch, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      toolsTestProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     toolsTestUserPrincipal(userID),
		IdempotencyKey: "tools-launch-" + name,
	})
	require.NoError(t, err, "launch %s agent", name)
	return launch
}

func ensureToolsProjectOperator(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	userID uuid.UUID,
	now time.Time,
) {
	t.Helper()
	_, err := store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: toolsTestOrgID, UserID: userID, Role: "admin"})
	require.NoError(t, err, "add tools org membership")
	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     toolsTestOrgID,
		ProjectID: toolsTestProjectID,
		UserID:    userID,
		Role:      "operator",
	})
	require.NoError(t, err, "add tools project membership")
}

func createExecutableBinding(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	userID uuid.UUID,
	name string,
	now time.Time,
) executableBindingFixture {
	t.Helper()
	machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          toolsTestOrgID,
		DisplayName:    name + " machine",
		IdempotencyKey: "tools-target-machine-" + name,
	})
	require.NoError(t, err, "create %s machine", name)
	grant, _, err := store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          toolsTestOrgID,
		ProjectID:      toolsTestProjectID,
		MachineID:      machine.ID,
		IdempotencyKey: "tools-target-grant-" + name,
	})
	require.NoError(t, err, "grant %s machine", name)
	token, err := store.Execution().CreateBYOMachineDaemonToken(ctx, executionstore.CreateBYOMachineDaemonTokenInput{
		OrgID:     toolsTestOrgID,
		MachineID: machine.ID,
		Name:      name + " daemon",
	})
	require.NoError(t, err, "create %s token", name)
	registration, err := store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            toolsTestOrgID,
			MachineID:        machine.ID,
			DaemonTokenID:    token.Record.ID,
			DaemonInstanceID: toolsTestID("daemon-tools-" + name),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     time.Hour,
		},
	)
	require.NoError(t, err, "register %s runtime", name)
	runtime := registration.Runtime
	return executableBindingFixture{
		GrantID:       grant.ID,
		MachineID:     machine.ID,
		RuntimeID:     runtime.ID,
		DaemonTokenID: token.Record.ID,
		DisplayName:   machine.DisplayName,
	}
}

func (toolsTestMachinePoolProviders) ConfigurableMachineResources(
	string,
) (executionstore.ConfigurableMachineResources, error) {
	return executionstore.ConfigurableMachineResources{CPU: true, MemoryMB: true}, nil
}
