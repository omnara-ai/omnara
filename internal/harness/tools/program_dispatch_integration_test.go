//go:build integration

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omnara-ai/omnara/internal/mcp"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/memorystore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

type programToolFixture struct {
	integrationToolFixture
	ProcessID uuid.UUID
	ParentID  uuid.UUID
	Authority executionstore.DaemonRuntimeAuthority
}

func newProgramToolFixture(t *testing.T, ctx context.Context, label string, withMCP bool) programToolFixture {
	t.Helper()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, label, toolFixtureOptions{
		withMCP: withMCP, mcpDeferred: true, withMemory: true, withMachine: true,
		extraTools: "  storage_list: {}\n" +
			"  storage_read:\n    deferred: true\n    permission: {mode: always_ask}\n" +
			"  storage_search:\n    deferred: true\n    permission: {mode: always_deny}\n" +
			"  storage_write: {deferred: true}\n",
		extraYAML: "code_mode:\n  enabled: true\n",
	})
	execution := fixture.Store.Execution()
	if withMCP {
		markIntegrationMCPConnectionReady(t, ctx, fixture)
	}
	call := fixture.recordToolCall(t, ctx, "call_program_parent", toolcatalog.ToolNameRunCommand,
		`{"command":"sleep 60"}`, fixture.Now.Add(time.Second))
	parentID := fixture.toolCallID(t, ctx, call.ID)
	var bindingID uuid.UUID
	require.NoError(t, fixture.Pool.QueryRow(ctx,
		`SELECT id FROM agent_machine_bindings WHERE agent_id = $1`, fixture.Agent.ID).Scan(&bindingID))
	process, err := storagetest.StartProcessForToolCall(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID: toolsTestProjectID, AgentID: fixture.Agent.ID, ToolCallID: parentID, RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec: processcmd.ForShell("sleep 60", "sh", "pipe"), AgentMachineBindingID: bindingID, Cwd: "/work",
	})
	require.NoError(t, err)
	authority := executionstore.DaemonRuntimeAuthority{OrgID: toolsTestOrgID, MachineID: fixture.Machine.MachineID,
		DaemonRuntimeID: fixture.Machine.RuntimeID, DaemonTokenID: fixture.Machine.DaemonTokenID}
	_, found, err := execution.AcceptDaemonProcess(ctx, executionstore.AcceptDaemonProcessInput{
		Authority: authority, ProcessID: process.ID})
	require.NoError(t, err)
	require.True(t, found)
	_, err = execution.MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		ProjectID: toolsTestProjectID, AgentID: fixture.Agent.ID, ID: process.ID, Authority: authority,
		SourceStartedAt: fixture.Now.Add(2 * time.Second)})
	require.NoError(t, err)
	scope, found, err := execution.GetDaemonProgramToolScope(ctx, toolsTestOrgID, fixture.Machine.MachineID, process.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, process.ID, scope.ProcessID)
	return programToolFixture{integrationToolFixture: fixture, ProcessID: process.ID, ParentID: parentID,
		Authority: authority}
}

func (f programToolFixture) create(
	t *testing.T, ctx context.Context, key, name, input string,
) executionstore.ProgramToolCallRecord {
	t.Helper()
	toolType := toolcatalog.ToolTypeBuiltIn
	if toolcatalog.IsMCPRuntimeToolName(name) {
		toolType = toolcatalog.ToolTypeMCP
	}
	record, err := f.Store.Execution().CreateProgramToolCall(ctx, executionstore.CreateProgramToolCallInput{
		ProjectID: toolsTestProjectID, AgentID: f.Agent.ID, ProcessID: f.ProcessID, Key: programKey(key), Name: name,
		Type: toolType, Input: json.RawMessage(input)})
	require.NoError(t, err)
	return record
}

func (f programToolFixture) claim(
	t *testing.T, ctx context.Context, id uuid.UUID, phase executionstore.ProgramToolCallPhase,
) executionstore.ProgramToolCallClaim {
	t.Helper()
	claim, found, err := f.Store.Execution().ClaimProgramToolCall(ctx, executionstore.ProgramToolCallRef{
		ProjectID: toolsTestProjectID, AgentID: f.Agent.ID, ProcessID: f.ProcessID, ToolCallID: id,
		ClaimID: uuid.New()}, time.Minute)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, phase, claim.Phase)
	return claim
}

func (f programToolFixture) run(
	t *testing.T, ctx context.Context, executor Executor, claim executionstore.ProgramToolCallClaim,
) string {
	t.Helper()
	scope := NewAsyncExecutionScope(nil)
	report, err := executor.RunProgramToolCall(WithAsyncExecutionScope(ctx, scope), claim, time.Minute)
	require.NoError(t, err)
	settleIntegrationAsyncDispatch(t, scope)
	require.NoError(t, scope.Err())
	result, _ := report.Result()
	return result
}

func (f programToolFixture) get(t *testing.T, ctx context.Context, id uuid.UUID) executionstore.ProgramToolCallRecord {
	t.Helper()
	record, found, err := f.Store.Execution().GetProgramToolCall(ctx, toolsTestProjectID, f.Agent.ID, f.ProcessID, id)
	require.NoError(t, err)
	require.True(t, found)
	return record
}

