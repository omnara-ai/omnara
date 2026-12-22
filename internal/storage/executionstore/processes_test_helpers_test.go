//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func createQuestionInteractionForTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	toolCallID uuid.UUID,
) executionstore.AgentInteractionRecord {
	t.Helper()
	value := questionInteractionFormForTest(t)
	execution, err := fixture.Store.Execution().ExecuteToolCall(
		ctx,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    toolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.CreateQuestionForToolCall(
				executionstore.CreateQuestionInteractionInput{Form: value},
			), nil
		},
	)
	require.NoError(t, err, "create question interaction")
	interaction, ok := execution.CommandResult.(executionstore.AgentInteractionRecord)
	require.True(t, ok, "question command returned %T", execution.CommandResult)
	require.Equal(t, executionstore.ToolCallDispositionWaiting, execution.Disposition,
		"question must commit into durable waiting")
	return interaction
}

func questionInteractionFormForTest(t *testing.T) interactionform.Form {
	t.Helper()
	value, err := interactionform.New("Question", nil,
		[]interactionform.Question{{Prompt: "Continue?", Options: []interactionform.Option{{Label: "Yes"}}}})
	require.NoError(t, err, "build question interaction")
	return value
}

func createPermissionInteractionForTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	toolCallID uuid.UUID,
	request json.RawMessage,
) executionstore.AgentInteractionRecord {
	t.Helper()
	permissionRequest, err := toolpermission.ParseRequest(request)
	require.NoError(t, err, "parse permission request")
	interaction, err := fixture.Store.Execution().CreatePermissionInteraction(
		ctx,
		executionstore.CreatePermissionInteractionInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    toolCallID,
			RuntimeLockID: fixture.Lock.ID,
			Request:       permissionRequest,
		},
	)
	require.NoError(t, err, "create permission interaction")
	return interaction
}

type toolCallFixtureInput struct {
	ProjectID          uuid.UUID
	AgentID            uuid.UUID
	SourceEventID      uuid.UUID
	ModelCallContextID uuid.UUID
	RuntimeLockID      uuid.UUID
	ProviderCallID     string
	Name               string
	Input              json.RawMessage
	Type               string
}

func insertToolCallForTest(
	ctx context.Context,
	store *Store,
	input toolCallFixtureInput,
) (executionstore.ToolCallRecord, error) {
	if input.Type == "" {
		input.Type = toolcatalog.ToolTypeBuiltIn
	}
	if err := modelenvelope.ValidateToolInput(input.Input); err != nil {
		return executionstore.ToolCallRecord{}, errors.New("tool call input must be a JSON object")
	}
	tx, err := store.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return executionstore.ToolCallRecord{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var callID uuid.UUID
	err = tx.QueryRow(ctx, `
INSERT INTO tool_calls(project_id,agent_id,model_output_id,provider_call_id,name,input,type,state,created_at)
SELECT agent.project_id,event.agent_id,output.id,$6,$7,$8,$9,'awaiting_authorization',output.created_at
FROM agent_events event
JOIN agents agent ON agent.id=event.agent_id
JOIN model_outputs output ON output.agent_id=event.agent_id AND output.id=event.model_output_id
JOIN model_call_contexts context ON context.agent_id=output.agent_id AND context.id=output.model_call_context_id
JOIN agent_runtime_locks runtime ON runtime.agent_id=context.agent_id AND runtime.id=context.runtime_lock_id
WHERE agent.project_id=$1 AND event.agent_id=$2 AND event.id=$3 AND context.id=$4
  AND runtime.id=$5 AND runtime.cancel_requested_at IS NULL AND runtime.lease_expires_at>statement_timestamp()
RETURNING id`,
		input.ProjectID,
		input.AgentID,
		input.SourceEventID,
		input.ModelCallContextID,
		input.RuntimeLockID,
		input.ProviderCallID, input.Name, input.Input, input.Type).Scan(&callID)
	if storeutil.IsUniqueViolation(err) {
		return executionstore.ToolCallRecord{}, storeerr.ErrIdempotencyConflict
	}
	if errors.Is(err, pgx.ErrNoRows) {
		if runtimeErr := store.Execution().EnsureRuntimeLockActive(ctx, input.ProjectID, input.AgentID,
			input.RuntimeLockID); runtimeErr != nil {
			return executionstore.ToolCallRecord{}, runtimeErr
		}
		return executionstore.ToolCallRecord{}, storeerr.ErrIdempotencyConflict
	}
	if err != nil {
		return executionstore.ToolCallRecord{}, err
	}
	var modelOutputID uuid.UUID
	var ordinal int32
	if err := tx.QueryRow(ctx, `
SELECT call.model_output_id,
       coalesce(max(block.ordinal) + 1, 0)::integer
FROM tool_calls call
LEFT JOIN content_blocks block
  ON block.agent_id = call.agent_id
 AND block.owner_model_output_id = call.model_output_id
JOIN agents agent ON agent.id = call.agent_id
WHERE agent.project_id = $1
  AND call.agent_id = $2
  AND call.id = $3
GROUP BY call.model_output_id
`, input.ProjectID, input.AgentID, callID).Scan(&modelOutputID, &ordinal); err != nil {
		return executionstore.ToolCallRecord{}, err
	}
	if _, err := executionstore.IntegrationCreateContentBlockTx(ctx, tx, executionstore.IntegrationContentBlockInput{
		OwnerKind:          executionstore.ContentBlockOwnerModelOutput,
		OwnerModelOutputID: modelOutputID,
		CreateContentBlockInput: executionstore.CreateContentBlockInput{
			ProjectID:  input.ProjectID,
			AgentID:    input.AgentID,
			Ordinal:    ordinal,
			BlockKind:  executionstore.ContentBlockKindToolCall,
			ToolCallID: callID,
		},
	}); err != nil {
		return executionstore.ToolCallRecord{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return executionstore.ToolCallRecord{}, err
	}
	if err := store.Execution().RepairExecutionForTest(ctx, input.ProjectID, input.AgentID); err != nil {
		return executionstore.ToolCallRecord{}, err
	}
	return store.Execution().GetToolCall(ctx, input.ProjectID, input.AgentID, callID)
}

type recordingPostCommitPublisher struct {
	intents []notifications.PostCommitIntent
}

func startProcessForTest(
	ctx context.Context,
	store *Store,
	transaction executionstore.ExecuteToolCallInput,
	input executionstore.CreateProcessInput,
) (executionstore.ProcessRecord, error) {
	return executeToolCallCommandForTest[executionstore.ProcessRecord](ctx, store, transaction,
		executionstore.StartProcessForToolCall(input))
}

func createProcessActionForTest(
	ctx context.Context,
	store *Store,
	transaction executionstore.ExecuteToolCallInput,
	input executionstore.CreateProcessActionInput,
) (executionstore.ProcessActionRecord, error) {
	return executeToolCallCommandForTest[executionstore.ProcessActionRecord](ctx, store, transaction,
		executionstore.CreateProcessActionForToolCall(input))
}

func (p *recordingPostCommitPublisher) PublishPostCommit(
	_ context.Context,
	intent notifications.PostCommitIntent,
) {
	p.intents = append(p.intents, intent)
}

func (p *recordingPostCommitPublisher) eventWebhookWakeups() int {
	count := 0
	for _, intent := range p.intents {
		if _, ok := intent.(notifications.EventWebhookDeliveriesCommitted); ok {
			count++
		}
	}
	return count
}

func (p *recordingPostCommitPublisher) runtimeEndedCount(runtimeID uuid.UUID) int {
	count := 0
	for _, intent := range p.intents {
		ended, ok := intent.(notifications.DaemonRuntimeEndedCommitted)
		if ok && ended.RuntimeID == runtimeID {
			count++
		}
	}
	return count
}

func (p *recordingPostCommitPublisher) toolCallStates(toolCallID uuid.UUID) []string {
	states := []string{}
	for _, intent := range p.intents {
		update, ok := intent.(notifications.ToolCallUpdatedCommitted)
		if ok && update.ToolCallID == toolCallID {
			states = append(states, update.State)
		}
	}
	return states
}

func (p *recordingPostCommitPublisher) hasProcessTermination(machineID, processID uuid.UUID) bool {
	for _, intent := range p.intents {
		termination, ok := intent.(notifications.DaemonProcessTerminationCommitted)
		if !ok || termination.MachineID != machineID {
			continue
		}
		for _, terminatedProcessID := range termination.ProcessIDs {
			if terminatedProcessID == processID {
				return true
			}
		}
	}
	return false
}

func mustEnsureOmnaraActor(
	t *testing.T,
	ctx context.Context,
	store *Store,
	orgID, projectID, userID uuid.UUID,
) uuid.UUID {
	t.Helper()
	params, err := executionstore.OmnaraActorParams(orgID, userPrincipal(userID))
	require.NoError(t, err, "omnara actor params")
	actorID, err := executionstore.IntegrationResolveActorTx(ctx, store.q, projectID, params)
	require.NoError(t, err, "ensure omnara actor")
	return actorID
}

func (fixture processDaemonFixture) omnaraActorID(t *testing.T, ctx context.Context) uuid.UUID {
	return mustEnsureOmnaraActor(t, ctx, fixture.Store, testOrgID, testProjectID, fixture.UserID)
}

func mustOmnaraActorParams(t *testing.T, userID uuid.UUID) *executionstore.ActorParams {
	t.Helper()
	params, err := executionstore.OmnaraActorParams(testOrgID, userPrincipal(userID))
	require.NoError(t, err, "omnara actor params")
	return params
}

func (fixture processDaemonFixture) omnaraProducer(t *testing.T) *executionstore.ActorParams {
	return mustOmnaraActorParams(t, fixture.UserID)
}

func mustCreateProjectOperatorUser(
	t *testing.T,
	ctx context.Context,
	store *Store,
	email, displayName string,
) identitystore.UserRecord {
	t.Helper()
	return mustCreateProjectRoleUser(t, ctx, store, email, displayName, "operator")
}

func mustCreateProjectDeveloperUser(
	t *testing.T,
	ctx context.Context,
	store *Store,
	email, displayName string,
) identitystore.UserRecord {
	t.Helper()
	return mustCreateProjectRoleUser(t, ctx, store, email, displayName, "developer")
}

func mustCreateProjectRoleUser(
	t *testing.T,
	ctx context.Context,
	store *Store,
	email, displayName, projectRole string,
) identitystore.UserRecord {
	t.Helper()
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email: email, DisplayName: displayName,
	})
	require.NoError(t, err, "create user %s", email)
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: user.ID, Role: "member"})
	require.NoError(t, err, "add org membership for %s", email)
	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     testOrgID,
		ProjectID: testProjectID,
		UserID:    user.ID,
		Role:      projectRole,
	})
	require.NoError(t, err, "add project %s membership for %s", projectRole, email)
	return user
}

type processDaemonFixture struct {
	Store     *Store
	OrgID     uuid.UUID
	AgentID   uuid.UUID
	MachineID uuid.UUID
	BindingID uuid.UUID
	TokenID   uuid.UUID
	RuntimeID uuid.UUID
	DaemonID  uuid.UUID
	UserID    uuid.UUID
	Lock      executionstore.AgentRuntimeLockRecord
	GrantID   uuid.UUID
	Now       time.Time
}