func TestProgramToolCallsRunUnderPermissionModes(t *testing.T) {
	ctx := t.Context()
	fixture := newProgramToolFixture(t, ctx, "program-permissions", false)
	executor := Executor{Store: fixture.Store}
	events := func() int {
		var count int
		require.NoError(t, fixture.Pool.QueryRow(ctx,
			`SELECT count(*) FROM agent_events WHERE agent_id = $1`, fixture.Agent.ID).Scan(&count))
		return count
	}
	eventsBefore := events()

	specs, _, err := AgentConfigToolSpecs(
		ctx, fixture.Store, toolsTestProjectID, fixture.Agent.ID, fixture.AgentConfig.ID)
	require.NoError(t, err)
	specs = modelcontext.ProgramCallableTools(specs)
	var names []string
	for _, spec := range specs {
		names = append(names, spec.Name)
	}
	require.ElementsMatch(t, []string{toolcatalog.ToolNameStorageList, toolcatalog.ToolNameStorageRead,
		toolcatalog.ToolNameStorageSearch}, names,
		"commands call the code-mode tools, deferred or not, and no others")
	search, err := ProgramToolSearch(specs, json.RawMessage(`{"pattern":".*"}`))
	require.NoError(t, err)
	require.Equal(t, 3, search.Total)
	require.Len(t, search.Tools, 3)
	outputSchemas := map[string]json.RawMessage{}
	for _, tool := range search.Tools {
		require.NotEmpty(t, tool.OutputSchema, tool.Name)
		outputSchemas[tool.Name] = tool.OutputSchema
	}
	search, err = ProgramToolSearch(specs, json.RawMessage(`{"pattern":"storage_l","max_results":1}`))
	require.NoError(t, err)
	require.Equal(t, toolcatalog.ToolNameStorageList, search.Tools[0].Name)
	_, err = ProgramToolSearch(specs, json.RawMessage(`{"pattern":"("}`))
	require.Error(t, err)

	list := fixture.create(t, ctx, "list", toolcatalog.ToolNameStorageList, `{"pattern":"/memory"}`)
	require.Equal(t, "succeeded",
		fixture.run(t, ctx, executor, fixture.claim(t, ctx, list.ID, executionstore.ProgramToolCallPhaseAuthorize)))
	listed := fixture.get(t, ctx, list.ID)
	require.Equal(t, executionstore.ToolCallStateCompleted, listed.State)
	require.Equal(t, executionstore.ToolResultOutcomeSucceeded, listed.Outcome)
	require.Contains(t, string(listed.ResultContentParts), `"/memory"`)
	requireMatchesOutputSchema(t, outputSchemas[toolcatalog.ToolNameStorageList],
		firstStructuredValue(t, listed.ResultContentParts))

	scope := memorystore.Scope{OrgID: toolsTestOrgID, ProjectID: toolsTestProjectID,
		Principal: toolsTestUserPrincipal(fixture.User.ID)}
	memory, err := fixture.Store.Memories().Resolve(ctx, toolsTestProjectID, "engineering")
	require.NoError(t, err)
	_, err = fixture.Store.Memories().Write(ctx, memorystore.WriteInput{Scope: scope, StoreID: memory.ID,
		Path: "notes.md", Content: []byte("program note")})
	require.NoError(t, err)
	read := fixture.create(t, ctx, "read", toolcatalog.ToolNameStorageRead,
		`{"path":"/memory/engineering/notes.md"}`)
	require.Equal(t, ProgramPhaseAwaitingApproval,
		fixture.run(t, ctx, executor, fixture.claim(t, ctx, read.ID, executionstore.ProgramToolCallPhaseAuthorize)))
	require.Equal(t, executionstore.ToolCallStateAwaitingPermission, fixture.get(t, ctx, read.ID).State)
	interaction := integrationToolInteraction(t, ctx, fixture.integrationToolFixture, read.ID,
		executionstore.AgentInteractionKindPermission)
	require.Contains(t, string(interaction.Request), toolcatalog.ToolNameStorageRead)
	approveToolPermissionForTest(t, ctx, fixture.Store.Execution(), interaction, fixture.User.ID)
	require.Equal(t, executionstore.ToolCallStateReady, fixture.get(t, ctx, read.ID).State)
	require.Equal(t, "succeeded",
		fixture.run(t, ctx, executor, fixture.claim(t, ctx, read.ID, executionstore.ProgramToolCallPhaseExecute)))
	readResult := fixture.get(t, ctx, read.ID)
	require.Equal(t, executionstore.ToolResultOutcomeSucceeded, readResult.Outcome)
	require.Contains(t, string(readResult.ResultContentParts), "program note")
	require.NotContains(t, string(readResult.ResultContentParts), `"digest"`, "hidden parts must be dropped")
	requireMatchesOutputSchema(t, outputSchemas[toolcatalog.ToolNameStorageRead],
		firstStructuredValue(t, readResult.ResultContentParts))

	stale := fixture.create(t, ctx, "stale-approval", toolcatalog.ToolNameStorageRead,
		`{"path":"/memory/engineering/notes.md"}`)
	fixture.run(t, ctx, executor, fixture.claim(t, ctx, stale.ID, executionstore.ProgramToolCallPhaseAuthorize))
	approveToolPermissionForTest(t, ctx, fixture.Store.Execution(), integrationToolInteraction(t, ctx,
		fixture.integrationToolFixture, stale.ID, executionstore.AgentInteractionKindPermission), fixture.User.ID)
	const askRead = "storage_read:\n    deferred: true\n    permission: {mode: always_ask}"
	require.Contains(t, fixture.AgentConfig.Source, askRead)
	denyingYAML := strings.Replace(fixture.AgentConfig.Source, askRead,
		"storage_read:\n    deferred: true\n    permission: {mode: always_deny}", 1)
	compiled := compileToolsAgentYAMLResolved(t, ctx, fixture.Store, fixture.User.ID, denyingYAML)
	denying, err := fixture.Store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID: toolsTestProjectID, Source: denyingYAML, SourceFormat: "yaml",
		ConfiguredModelID:  parseConfiguredModelID(t, compiled),
		CompiledDefinition: json.RawMessage(compiled.CanonicalJSON), EffectiveDefinitionHash: compiled.Hash})
	require.NoError(t, err)
	useConfig := func(id uuid.UUID) {
		t.Helper()
		_, err := fixture.Pool.Exec(ctx, `UPDATE agents SET current_config_id = $1 WHERE id = $2`, id, fixture.Agent.ID)
		require.NoError(t, err)
	}
	useConfig(denying.ID)
	require.Equal(t, "denied",
		fixture.run(t, ctx, executor, fixture.claim(t, ctx, stale.ID, executionstore.ProgramToolCallPhaseExecute)))
	staleResult := fixture.get(t, ctx, stale.ID)
	require.Equal(t, executionstore.ToolResultOutcomeDenied, staleResult.Outcome, string(staleResult.ResultContentParts))
	require.NotContains(t, string(staleResult.ResultContentParts), "program note")
	useConfig(fixture.AgentConfig.ID)

	searchCall := fixture.create(t, ctx, "search", toolcatalog.ToolNameStorageSearch,
		`{"path":"/memory/**","args":["-e","note"]}`)
	fixture.run(t, ctx, executor,
		fixture.claim(t, ctx, searchCall.ID, executionstore.ProgramToolCallPhaseAuthorize))
	denied := fixture.get(t, ctx, searchCall.ID)
	require.Equal(t, executionstore.ToolResultOutcomeDenied, denied.Outcome, string(denied.ResultContentParts))

	for _, name := range []string{toolcatalog.ToolNameWebSearch, toolcatalog.ToolNameStorageWrite} {
		forced := fixture.create(t, ctx, "forced-"+name, name, `{"query":"x"}`)
		fixture.run(t, ctx, executor, fixture.claim(t, ctx, forced.ID, executionstore.ProgramToolCallPhaseAuthorize))
		rejected := fixture.get(t, ctx, forced.ID)
		require.Equal(t, executionstore.ToolResultOutcomeFailed, rejected.Outcome, name)
		require.Contains(t, string(rejected.ResultContentParts), "not enabled", name)
	}

	broken := fixture.create(t, ctx, "internal-error", toolcatalog.ToolNameStorageList, `{}`)
	brokenClaim := fixture.claim(t, ctx, broken.ID, executionstore.ProgramToolCallPhaseAuthorize)
	brokenClaim.ModelCallContextID = uuid.New()
	_, err = executor.RunProgramToolCall(ctx, brokenClaim, time.Minute)
	require.ErrorContains(t, err, "model call context")
	failed := fixture.get(t, ctx, broken.ID)
	require.Equal(t, executionstore.ToolResultOutcomeFailed, failed.Outcome)
	require.Contains(t, string(failed.ResultContentParts), programToolCallInternalError)
	require.NotContains(t, string(failed.ResultContentParts), "model call context")

	require.Equal(t, eventsBefore, events(), "program tool calls must not write agent events")
	parent, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, fixture.ParentID)
	require.NoError(t, err)
	require.Equal(t, "model", parent.Caller)
	require.Equal(t, fixture.ParentID, listed.ParentToolCallID)
	require.Equal(t, "program", listed.Caller)
}

func TestProgramMCPPreparesDeferredSessionBeforeAcceptingDirectCall(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newProgramToolFixture(t, ctx, "program-mcp-prepare", true)
	_, err := f.Pool.Exec(ctx, `UPDATE agent_mcp_connections
		SET state = 'initializing', protocol_version = '', mcp_session_id = '' WHERE agent_id = $1`, f.Agent.ID)
	require.NoError(t, err)
	client := &ownedMCPToolClient{initialize: func() error {
		return &mcp.HTTPError{Status: http.StatusServiceUnavailable}
	}}
	executor := Executor{Store: f.Store, MCP: client, MCPInitializationBackoff: func(int) time.Duration { return 0 }}
	prepare := func(key string) ProgramMCPReadiness {
		t.Helper()
		readiness, err := executor.PrepareProgramMCPConnections(
			ctx, toolsTestOrgID, toolsTestProjectID, f.Agent.ID, f.AgentConfig.ID, key)
		require.NoError(t, err)
		return readiness
	}
	require.Empty(t, prepare("").Unready)
	require.Zero(t, client.initializeCount.Load())
	failure := prepare("docs").Unready["docs"]
	require.True(t, failure.Retryable)
	require.Contains(t, failure.Diagnostic, "503")
	require.True(t, prepare("docs").Unready["docs"].Retryable)
	require.Zero(t, client.callToolCount.Load())
}

func TestProgramMCPInterruptedDuringHandshakeIsRequeued(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newProgramToolFixture(t, ctx, "program-mcp-cancel", true)
	_, err := f.Pool.Exec(ctx, `UPDATE agent_mcp_connections
		SET state = 'initializing', protocol_version = '', mcp_session_id = '' WHERE agent_id = $1`, f.Agent.ID)
	require.NoError(t, err)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	client := &ownedMCPToolClient{initialize: func() error {
		cancel()
		return context.Canceled
	}}
	executor := Executor{Store: f.Store, MCP: client}
	call := f.create(t, ctx, "cancel", toolcatalog.MCPRuntimeToolName("docs", "greet"), `{"name":"Ada"}`)
	claim := f.claim(t, ctx, call.ID, executionstore.ProgramToolCallPhaseAuthorize)
	scope := NewAsyncExecutionScope(nil)
	_, err = executor.RunProgramToolCall(WithAsyncExecutionScope(runCtx, scope), claim, time.Minute)
	require.NoError(t, err)
	settleIntegrationAsyncDispatch(t, scope)
	require.Equal(t, int32(1), client.initializeCount.Load())
	require.Zero(t, client.callToolCount.Load())
	require.Equal(t, executionstore.ToolCallStateReady, f.get(t, ctx, call.ID).State)
	var released bool
	require.NoError(t, f.Pool.QueryRow(ctx,
		`SELECT session_open_lease_expires_at IS NULL FROM agent_mcp_connections WHERE agent_id = $1`,
		f.Agent.ID).Scan(&released))
	require.True(t, released)
}