func (fixture processDaemonFixture) authority() executionstore.DaemonRuntimeAuthority {
	return executionstore.DaemonRuntimeAuthority{
		OrgID:           fixture.OrgID,
		MachineID:       fixture.MachineID,
		DaemonRuntimeID: fixture.RuntimeID,
		DaemonTokenID:   fixture.TokenID,
	}
}

func (fixture processDaemonFixture) authorityForRuntime(
	runtimeID uuid.UUID,
) executionstore.DaemonRuntimeAuthority {
	authority := fixture.authority()
	authority.DaemonRuntimeID = runtimeID
	return authority
}

func newProcessDaemonFixture(t *testing.T, ctx context.Context, testName string) processDaemonFixture {
	t.Helper()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithModelCallRetryBackoff(func(int, string) time.Duration { return 0 }))
	now := time.Date(2026, 5, 17, 10, 0, 0, 0, time.UTC)
	user := mustCreateProjectOperatorUser(t, ctx, store, "process-"+testName+"@example.com", "Process Tester")
	return newProcessDaemonFixtureInStore(t, ctx, store, user.ID, testName, now)
}

func newProcessDaemonFixtureInStore(
	t *testing.T,
	ctx context.Context,
	store *Store,
	userID uuid.UUID,
	testName string,
	now time.Time,
) processDaemonFixture {
	t.Helper()
	createdMachine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Test machine " + testID("machine-display-"+testName).String(),
		IdempotencyKey: "idem-machine-" + testName,
	})
	require.NoError(t, err, "create machine")
	grant, machine, err := store.Execution().CreateProjectMachineGrant(
		ctx,
		executionstore.CreateProjectMachineGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachineID:      createdMachine.ID,
			IdempotencyKey: "idem-grant-" + testName,
		},
	)
	require.NoError(t, err, "create project machine grant")
	token, err := store.Execution().CreateBYOMachineDaemonToken(ctx, executionstore.CreateBYOMachineDaemonTokenInput{
		OrgID:     testOrgID,
		MachineID: createdMachine.ID,
		Name:      "daemon",
	})
	require.NoError(t, err, "create daemon token")
	daemonID := testID("daemon-" + testName)
	runtime, err := store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            createdMachine.OrgID,
		MachineID:        createdMachine.ID,
		DaemonTokenID:    token.Record.ID,
		DaemonInstanceID: daemonID,
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "register daemon runtime")
	agentID := mustCreateAgent(t, ctx, store)
	binding, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               agentID,
			ProjectMachineGrantID: grant.ID,
			BindingKind:           "explicit",
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err, "bind agent machine")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agentID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	return processDaemonFixture{
		Store:     store,
		OrgID:     machine.OrgID,
		AgentID:   agentID,
		MachineID: machine.ID,
		BindingID: binding.ID,
		TokenID:   token.Record.ID,
		RuntimeID: runtime.ID,
		DaemonID:  daemonID,
		UserID:    userID,
		Lock:      lock,
		GrantID:   grant.ID,
		Now:       now,
	}
}

func newProcessMachineFixtureWithoutDaemonRuntime(
	t *testing.T,
	ctx context.Context,
	testName string,
) processDaemonFixture {
	t.Helper()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool)
	now := time.Date(2026, 5, 17, 10, 0, 0, 0, time.UTC)
	user := mustCreateProjectOperatorUser(t, ctx, store, "process-"+testName+"@example.com", "Process Tester")
	createdMachine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Test machine " + testID("machine-display-"+testName).String(),
		IdempotencyKey: "idem-machine-" + testName,
	})
	require.NoError(t, err, "create machine")
	grant, machine, err := store.Execution().CreateProjectMachineGrant(
		ctx,
		executionstore.CreateProjectMachineGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachineID:      createdMachine.ID,
			IdempotencyKey: "idem-grant-" + testName,
		},
	)
	require.NoError(t, err, "create project machine grant")
	agentID := mustCreateAgent(t, ctx, store)
	binding, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               agentID,
			ProjectMachineGrantID: grant.ID,
			BindingKind:           "explicit",
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err, "bind agent machine")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agentID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	return processDaemonFixture{
		Store:     store,
		OrgID:     machine.OrgID,
		AgentID:   agentID,
		MachineID: machine.ID,
		BindingID: binding.ID,
		UserID:    user.ID,
		Lock:      lock,
		GrantID:   grant.ID,
		Now:       now,
	}
}

func expireDaemonRuntimeForTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
) time.Time {
	t.Helper()
	return expireDaemonRuntimeLeaseForTest(t, ctx, fixture.Store, fixture.OrgID, fixture.MachineID, fixture.RuntimeID)
}

func expireDaemonRuntimeLeaseForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	orgID, machineID, runtimeID uuid.UUID,
) time.Time {
	t.Helper()
	var leaseExpiresAt time.Time
	require.NoError(t, store.pool.QueryRow(ctx, `
		UPDATE daemon_runtimes
		SET last_seen_at = statement_timestamp(),
		    lease_expires_at = statement_timestamp() + interval '1 millisecond',
		    updated_at = statement_timestamp()
		WHERE org_id = $1
		  AND machine_id = $2
		  AND id = $3
		  AND state = 'active'
		RETURNING lease_expires_at
	`, orgID, machineID, runtimeID).Scan(&leaseExpiresAt), "shorten daemon runtime lease")
	waitForDatabaseTime(t, ctx, store.pool, leaseExpiresAt)
	return leaseExpiresAt
}

func assertMachineState(
	t *testing.T,
	ctx context.Context,
	store *Store,
	machineID uuid.UUID,
	lifecycleState executionstore.MachineLifecycleState,
	connectionState executionstore.MachineConnectionState,
) {
	t.Helper()
	machine, err := store.Execution().GetMachine(ctx, testOrgID, machineID)
	require.NoError(t, err, "get machine")
	require.Equal(t, lifecycleState, machine.LifecycleState, "machine state")
	require.Equal(t, connectionState, machine.ConnectionState, "machine state")
}