func TestProgramMCPToolCallRunsAsyncUnderRenewedClaim(t *testing.T) {
	ctx := t.Context()
	fixture := newProgramToolFixture(t, ctx, "program-mcp", true)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	client := &ownedMCPToolClient{callTool: func(ctx context.Context) (*sdkmcp.CallToolResult, error) {
		started <- struct{}{}
		select {
		case <-release:
			return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "hello"}}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	executor := Executor{Store: fixture.Store, MCP: client}
	name := toolcatalog.MCPRuntimeToolName("docs", "greet")
	call := fixture.create(t, ctx, "greet", name, `{"name":"Ada"}`)
	claim := fixture.claim(t, ctx, call.ID, executionstore.ProgramToolCallPhaseAuthorize)
	scope := NewAsyncExecutionScope(NewAsyncExecutionLimiter(1))
	_, err := executor.RunProgramToolCall(WithAsyncExecutionScope(ctx, scope), claim, time.Minute)
	require.NoError(t, err)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("MCP call did not start")
	}
	require.True(t, scope.Started())
	require.Equal(t, executionstore.ToolCallStateRunning, fixture.get(t, ctx, call.ID).State)
	ref := executionstore.ProgramToolCallRef{ProjectID: toolsTestProjectID, AgentID: fixture.Agent.ID,
		ProcessID: fixture.ProcessID, ToolCallID: call.ID, ClaimID: claim.ClaimID}
	err = fixture.Store.Execution().RenewProgramToolCallClaim(ctx, ref, time.Minute)
	require.NoError(t, err)
	close(release)
	settleIntegrationAsyncDispatch(t, scope)
	require.NoError(t, scope.Err())
	done := fixture.get(t, ctx, call.ID)
	require.Equal(t, executionstore.ToolResultOutcomeSucceeded, done.Outcome)
	require.Contains(t, string(done.ResultContentParts), "hello")

	blocked := fixture.create(t, ctx, "blocked", name, `{"name":"Grace"}`)
	claim = fixture.claim(t, ctx, blocked.ID, executionstore.ProgramToolCallPhaseAuthorize)
	release = make(chan struct{})
	scope = NewAsyncExecutionScope(nil)
	_, err = executor.RunProgramToolCall(WithAsyncExecutionScope(ctx, scope), claim, time.Minute)
	require.NoError(t, err)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("second MCP call did not start")
	}
	exitCode := 0
	_, err = fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		Authority: fixture.Authority, ProjectID: toolsTestProjectID, AgentID: fixture.Agent.ID, ID: fixture.ProcessID,
		State: executionstore.ProcessStateExited, ExitCode: &exitCode, Result: json.RawMessage(`{"output":""}`),
		SourceEndedAt: fixture.Now.Add(time.Minute)})
	require.NoError(t, err)
	ref.ToolCallID, ref.ClaimID = blocked.ID, claim.ClaimID
	err = fixture.Store.Execution().RenewProgramToolCallClaim(ctx, ref, time.Minute)
	require.NoError(t, err, "accepted calls survive parent process exit while the agent is active")
	reaped, err := fixture.Store.Execution().ReapProgramToolCalls(ctx, 10)
	require.NoError(t, err)
	require.Zero(t, reaped)
	_, _, err = fixture.Store.Execution().ArchiveAgent(ctx, toolsTestProjectID, fixture.Agent.ID,
		toolsTestUserPrincipal(fixture.User.ID))
	require.NoError(t, err)
	err = fixture.Store.Execution().RenewProgramToolCallClaim(ctx, ref, time.Minute)
	require.ErrorIs(t, err, storeerr.ErrProgramToolCallClaimLost)
	close(release)
	settleIntegrationAsyncDispatch(t, scope)
	require.ErrorIs(t, scope.Err(), storeerr.ErrRuntimeLockInactive, "a late result must not overwrite the reap")
	var outcome string
	require.NoError(t, fixture.Pool.QueryRow(ctx,
		`SELECT outcome FROM tool_call_results WHERE tool_call_id = $1`, blocked.ID).Scan(&outcome))
	require.Equal(t, string(executionstore.ToolResultOutcomeFailed), outcome,
		"an external call that had started is not reported as canceled: it may have taken effect")
	ended := fixture.get(t, ctx, blocked.ID)
	require.Contains(t, string(ended.ResultContentParts), "The agent was archived")
}