func assertMachineObservedPlatform(
	t *testing.T,
	ctx context.Context,
	store *Store,
	machineID uuid.UUID,
	osName, arch string,
) {
	t.Helper()
	machine, err := store.Execution().GetMachine(ctx, testOrgID, machineID)
	require.NoError(t, err, "get machine")
	var metadata struct {
		ObservedPlatform string `json:"observed_platform"`
	}
	require.NoError(t, json.Unmarshal(machine.Metadata, &metadata), "parse machine metadata")
	require.Equal(t, osName+"/"+arch, metadata.ObservedPlatform, "observed platform want %s/%s", osName, arch)
}

func createToolCallForProcessActionTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	testName string,
) uuid.UUID {
	return createToolCallForProcessTest(t, ctx, fixture, testName, "read_process")
}

func createToolCallForProcessTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	testName string,
	toolName string,
) uuid.UUID {
	return createToolCallForProcessTestWithPermission(t, ctx, fixture, testName, toolName, true)
}

func claimToolCallForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	agentID, toolCallID, runtimeLockID uuid.UUID,
	retainRuntimeOwnership bool,
) executionstore.ToolCallRecord {
	t.Helper()
	_, err := store.Execution().ExecuteToolCall(
		ctx,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       agentID,
			ToolCallID:    toolCallID,
			RuntimeLockID: runtimeLockID,
		},
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			if !retainRuntimeOwnership {
				return nil, errors.New("test tool call claim requires runtime ownership")
			}
			return executionstore.StartToolCallAsync(), nil
		},
	)
	require.NoError(t, err, "claim tool call")
	record, err := store.Execution().GetToolCall(ctx, testProjectID, agentID, toolCallID)
	require.NoError(t, err, "load claimed tool call")
	return record
}

func createToolCallForProcessTestWithPermission(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	testName string,
	toolName string,
	allowed bool,
) uuid.UUID {
	return createTypedToolCallForProcessTest(t, ctx, fixture, testName, toolName, toolcatalog.ToolTypeBuiltIn, allowed)
}

type processToolCallBatchItem struct {
	TestName string
	ToolName string
	ToolType string
	Allowed  bool
	Input    json.RawMessage
}

func builtInProcessToolCallBatchItem(testName, toolName string) processToolCallBatchItem {
	return processToolCallBatchItem{
		TestName: testName,
		ToolName: toolName,
		ToolType: toolcatalog.ToolTypeBuiltIn,
		Allowed:  true,
	}
}

func customProcessToolCallBatchItem(testName, toolName string) processToolCallBatchItem {
	return processToolCallBatchItem{
		TestName: testName,
		ToolName: toolName,
		ToolType: toolcatalog.ToolTypeCustom,
		Allowed:  true,
	}
}

func createTypedToolCallForProcessTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	testName string,
	toolName string,
	toolType string,
	allowed bool,
) uuid.UUID {
	t.Helper()
	toolCallIDs := createToolCallBatchForProcessTest(t, ctx, fixture, testName,
		[]processToolCallBatchItem{{TestName: testName, ToolName: toolName, ToolType: toolType, Allowed: allowed}})
	return toolCallIDs[0]
}

func createToolCallBatchForProcessTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	batchName string,
	items []processToolCallBatchItem,
) []uuid.UUID {
	t.Helper()
	require.NotEmpty(t, batchName, "process tool-call batch name is required")
	require.NotEqual(t, 0, len(items), "process tool-call batch must contain at least one proposal")
	var sourceID, contextID uuid.UUID
	err := fixture.Store.pool.QueryRow(ctx,
		`SELECT event.id,output.model_call_context_id FROM agent_execution_state head JOIN model_outputs output ON output.agent_id=head.agent_id AND output.id=head.pending_tool_output_id JOIN agent_events event ON event.agent_id=output.agent_id AND event.model_output_id=output.id WHERE head.agent_id=$1 AND head.incomplete_tools`,
		fixture.AgentID).
		Scan(&sourceID, &contextID)
	if err == nil {
		ids := make([]uuid.UUID, 0, len(items))
		for _, item := range items {
			raw := item.Input
			if len(raw) == 0 {
				raw = json.RawMessage(`{}`)
			}
			call, err := insertToolCallForTest(ctx, fixture.Store, toolCallFixtureInput{
				ProjectID:          testProjectID,
				AgentID:            fixture.AgentID,
				SourceEventID:      sourceID,
				ModelCallContextID: contextID,
				RuntimeLockID:      fixture.Lock.ID,
				ProviderCallID:     "call_" + item.TestName,
				Name:               item.ToolName,
				Input:              raw,
				Type:               item.ToolType,
			})
			require.NoError(t, err)
			if item.Allowed {
				_, err = fixture.Store.Execution().
					MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{ProjectID: testProjectID,
						AgentID:       fixture.AgentID,
						ID:            call.ID,
						RuntimeLockID: fixture.Lock.ID})
				require.NoError(t, err)
			}
			ids = append(ids, call.ID)
		}
		return ids
	}
	require.ErrorIs(t, err, pgx.ErrNoRows)
	_, _, _, err = fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        fixture.AgentID,
		Actor:          mustOmnaraActorParams(t, fixture.UserID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"seed tool call"}]`),
		IdempotencyKey: "process-tool-input-" + batchName,
		DeliveryMode:   executionstore.DeliveryModeSteering,
	})
	require.NoError(t, err, "create source agent input")
	admitted, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
		fixture.Lock.ID)
	sourceInputs := 0
	openingInputIDs := make([]uuid.UUID, 0, len(admitted.Inputs))
	for _, admittedInput := range admitted.Inputs {
		openingInputIDs = append(openingInputIDs, admittedInput.ID)
		if admittedInput.IdempotencyScope != "process_notification" {
			sourceInputs++
		}
	}
	require.True(t, found, "admit source agent input admitted=%+v", admitted)
	require.Equal(t, 1, sourceInputs, "admit source agent input admitted=%+v", admitted)
	prepared1, err := fixture.Store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID:       testProjectID,
			AgentID:         fixture.AgentID,
			RuntimeLockID:   fixture.Lock.ID,
			OpeningInputIDs: openingInputIDs,
		})
	claim := prepared1.Claim

	require.NoError(t, err, "claim model call context")
	providerModelSlug := modelProviderSlugForContext(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
		claim.Context.ID)
	bindings := make([]executionstore.ToolCallBindingInput, 0, len(items))
	responseParts := make([]modelenvelope.ResponsePart, 0, len(items))
	seenTestNames := make(map[string]struct{}, len(items))
	for _, item := range items {
		if item.TestName == "" || item.ToolName == "" || item.ToolType == "" {
			t.Fatalf("invalid process tool-call batch item: %+v", item)
		}
		_, exists := seenTestNames[item.TestName]
		require.False(t, exists, "duplicate process tool-call batch item name %q", item.TestName)
		seenTestNames[item.TestName] = struct{}{}
		providerCallID := "call_" + item.TestName
		toolInput := item.Input
		if len(toolInput) == 0 {
			toolInput = json.RawMessage(`{}`)
		}
		bindings = append(bindings, executionstore.ToolCallBindingInput{
			ProviderCallID: providerCallID,
			Type:           item.ToolType,
		})
		responseParts = append(responseParts, modelenvelope.ResponsePart{
			Type:           "tool_call",
			ProviderCallID: providerCallID,
			ToolName:       item.ToolName,
			ToolInput:      toolInput,
		})
	}
	_, toolCalls, err := fixture.Store.Execution().RecordToolCallSourceAndCompleteContext(
		ctx,
		executionstore.RecordToolCallSourceAndCompleteContextInput{
			ProjectID:          testProjectID,
			AgentID:            fixture.AgentID,
			RuntimeLockID:      fixture.Lock.ID,
			ModelCallContextID: claim.Context.ID,
			ProviderResponse: modelenvelope.ResponseEnvelope{
				RequestedProviderModelSlug: providerModelSlug,
				ServedProviderModelSlug:    providerModelSlug,
				APIFormat:                  modelprotocol.APIFormatOpenAIResponses,
				APIVariant:                 modelprotocol.APIVariantDefault,
				Normalized: modelenvelope.ResponseNormalized{
					ID:         "resp_" + batchName,
					Content:    responseParts,
					StopReason: modelenvelope.StopReasonToolUse,
				},
			},
			ToolCallBindings: bindings,
		},
	)
	require.NoError(t, err, "record tool call proposal")
	require.Len(t, toolCalls, len(items), "recorded tool calls")
	toolCallsByProviderID := make(map[string]executionstore.ToolCallRecord, len(toolCalls))
	for _, toolCall := range toolCalls {
		toolCallsByProviderID[toolCall.ProviderCallID] = toolCall
	}
	toolCallIDs := make([]uuid.UUID, len(items))
	for index, item := range items {
		providerCallID := "call_" + item.TestName
		toolCall, found := toolCallsByProviderID[providerCallID]
		require.True(t, found, "recorded tool calls = %+v, missing provider call %q", toolCalls, providerCallID)
		toolCallIDs[index] = toolCall.ID
		if !item.Allowed {
			continue
		}
		_, err := fixture.Store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ID:            toolCall.ID,
			RuntimeLockID: fixture.Lock.ID,
		})
		require.NoError(t, err, "mark test tool call %q", item.TestName)
	}
	return toolCallIDs
}

func modelContextIDForProcessToolCallTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	toolCallID uuid.UUID,
) uuid.UUID {
	t.Helper()
	var modelContextID uuid.UUID
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT model_call_context_id
FROM tool_call_read_projection
WHERE project_id = $1 AND agent_id = $2 AND id = $3
`, testProjectID, fixture.AgentID, toolCallID).Scan(&modelContextID), "load tool call model context")
	return modelContextID
}

func turnIDForProcessToolCallTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	toolCallID uuid.UUID,
) uuid.UUID {
	t.Helper()
	var turnID uuid.UUID
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT turn_id
FROM tool_call_read_projection tool_call
WHERE tool_call.project_id = $1 AND tool_call.agent_id = $2 AND tool_call.id = $3
`, testProjectID, fixture.AgentID, toolCallID).Scan(&turnID), "load tool call turn")
	return turnID
}

func openingInputAndWatermarkForProcessToolCallTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	toolCallID uuid.UUID,
) (uuid.UUID, int64) {
	t.Helper()
	var inputID uuid.UUID
	var watermark int64
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT opening_event.agent_input_id, event.sequence
FROM tool_call_read_projection tool_call
JOIN model_call_contexts context ON context.agent_id = tool_call.agent_id
  AND context.id = tool_call.model_call_context_id
JOIN agent_events opening_event ON opening_event.agent_id = context.agent_id
  AND opening_event.turn_id = tool_call.turn_id
  AND opening_event.is_opening_event
  AND opening_event.event_kind = 'agent_input'
  AND opening_event.agent_input_id IS NOT NULL
JOIN tool_call_results result ON result.agent_id = tool_call.agent_id
  AND result.tool_call_id = tool_call.id
JOIN agent_events event ON event.agent_id = result.agent_id
  AND event.tool_call_result_id = result.id
WHERE tool_call.project_id = $1 AND tool_call.agent_id = $2 AND tool_call.id = $3
`, testProjectID, fixture.AgentID, toolCallID).Scan(&inputID, &watermark), "load tool call opening input and watermark")
	return inputID, watermark
}