func TestProgramToolCallInterruptedRunIsReleased(t *testing.T) {
	ctx := t.Context()
	fixture := newProgramToolFixture(t, ctx, "interrupted", false)
	executor := Executor{Store: fixture.Store}
	stopped := make(chan struct{})
	close(stopped)
	failed, err := structuredParts(map[string]any{"error_code": "outcome_unknown"})
	require.NoError(t, err)
	failure := executionstore.ToolResultOutcomeFailed
	waiting := func(key string) (executionstore.ProgramToolCallRecord, programClaimAuthority, Turn) {
		call := fixture.create(t, ctx, key, toolcatalog.ToolNameStorageList, `{"pattern":"/artifacts"}`)
		claim := fixture.claim(t, ctx, call.ID, executionstore.ProgramToolCallPhaseAuthorize)
		_, err := fixture.Store.Execution().AuthorizeProgramToolCall(ctx, claim.Ref(), time.Minute)
		require.NoError(t, err)
		authority := programClaimAuthority{ref: claim.Ref(), lease: time.Minute, stopped: stopped}
		return call, authority, Turn{ProjectID: toolsTestProjectID, AgentID: fixture.Agent.ID, authority: authority}
	}

	call, authority, turn := waiting("released")
	released, err := authority.completeRunning(ctx, executor, turn, call.ID, failure, failed)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateReady, released.State)
	fixture.run(t, ctx, executor, fixture.claim(t, ctx, call.ID, executionstore.ProgramToolCallPhaseExecute))
	require.Equal(t, executionstore.ToolResultOutcomeSucceeded, fixture.get(t, ctx, call.ID).Outcome)

	call, authority, turn = waiting("finished")
	done, err := authority.completeRunning(ctx, executor, turn, call.ID, executionstore.ToolResultOutcomeSucceeded, failed)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateCompleted, done.State)

	call, authority, turn = waiting("started")
	authority.started = new(atomic.Bool)
	turn.authority = authority
	turn.markStarted()
	done, err = authority.completeRunning(ctx, executor, turn, call.ID, failure, failed)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateCompleted, done.State)
	require.Equal(t, executionstore.ToolResultOutcomeFailed, done.Outcome)

	call, authority, turn = waiting("mcp-handler")
	authority.started = new(atomic.Bool)
	turn.authority = authority
	turn.markHandlerStarted()
	released, err = authority.completeRunning(ctx, executor, turn, call.ID, failure, failed)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateReady, released.State)

	call, authority, turn = waiting("built-in-handler")
	authority.started, authority.builtIn = new(atomic.Bool), true
	turn.authority = authority
	turn.markHandlerStarted()
	done, err = authority.completeRunning(ctx, executor, turn, call.ID, failure, failed)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateCompleted, done.State,
		"a built-in tool interrupted while running fails, as a model's call does, rather than running again")
	require.Equal(t, executionstore.ToolResultOutcomeFailed, done.Outcome)
}

func TestToolSearchLoadsDeferredToolsInCodeMode(t *testing.T) {
	ctx := t.Context()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, "code-mode-search", toolFixtureOptions{
		withMemory: true, withMachine: true,
		extraTools: "  storage_list: {deferred: true}\n  storage_read: {deferred: true}\n" +
			"  storage_search: {deferred: true}\n  storage_write: {deferred: true}\n",
		extraYAML: "code_mode:\n  enabled: true\n",
	})
	specs, _, err := AgentConfigToolSpecs(
		ctx, fixture.Store, toolsTestProjectID, fixture.Agent.ID, fixture.AgentConfig.ID)
	require.NoError(t, err)
	turn := Turn{ProjectID: toolsTestProjectID, AgentID: fixture.Agent.ID, Tools: map[string]ToolSpec{}}
	for _, spec := range specs {
		turn.Tools[spec.Name] = ToolSpecFromModelContext(spec)
	}
	input := json.RawMessage(`{"pattern":"storage"}`)
	fixture.recordToolCalls(t, ctx, []model.ToolCall{
		{ID: "call_search_code_mode", Name: toolcatalog.ToolNameToolSearch, Input: input},
	}, fixture.Now.Add(time.Second))
	search := func(providerCallID string) modelcontext.ToolSearchResult {
		t.Helper()
		var parts json.RawMessage
		_, err := fixture.Store.Execution().ExecuteToolCall(ctx, executionstore.ExecuteToolCallInput{
			ProjectID: toolsTestProjectID, AgentID: fixture.Agent.ID, ToolCallID: fixture.toolCallID(t, ctx, providerCallID),
			RuntimeLockID: fixture.Lock.ID,
		}, func(reader *executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			result, err := runToolSearch(ctx, transactionalToolContext{Reader: reader, Turn: turn, Call: model.ToolCall{
				Name: toolcatalog.ToolNameToolSearch, Input: input}})
			if err != nil {
				return nil, err
			}
			completed, ok := result.(completeTransaction)
			if !ok {
				return nil, fmt.Errorf("tool_search returned %T", result)
			}
			if parts, err = completed.content.contentParts(); err != nil {
				return nil, err
			}
			return executionstore.CompleteToolCallInExecution(executionstore.ToolCallCompletionInput{
				Outcome: executionstore.ToolResultOutcomeSucceeded, ResultContentParts: parts}), nil
		})
		require.NoError(t, err)
		found, ok := modelcontext.ToolSearchResultFromToolResult(modelcontext.ToolResultRef{
			Name: toolcatalog.ToolNameToolSearch, Type: toolcatalog.ToolTypeBuiltIn,
			Outcome: executionstore.ToolResultOutcomeSucceeded, ContentParts: parts})
		require.True(t, ok)
		return found
	}

	found := search("call_search_code_mode")
	require.Equal(t, []string{toolcatalog.ToolNameStorageList, toolcatalog.ToolNameStorageRead,
		toolcatalog.ToolNameStorageSearch, toolcatalog.ToolNameStorageWrite}, found.ToolNames,
		"code mode does not change which deferred tools the model loads")
	for _, name := range found.ToolNames {
		require.Equal(t, name != toolcatalog.ToolNameStorageWrite, turn.Tools[name].CodeMode, name)
	}
}

func programKey(label string) string { return uuid.NewSHA1(uuid.NameSpaceOID, []byte(label)).String() }

func TestProgramMCPConnectionsArePreparedBeforeDiscovery(t *testing.T) {
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, "program-mcp-prepare", toolFixtureOptions{
		withMCP: true, mcpDeferred: true, extraYAML: "code_mode:\n  enabled: true\n",
	})
	name := toolcatalog.MCPRuntimeToolName("docs", "greet")
	spec := func() bool {
		t.Helper()
		_, _, found, err := AgentConfigToolSpec(
			ctx, fixture.Store, toolsTestProjectID, fixture.Agent.ID, fixture.AgentConfig.ID, name)
		require.NoError(t, err)
		return found
	}
	require.False(t, spec(), "a server that has not connected yet offers no tools")

	client := &ownedMCPToolClient{}
	executor := Executor{Store: fixture.Store, MCP: client}
	prepare := func() {
		t.Helper()
		readiness, err := executor.PrepareProgramMCPConnections(
			ctx, toolsTestOrgID, toolsTestProjectID, fixture.Agent.ID, fixture.AgentConfig.ID, "")
		require.NoError(t, err)
		require.Empty(t, readiness.Unready)
	}
	prepare()
	require.True(t, spec(), "a command can call the server without waiting for another model turn")
	initialized := client.initializeCount.Load()
	require.Positive(t, initialized)
	prepare()
	require.Equal(t, initialized, client.initializeCount.Load(), "a ready connection is left alone")
}

func TestProgramMCPConnectionStaysReadyWhenTwoCommandsPrepareIt(t *testing.T) {
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, "program-mcp-race", toolFixtureOptions{
		withMCP: true, mcpDeferred: true, extraYAML: "code_mode:\n  enabled: true\n",
	})
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	releaseSetup := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseSetup)
	client := &ownedMCPToolClient{initialize: func() error {
		entered <- struct{}{}
		<-release
		return nil
	}}
	executor := Executor{Store: fixture.Store, MCP: client}
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			readiness, err := executor.PrepareProgramMCPConnections(
				ctx, toolsTestOrgID, toolsTestProjectID, fixture.Agent.ID, fixture.AgentConfig.ID, "")
			if err == nil && len(readiness.Unready) > 0 {
				err = fmt.Errorf("unready servers: %+v", readiness.Unready)
			}
			errs <- err
		}()
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(15 * time.Second):
			t.Fatal("both preparers must be inside setup at the same time")
		}
	}
	releaseSetup()
	require.NoError(t, <-errs)
	require.NoError(t, <-errs, "the preparer that loses the race reuses the ready connection")
	conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, toolsTestProjectID, fixture.Agent.ID, "docs")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, executionstore.MCPConnectionStateReady, conn.State)
	require.Empty(t, conn.InitializeError)
}

func TestProgramMCPConnectionSetupCanceledMidwayIsNotAFailure(t *testing.T) {
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, "program-mcp-cancel", toolFixtureOptions{
		withMCP: true, mcpDeferred: true, extraYAML: "code_mode:\n  enabled: true\n",
	})
	callCtx, hangUp := context.WithCancel(ctx)
	defer hangUp()
	var hungUp atomic.Bool
	client := &ownedMCPToolClient{initialize: func() error {
		if hungUp.CompareAndSwap(false, true) {
			hangUp()
			return callCtx.Err()
		}
		return nil
	}}
	executor := Executor{Store: fixture.Store, MCP: client}
	_, err := executor.PrepareProgramMCPConnections(
		callCtx, toolsTestOrgID, toolsTestProjectID, fixture.Agent.ID, fixture.AgentConfig.ID, "")
	require.Error(t, err, "a hang-up is Omnara's own failure, not the server's")
	conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, toolsTestProjectID, fixture.Agent.ID, "docs")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, executionstore.MCPConnectionStateInitializing, conn.State,
		"a command that hangs up during setup does not fail the agent's connection")
	require.Empty(t, conn.InitializeError)

	readiness, err := executor.PrepareProgramMCPConnections(
		ctx, toolsTestOrgID, toolsTestProjectID, fixture.Agent.ID, fixture.AgentConfig.ID, "")
	require.NoError(t, err)
	require.Empty(t, readiness.Unready, "the next command sets the connection up straight away")
}

func TestProgramMCPConnectionRecoversAfterAFailedSetup(t *testing.T) {
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, "program-mcp-recover", toolFixtureOptions{
		withMCP: true, mcpDeferred: true, extraYAML: "code_mode:\n  enabled: true\n",
	})
	var down atomic.Bool
	down.Store(true)
	client := &ownedMCPToolClient{initialize: func() error {
		if down.Load() {
			return &mcp.HTTPError{Status: http.StatusBadRequest, Body: []byte("not configured yet")}
		}
		return nil
	}}
	executor := Executor{Store: fixture.Store, MCP: client}
	prepare := func() map[string]ProgramMCPServerFailure {
		t.Helper()
		readiness, err := executor.PrepareProgramMCPConnections(
			ctx, toolsTestOrgID, toolsTestProjectID, fixture.Agent.ID, fixture.AgentConfig.ID, "")
		require.NoError(t, err, "a server's own failure is reported per server, not as an error")
		return readiness.Unready
	}
	state := func() executionstore.MCPConnectionState {
		t.Helper()
		conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, toolsTestProjectID, fixture.Agent.ID, "docs")
		require.NoError(t, err)
		require.True(t, found)
		return conn.State
	}
	failed := prepare()["docs"]
	require.False(t, failed.Retryable, "a 400 needs the server fixed, so retrying soon will not help")
	require.False(t, failed.CoolingDown)
	require.Contains(t, failed.Diagnostic, "not configured yet")
	require.Equal(t, executionstore.MCPConnectionStateFailed, state())

	down.Store(false)
	attempts := client.initializeCount.Load()
	cooling := prepare()["docs"]
	require.True(t, cooling.CoolingDown, "a server that just failed is not retried on every call")
	require.False(t, cooling.Retryable)
	require.Contains(t, cooling.Diagnostic, "not configured yet", "the recorded failure explains why")
	require.Equal(t, attempts, client.initializeCount.Load())

	_, err := fixture.Pool.Exec(ctx, `UPDATE agent_mcp_connections SET updated_at = updated_at - interval '1 hour'
 WHERE agent_id = $1`, fixture.Agent.ID)
	require.NoError(t, err)
	require.Empty(t, prepare(), "the server is retried without a config change or a model turn")
	require.Equal(t, executionstore.MCPConnectionStateReady, state())
}