func appendStopEventForProcessTest(t *testing.T, ctx context.Context, fixture processDaemonFixture) {
	t.Helper()
	_, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		Actor:     fixture.omnaraProducer(t),
	})
	require.NoError(t, err, "cancel agent")
}

func acceptDaemonProcessForTest(
	ctx context.Context,
	store *Store,
	orgID, machineID, runtimeID, processID uuid.UUID,
) (executionstore.DaemonProcessOffer, bool, error) {
	authority, err := daemonRuntimeAuthorityForTest(ctx, store, orgID, machineID, runtimeID)
	if err != nil {
		return executionstore.DaemonProcessOffer{}, false, err
	}
	offers, err := store.Execution().ListDaemonProcessOffers(ctx,
		executionstore.DaemonWorkInput{Authority: authority, Limit: 32})
	if err != nil {
		return executionstore.DaemonProcessOffer{}, false, err
	}
	for _, offer := range offers {
		if processID != uuid.Nil && offer.Process.ID != processID {
			continue
		}
		return store.Execution().AcceptDaemonProcess(ctx,
			executionstore.AcceptDaemonProcessInput{Authority: authority, ProcessID: offer.Process.ID})
	}
	return executionstore.DaemonProcessOffer{}, false, nil
}

func acceptDaemonProcessActionForTest(
	ctx context.Context,
	store *Store,
	orgID, machineID, runtimeID, processID, actionID uuid.UUID,
) (executionstore.ProcessActionRecord, bool, error) {
	authority, err := daemonRuntimeAuthorityForTest(ctx, store, orgID, machineID, runtimeID)
	if err != nil {
		return executionstore.ProcessActionRecord{}, false, err
	}
	offers, err := store.Execution().ListDaemonProcessActionOffers(ctx,
		executionstore.DaemonWorkInput{Authority: authority, Limit: 32})
	if err != nil {
		return executionstore.ProcessActionRecord{}, false, err
	}
	for _, offer := range offers {
		if processID != uuid.Nil && offer.ProcessID != processID {
			continue
		}
		if actionID != uuid.Nil && offer.ID != actionID {
			continue
		}
		grant, found, err := store.Execution().AcceptDaemonProcessAction(
			ctx,
			executionstore.AcceptDaemonProcessActionInput{
				Authority: authority,
				ProcessID: offer.ProcessID,
				ID:        offer.ID,
			},
		)
		return grant.Action, found, err
	}
	return executionstore.ProcessActionRecord{}, false, nil
}

func daemonRuntimeAuthorityForTest(
	ctx context.Context,
	store *Store,
	orgID, machineID, runtimeID uuid.UUID,
) (executionstore.DaemonRuntimeAuthority, error) {
	var tokenID uuid.UUID
	err := store.pool.QueryRow(ctx,
		`SELECT daemon_token_id FROM daemon_runtimes WHERE org_id = $1 AND machine_id = $2 AND id = $3`, orgID,
		machineID, runtimeID).Scan(&tokenID)
	if err != nil {
		return executionstore.DaemonRuntimeAuthority{}, fmt.Errorf("load daemon runtime authority: %w", err)
	}
	return executionstore.DaemonRuntimeAuthority{
		OrgID:           orgID,
		MachineID:       machineID,
		DaemonRuntimeID: runtimeID,
		DaemonTokenID:   tokenID,
	}, nil
}

type terminalProcessActionTestInput struct {
	Name     string
	ToolName string
	Kind     executionstore.ProcessActionKind
	Accepted bool
}

type terminalProcessActionTestResult struct {
	Process    executionstore.ProcessRecord
	Action     executionstore.ProcessActionRecord
	ToolCallID uuid.UUID
}

func createTerminalProcessActionForLifecycleTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	name, toolName string,
	kind executionstore.ProcessActionKind,
	accepted bool,
) (executionstore.ProcessRecord, executionstore.ProcessActionRecord, uuid.UUID) {
	t.Helper()
	result := createTerminalProcessActionsForLifecycleTest(t, ctx, fixture,
		[]terminalProcessActionTestInput{{Name: name, ToolName: toolName, Kind: kind, Accepted: accepted}})[0]
	return result.Process, result.Action, result.ToolCallID
}

func createTerminalProcessActionsForLifecycleTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	inputs []terminalProcessActionTestInput,
) []terminalProcessActionTestResult {
	t.Helper()
	require.NotEqual(t, 0, len(inputs), "terminal process action fixtures require at least one input")
	items := make([]processToolCallBatchItem, 0, len(inputs)*2)
	for _, input := range inputs {
		items = append(items, builtInProcessToolCallBatchItem(input.Name+"_process", "run_command"),
			builtInProcessToolCallBatchItem(input.Name+"_action", input.ToolName))
	}
	toolCallIDs := createToolCallBatchForProcessTest(t, ctx, fixture, inputs[0].Name+"_terminal_actions", items)
	results := make([]terminalProcessActionTestResult, 0, len(inputs))
	for index, input := range inputs {
		offset := time.Duration(index) * time.Millisecond
		process, err := startProcessForTest(
			ctx,
			fixture.Store,
			executionstore.ExecuteToolCallInput{
				ProjectID:     testProjectID,
				AgentID:       fixture.AgentID,
				ToolCallID:    toolCallIDs[index*2],
				RuntimeLockID: fixture.Lock.ID,
			},
			executionstore.CreateProcessInput{
				ExecutionSpec:         processcmd.ForShell("cat", "sh", ""),
				AgentMachineBindingID: fixture.BindingID,
				Cwd:                   "/work",
			},
		)
		require.NoError(t, err, "start process for %s action", input.Kind)
		if _, found, err := acceptDaemonProcessForTest(ctx, fixture.Store, fixture.OrgID, fixture.MachineID,
			fixture.RuntimeID, process.ID); err != nil || !found {
			t.Fatalf("accept process for %s action found=%t err=%v", input.Kind, found, err)
		}
		started, err := fixture.Store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
			Authority:       fixture.authority(),
			ProjectID:       testProjectID,
			AgentID:         fixture.AgentID,
			ID:              process.ID,
			SourceStartedAt: fixture.Now.Add(2*time.Second + offset),
		})
		require.NoError(t, err, "mark process started for %s action", input.Kind)
		require.True(t, started.ToolResultCommitted, "process start for %s action did not commit its tool result", input.Kind)
		process = started.Process
		actionToolCallID := toolCallIDs[index*2+1]
		action, err := createProcessActionForTest(
			ctx,
			fixture.Store,
			executionstore.ExecuteToolCallInput{
				ProjectID:     testProjectID,
				AgentID:       fixture.AgentID,
				ToolCallID:    actionToolCallID,
				RuntimeLockID: fixture.Lock.ID,
			},
			executionstore.CreateProcessActionInput{
				ProcessID:  process.ID,
				ActionKind: input.Kind,
				Payload:    json.RawMessage(`{}`),
			},
		)
		require.NoError(t, err, "create %s action", input.Kind)
		if input.Accepted {
			if _, found, err := acceptDaemonProcessActionForTest(ctx, fixture.Store, fixture.OrgID, fixture.MachineID,
				fixture.RuntimeID, process.ID, action.ID); err != nil || !found {
				t.Fatalf("accept %s action found=%t err=%v", input.Kind, found, err)
			}
		}
		exitCode := 0
		_, err = fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
			Authority:     fixture.authority(),
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ID:            process.ID,
			State:         executionstore.ProcessStateExited,
			ExitCode:      &exitCode,
			SourceEndedAt: fixture.Now.Add(5*time.Second + offset),
		})
		require.NoError(t, err, "complete process with %s", input.Kind)
		results = append(results, terminalProcessActionTestResult{
			Process:    process,
			Action:     action,
			ToolCallID: actionToolCallID,
		})
	}
	return results
}

func markProcessStartedForTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	process executionstore.ProcessRecord,
	at time.Time,
) {
	t.Helper()
	_, err := fixture.Store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		Authority:       fixture.authority(),
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		SourceStartedAt: at,
	})
	require.NoError(t, err, "mark process started")
}

func machineUnreachableRecheckForTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	fallbackAt time.Time,
) bool {
	t.Helper()
	tx, err := fixture.Store.pool.BeginTx(ctx, pgx.TxOptions{})
	require.NoError(t, err, "begin machine-unreachable recheck tx")
	defer func() { _ = tx.Rollback(ctx) }()
	got, err := executionstore.IntegrationMachineStillUnreachableForToolExpiryTx(ctx, dbsqlc.New(tx), fixture.OrgID,
		fixture.MachineID, fallbackAt, 0)
	require.NoError(t, err, "machine-unreachable recheck")
	return got
}

func forceToolCallResultForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	projectID, agentID, toolCallID uuid.UUID,
	outcome executionstore.ToolResultOutcome,
	result json.RawMessage,
) {
	t.Helper()
	parts, err := executionstore.ToolResultContentParts(result)
	require.NoError(t, err, "forced tool result content parts")
	tx, err := store.pool.BeginTx(ctx, pgx.TxOptions{})
	require.NoError(t, err, "begin forced tool completion")
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `
UPDATE tool_calls
SET state = 'completed',
    runtime_lock_id = NULL
FROM agents agent
WHERE agent.project_id = $1
  AND agent.id = tool_calls.agent_id
  AND tool_calls.agent_id = $2
  AND tool_calls.id = $3
  AND tool_calls.state <> 'completed'
`, projectID, agentID, toolCallID)
	require.NoError(t, err, "force tool call completed")
	record, err := executionstore.IntegrationGetToolCallTx(ctx, tx, projectID, agentID, toolCallID)
	require.NoError(t, err, "load forced tool call")
	record.Outcome = outcome
	record.ResultContentParts = parts
	_, err = executionstore.IntegrationAppendToolResultEventTx(ctx, notifications.NewTxNotifications(), tx, record)
	require.NoError(t, err, "append forced tool result event")
	require.NoError(t, tx.Commit(ctx), "commit forced tool completion")
	require.NoError(t, store.Execution().RepairExecutionForTest(ctx, projectID, agentID))

}

func cancelToolCallForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	agentID, toolCallID uuid.UUID,
) {
	t.Helper()
	forceToolCallResultForTest(t, ctx, store, testProjectID, agentID, toolCallID,
		executionstore.ToolResultOutcomeCanceled, json.RawMessage(`{"reason":"tool call canceled by test"}`))
}

func assertProcessActionToolResultUsesPublicIDs(
	t *testing.T,
	store *Store,
	agentID uuid.UUID,
	turnID uuid.UUID,
	toolCallID uuid.UUID,
	processID uuid.UUID,
	actionID uuid.UUID,
) {
	t.Helper()
	processPublicID, err := publicid.Encode(publicid.KindProcess, processID)
	require.NoError(t, err, "encode process id")
	actionPublicID, err := publicid.Encode(publicid.KindProcessAction, actionID)
	require.NoError(t, err, "encode process action id")
	toolCall := completedToolCallForTest(t, store, agentID, turnID, toolCallID)
	body := string(toolCall.ResultContentParts)
	require.Contains(t, body, processPublicID, "tool result must expose the public process id and not the action id")
	require.NotContains(t, body, actionPublicID, "tool result must expose the public process id and not the action id")
	require.NotContains(t, body, processID.String(), "tool result leaked raw UUIDs")
	require.NotContains(t, body, actionID.String(), "tool result leaked raw UUIDs")
}