func TestProgramMCPPreparationReportsEachServerOnItsOwn(t *testing.T) {
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, "program-mcp-servers", toolFixtureOptions{
		withMCP: true, mcpDeferred: true, extraYAML: "code_mode:\n  enabled: true\n",
		extraMCPServers: `  broken:
    url: https://broken.example.com/mcp
    permission:
      mode: always_allow
      parameters: {}
    deferred: true
`,
	})
	var brokenAttempts atomic.Int32
	var brokenStatus atomic.Int32
	brokenStatus.Store(http.StatusUnauthorized)
	client := &ownedMCPToolClient{initializeConn: func(conn mcp.Conn) error {
		if strings.Contains(conn.EndpointURL, "broken") {
			brokenAttempts.Add(1)
			return &mcp.HTTPError{Status: int(brokenStatus.Load()), Body: []byte("invalid token")}
		}
		return nil
	}}
	executor := Executor{Store: fixture.Store, MCP: client}
	prepare := func(serverKey string) map[string]ProgramMCPServerFailure {
		t.Helper()
		readiness, err := executor.PrepareProgramMCPConnections(
			ctx, toolsTestOrgID, toolsTestProjectID, fixture.Agent.ID, fixture.AgentConfig.ID, serverKey)
		require.NoError(t, err)
		return readiness.Unready
	}
	callable := func(name string) bool {
		t.Helper()
		_, _, found, err := AgentConfigToolSpec(
			ctx, fixture.Store, toolsTestProjectID, fixture.Agent.ID, fixture.AgentConfig.ID, name)
		require.NoError(t, err)
		return found
	}

	unready := prepare("")
	require.Equal(t, []string{"broken"}, slices.Collect(maps.Keys(unready)), "the healthy server is ready")
	require.False(t, unready["broken"].Retryable, "revoked credentials need a fix, not a retry")
	require.Contains(t, unready["broken"].Diagnostic, "invalid token")
	require.True(t, callable(toolcatalog.MCPRuntimeToolName("docs", "greet")),
		"the healthy server's tools are callable although another server failed")
	require.False(t, callable(toolcatalog.MCPRuntimeToolName("broken", "greet")))

	attempts := brokenAttempts.Load()
	require.Empty(t, prepare("docs"), "a call to the healthy server looks only at that server")
	require.Equal(t, attempts, brokenAttempts.Load(), "and does not try to connect the broken one")
	require.True(t, prepare("broken")["broken"].CoolingDown, "the broken server is not retried on every call")
	require.Empty(t, prepare("missing"), "a server the agent does not have is not prepared")

	brokenStatus.Store(http.StatusServiceUnavailable)
	_, err := fixture.Pool.Exec(ctx, `UPDATE agent_mcp_connections SET updated_at = updated_at - interval '1 hour'
 WHERE agent_id = $1`, fixture.Agent.ID)
	require.NoError(t, err)
	unavailable := prepare("broken")["broken"]
	require.True(t, unavailable.Retryable, "a 503 may pass, so the call is worth retrying")
	require.False(t, unavailable.CoolingDown)

	_, err = executor.PrepareProgramMCPConnections(
		ctx, toolsTestOrgID, toolsTestProjectID, fixture.Agent.ID, uuid.New(), "")
	require.Error(t, err, "Omnara's own failures are returned as errors, never as server diagnostics")
}

func TestProgramMCPToolCallKeepsUnknownOutcomeWhenResponseIsLost(t *testing.T) {
	ctx := t.Context()
	fixture := newProgramToolFixture(t, ctx, "program-mcp-lost", true)
	calls := 0
	client := &ownedMCPToolClient{callTool: func(context.Context) (*sdkmcp.CallToolResult, error) {
		calls++
		return nil, &mcp.ResponseLostError{
			Err: &mcp.HTTPError{Status: http.StatusBadGateway, Body: []byte("upstream closed the connection")}}
	}}
	executor := Executor{Store: fixture.Store, MCP: client}
	name := toolcatalog.MCPRuntimeToolName("docs", "greet")
	call := fixture.create(t, ctx, "lost", name, `{"name":"Ada"}`)
	claim := fixture.claim(t, ctx, call.ID, executionstore.ProgramToolCallPhaseAuthorize)
	scope := NewAsyncExecutionScope(nil)
	report, err := executor.RunProgramToolCall(WithAsyncExecutionScope(ctx, scope), claim, time.Minute)
	require.NoError(t, err)
	settleIntegrationAsyncDispatch(t, scope)
	committed, ok := report.Result()
	require.True(t, ok)
	require.Equal(t, ProgramPhaseOutcomeUnknown, committed, "Omnara, not the tool, reports the unknown outcome")

	done := fixture.get(t, ctx, call.ID)
	require.Equal(t, executionstore.ToolCallStateCompleted, done.State)
	require.Equal(t, executionstore.ToolResultOutcomeFailed, done.Outcome)
	result := strings.ReplaceAll(string(done.ResultContentParts), " ", "")
	require.Contains(t, result, `"error_code":"outcome_unknown"`)
	require.Contains(t, result, "upstreamclosedtheconnection", "the result keeps what came back")
	require.Contains(t, result, `"http_status":502`)

	again := fixture.create(t, ctx, "lost", name, `{"name":"Ada"}`)
	require.Equal(t, call.ID, again.ID, "a call whose outcome is unknown is not run again")
	require.Equal(t, 1, calls)
}

func TestProgramMCPToolCallIsNotSentAfterItsAgentIsArchived(t *testing.T) {
	ctx := t.Context()
	fixture := newProgramToolFixture(t, ctx, "program-mcp-archived", true)
	client := &ownedMCPToolClient{callTool: func(context.Context) (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "sent"}}}, nil
	}}
	executor := Executor{Store: fixture.Store, MCP: client}
	name := toolcatalog.MCPRuntimeToolName("docs", "greet")
	execution := fixture.Store.Execution()
	record, err := execution.CreateProgramToolCall(ctx, executionstore.CreateProgramToolCallInput{
		ProjectID: toolsTestProjectID, AgentID: fixture.Agent.ID, ProcessID: fixture.ProcessID,
		Key: programKey("archived"), Name: name, Type: toolcatalog.ToolTypeMCP,
		Input: json.RawMessage(`{"name":"Ada"}`)})
	require.NoError(t, err)
	claim := fixture.claim(t, ctx, record.ID, executionstore.ProgramToolCallPhaseAuthorize)
	authorized, err := execution.AuthorizeProgramToolCall(ctx, claim.Ref(), time.Minute)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateReady, authorized.State)
	turn, err := executor.programTurn(ctx, claim, time.Minute, nil)
	require.NoError(t, err)
	exitCode := 0
	_, err = execution.CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		Authority: fixture.Authority, ProjectID: toolsTestProjectID, AgentID: fixture.Agent.ID, ID: fixture.ProcessID,
		State: executionstore.ProcessStateExited, ExitCode: &exitCode, Result: json.RawMessage(`{"output":""}`),
		SourceEndedAt: fixture.Now.Add(time.Minute)})
	require.NoError(t, err)
	require.NoError(t, execution.RenewProgramToolCallClaim(ctx, claim.Ref(), time.Minute))

	_, _, err = execution.ArchiveAgent(ctx, toolsTestProjectID, fixture.Agent.ID, toolsTestUserPrincipal(fixture.User.ID))
	require.NoError(t, err)
	_, err = executor.dispatchMCPTool(ctx, turn, record.ID, model.ToolCall{ID: record.ID.String(), Name: name,
		Input: json.RawMessage(`{"name":"Ada"}`)})
	require.ErrorIs(t, err, storeerr.ErrRuntimeLockInactive)
	require.ErrorIs(t, err, storeerr.ErrProgramToolCallClaimLost)
	require.Zero(t, client.callToolCount.Load(), "no MCP request is sent for an archived agent")
	done := fixture.get(t, ctx, record.ID)
	require.Equal(t, executionstore.ToolCallStateCompleted, done.State, "archiving the agent ended the call")
	require.Equal(t, executionstore.ToolResultOutcomeCanceled, done.Outcome,
		"a call archived before it started cannot have taken effect")
	require.Contains(t, string(done.ResultContentParts), "The agent was archived")
}

func TestProgramTurnReadsItsConfigOnceAndCachesTheMCPConnection(t *testing.T) {
	ctx := t.Context()
	fixture := newProgramToolFixture(t, ctx, "program-turn", true)
	executor := Executor{Store: fixture.Store}
	name := toolcatalog.MCPRuntimeToolName("docs", "greet")
	call := fixture.create(t, ctx, "turn-mcp", name, `{"name":"Ada"}`)
	claim := fixture.claim(t, ctx, call.ID, executionstore.ProgramToolCallPhaseAuthorize)
	turn, err := executor.programTurn(ctx, claim, time.Minute, nil)
	require.NoError(t, err)
	require.Equal(t, toolsTestOrgID, turn.OrgID)
	require.NotNil(t, turn.contract)
	require.Contains(t, turn.Tools, name)
	require.NotNil(t, turn.mcpConn, "the MCP tool's connection is kept for dispatch")
	require.Equal(t, "docs", turn.mcpConn.ServerKey)
	require.Equal(t, executionstore.MCPConnectionStateReady, turn.mcpConn.State)

	builtIn := fixture.create(t, ctx, "turn-built-in", toolcatalog.ToolNameStorageList, `{}`)
	claim = fixture.claim(t, ctx, builtIn.ID, executionstore.ProgramToolCallPhaseAuthorize)
	turn, err = executor.programTurn(ctx, claim, time.Minute, nil)
	require.NoError(t, err)
	require.Contains(t, turn.Tools, toolcatalog.ToolNameStorageList)
	require.Nil(t, turn.mcpConn)

	missing := uuid.New()
	claim.ModelCallContextID = missing
	_, err = executor.programTurn(ctx, claim, time.Minute, nil)
	require.EqualError(t, err, fmt.Sprintf("model call context %s not found", missing))
}