func assertCompletedToolCallWithResult(
	t *testing.T,
	store *Store,
	agentID uuid.UUID,
	toolCall executionstore.ToolCallRecord,
	reason string,
) {
	t.Helper()
	if toolCall.State != "completed" || toolCall.CompletedAt == nil {
		t.Fatalf("tool call should be completed before checking terminal result: %+v", toolCall)
	}
	result, found, err := store.Execution().GetToolCallResultAuthorityByToolCall(context.Background(), testProjectID,
		agentID, toolCall.ID)
	require.NoError(t, err, "get tool call result")
	require.True(t, found, "completed tool call has no result authority: %+v", toolCall)
	require.Equal(t, toolCall.Outcome, result.Outcome, "tool result outcome")
	if reason != "" {
		completed := completedToolCallForTest(t, store, agentID, toolCall.TurnID, toolCall.ID)
		require.Contains(t, string(completed.ResultContentParts), reason,
			"typed tool call result body missing %q: %s", reason, completed.ResultContentParts)
	}
}

func assertCompletedProcessActionResult(
	t *testing.T,
	store *Store,
	agentID uuid.UUID,
	toolCall executionstore.ToolCallRecord,
	wantState executionstore.ProcessActionState,
) {
	t.Helper()
	assertCompletedToolCallWithResult(t, store, agentID, toolCall, "")
	completed := completedToolCallForTest(t, store, agentID, toolCall.TurnID, toolCall.ID)
	var parts []struct {
		Type  string `json:"type"`
		Value struct {
			State executionstore.ProcessActionState `json:"state"`
		} `json:"value"`
	}
	require.NoError(t, json.Unmarshal(completed.ResultContentParts, &parts),
		"unmarshal process action result parts body=%s", completed.ResultContentParts)
	for _, part := range parts {
		if part.Type != "structured_data" {
			continue
		}
		require.Equal(t, wantState, part.Value.State, "process action result state body=%s", completed.ResultContentParts)
		return
	}
	t.Fatalf("process action result missing structured_data body=%s", completed.ResultContentParts)
}

func completedToolCallForTest(
	t *testing.T,
	store *Store,
	agentID uuid.UUID,
	turnID uuid.UUID,
	toolCallID uuid.UUID,
) executionstore.ToolCallRecord {
	t.Helper()
	completed, err := store.Execution().ListCompletedToolCallsForTurn(context.Background(), testProjectID, agentID,
		turnID)
	require.NoError(t, err, "list completed tool calls for turn")
	for _, record := range completed {
		if record.ID == toolCallID {
			return record
		}
	}
	t.Fatalf("completed tool call %s not found in turn %s; completed=%+v", toolCallID, turnID, completed)
	return executionstore.ToolCallRecord{}
}

func (fixture processDaemonFixture) mustStartShellProcess(
	t *testing.T,
	ctx context.Context,
	toolCallID uuid.UUID,
	command string,
) executionstore.ProcessRecord {
	t.Helper()
	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    toolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell(command, "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process")
	return process
}

func (fixture processDaemonFixture) mustAcceptProcess(
	t *testing.T,
	ctx context.Context,
	processID uuid.UUID,
) executionstore.DaemonProcessOffer {
	t.Helper()
	offer, found, err := acceptDaemonProcessForTest(ctx, fixture.Store, fixture.OrgID, fixture.MachineID,
		fixture.RuntimeID, processID)
	require.NoError(t, err, "accept process found")
	require.True(t, found, "accept process found")
	return offer
}

func (fixture processDaemonFixture) mustCreateProcessAction(
	t *testing.T,
	ctx context.Context,
	toolCallID, processID uuid.UUID,
	kind executionstore.ProcessActionKind,
	payload json.RawMessage,
) executionstore.ProcessActionRecord {
	t.Helper()
	action, err := createProcessActionForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    toolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessActionInput{ProcessID: processID, ActionKind: kind, Payload: payload})
	require.NoError(t, err, "create %s process action", kind)
	return action
}

func (fixture processDaemonFixture) mustAcceptProcessAction(
	t *testing.T,
	ctx context.Context,
	processID, actionID uuid.UUID,
) executionstore.ProcessActionRecord {
	t.Helper()
	action, found, err := acceptDaemonProcessActionForTest(ctx, fixture.Store, fixture.OrgID, fixture.MachineID,
		fixture.RuntimeID, processID, actionID)
	require.NoError(t, err, "accept process action found")
	require.True(t, found, "accept process action found")
	return action
}

func (fixture processDaemonFixture) mustMarkProcessStarted(
	t *testing.T,
	ctx context.Context,
	processID uuid.UUID,
	startedAt time.Time,
) {
	t.Helper()
	_, err := fixture.Store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              processID,
		Authority:       fixture.authority(),
		SourceStartedAt: startedAt,
	})
	require.NoError(t, err, "mark process started")
}

func (fixture processDaemonFixture) mustCompleteProcess(
	t *testing.T,
	ctx context.Context,
	processID uuid.UUID,
	state executionstore.ProcessState,
	exitCode *int,
	result json.RawMessage,
	endedAt time.Time,
) {
	t.Helper()
	_, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID, ID: processID, Authority: fixture.authority(),
		State: state, ExitCode: exitCode, Result: result, SourceEndedAt: endedAt,
	})
	require.NoError(t, err, "complete daemon process")
}
