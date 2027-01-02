//go:build integration

package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/mcp"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestAgentExecutorInitializesMCPConnectionsBeforeGeneration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	user, err := storagetest.CreateVerifiedUser(ctx, fixture.Pool,
		storagetest.CreateVerifiedUserInput{Email: "kernel-mcp@example.com", DisplayName: "Kernel MCP User"})
	require.NoError(t, err, "create user")
	sourceYAML := `
instruction: Use MCP tools later.
model:
  provider_config: openai-prod
  name: test-model
mcp:
  docs:
    url: https://example.com/mcp
    permission:
      mode: always_allow
`
	agent := fixture.createConfigAndProfileBookmark(t, ctx, "Kernel MCP", "kernel-mcp-agent", sourceYAML)
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      kernelTestProjectID,
		ProfileID:      agent.ID,
		AgentConfigID:  agent.CurrentConfigID,
		LaunchedBy:     kernelTestUserPrincipal(user.ID),
		IdempotencyKey: "kernel-mcp-agent",
	})
	require.NoError(t, err, "launch agent")
	if len(launch.MCPConnections) != 1 || launch.MCPConnections[0].State != executionstore.MCPConnectionStateInitializing {
		t.Fatalf("expected initializing mcp connection from launch, got %+v", launch.MCPConnections)
	}
	input := fixture.admitContentInputTurn(t, ctx, launch.Agent.ID, kernelTestUserID, "hello", now.Add(2*time.Millisecond))
	modelClient := &sequenceKernelModel{
		providerModelSlug: "test-model",
		responses: []model.Response{
			{ID: "resp-mcp", Content: []model.ResponsePart{{Type: "text", Text: "done"}}, StopReason: model.StopReasonEndTurn},
			{
				ID:         "resp-mcp-removed",
				Content:    []model.ResponsePart{{Type: "text", Text: "done without mcp"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	mcpClient := &fakeKernelMCPClient{
		agentID:         "remote-session",
		protocolVersion: mcp.LegacyProtocolVersion,
		tools: []*sdkmcp.Tool{{
			Name:        "greet",
			Description: "say hi",
			InputSchema: map[string]any{"type": "object"},
		}},
		failInitializeSequences: map[string][]error{
			"https://example.com/mcp": {
				&mcp.HTTPError{Status: http.StatusServiceUnavailable},
				&mcp.HTTPError{Status: http.StatusServiceUnavailable},
			},
		},
	}
	executor := AgentExecutor{
		Store:                    fixture.Store,
		ModelResolver:            liveTestModelResolver(fixture.Store, modelClient),
		MCP:                      mcpClient,
		Now:                      func() time.Time { return now.Add(3 * time.Millisecond) },
		MCPInitializationBackoff: func(int) time.Duration { return 0 },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, input), "execute turn")
	require.Equal(t, 3, mcpClient.initializeCount, "unexpected mcp calls")
	require.Equal(t, 1, mcpClient.notifyCount, "unexpected mcp calls")
	require.Equal(t, 1, mcpClient.listToolsCount, "unexpected mcp calls")
	require.Equal(t, 1, modelClient.preparedCount(), "expected one model prepare after mcp init")
	requireKernelToolNames(t, modelClient.prepared[0].ToolSpecs,
		toolcatalog.ToolNameStorageList, toolcatalog.ToolNameStorageRead, toolcatalog.ToolNameStorageSearch,
		toolcatalog.MCPRuntimeToolName("docs", "greet"))
	conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, kernelTestProjectID, launch.Agent.ID, "docs")
	require.NoError(t, err, "load mcp connection")
	require.True(t, found, "expected mcp connection")
	if conn.State != executionstore.MCPConnectionStateReady || conn.MCPSessionID != "remote-session" ||
		conn.ProtocolVersion != mcp.LegacyProtocolVersion {
		t.Fatalf("unexpected initialized mcp connection: %+v", conn)
	}
	require.Equal(t, int64(2), conn.RequestSequence, "request sequence")
	var snapshot []struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		InputSchema map[string]any `json:"inputSchema"`
	}
	require.NoError(t, json.Unmarshal(conn.ToolsSnapshot, &snapshot), "decode tools snapshot")
	if len(snapshot) != 1 || snapshot[0].Name != "greet" || snapshot[0].Description != "say hi" {
		t.Fatalf("unexpected tools snapshot: %s", conn.ToolsSnapshot)
	}
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, launch.Agent.ID,
		input.RuntimeLockID), "release runtime before mcp config removal")
	nextConfig := fixture.kernelAgentConfigInput(t, ctx, "Kernel MCP Without MCP", "test-model")
	_, err = fixture.Store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: nextConfig,
		AgentID:                launch.Agent.ID,
		Reason:                 "test_remove_mcp",
		IdempotencyKey:         "kernel-mcp-remove-live",
	})
	require.NoError(t, err, "remove mcp config")
	_, _, _, err = fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      kernelTestProjectID,
		AgentID:        launch.Agent.ID,
		Actor:          kernelTestOmnaraActorParams(t, kernelTestUserID),
		ContentBlocks:  mustKernelJSON([]map[string]string{{"type": "text", "text": "continue"}}),
		IdempotencyKey: "kernel-mcp-remove-input",
	})
	require.NoError(t, err, "create input after mcp config removal")
	claim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx,
		kernelTestClaimInput(input.Now.Add(3*time.Second)))
	require.NoError(t, err, "claim mcp config removal work")
	if !found || claim.AgentID != launch.Agent.ID || claim.Kind != executionstore.AgentWorkModel {
		t.Fatalf("unexpected mcp config removal work: found=%t claim=%+v", found, claim)
	}
	next := modelWorkExecutionFromClaimForKernelTest(claim, input.Now.Add(4*time.Second))
	require.NoError(t, executor.ExecuteModelWork(ctx, next), "execute mcp config removal work")
	require.Equal(t, 2, modelClient.preparedCount())
	requireKernelToolNames(t, modelClient.prepared[1].ToolSpecs)
	require.Equal(t, 3, mcpClient.initializeCount, "initialize count after mcp removal")
	removed, found, err := fixture.Store.Execution().GetMCPConnection(ctx, kernelTestProjectID, launch.Agent.ID, "docs")
	require.NoError(t, err, "load removed mcp connection")
	require.True(t, found, "expected removed mcp connection history")
	if removed.State != executionstore.MCPConnectionStateExpired || removed.MCPSessionID != "" ||
		string(removed.ToolsSnapshot) != "[]" || removed.Generation != conn.Generation+1 {
		t.Fatalf("unexpected removed mcp connection: %+v", removed)
	}
}

func TestAgentExecutorModelRetryDoesNotReinitializeFailedMCPConnection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	user, err := storagetest.CreateVerifiedUser(ctx, fixture.Pool, storagetest.CreateVerifiedUserInput{
		Email:       "kernel-mcp-connect-retry@example.com",
		DisplayName: "Kernel MCP Connect Retry User",
	})
	require.NoError(t, err, "create user")
	sourceYAML := `
instruction: Continue even if MCP cannot connect.
model:
  provider_config: openai-prod
  name: test-model
mcp:
  docs:
    url: https://example.com/mcp
    permission:
      mode: always_allow
`
	agent := fixture.createConfigAndProfileBookmark(t, ctx, "Kernel MCP Connect Retry",
		"kernel-mcp-connect-retry-agent", sourceYAML)
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      kernelTestProjectID,
		ProfileID:      agent.ID,
		AgentConfigID:  agent.CurrentConfigID,
		LaunchedBy:     kernelTestUserPrincipal(user.ID),
		IdempotencyKey: "kernel-mcp-connect-retry-agent",
	})
	require.NoError(t, err, "launch agent")
	input := fixture.admitContentInputTurn(t, ctx, launch.Agent.ID, kernelTestUserID, "hello", now.Add(2*time.Millisecond))
	modelClient := &sequenceKernelModel{
		providerModelSlug: "test-model",
		errs: []error{model.ProviderError{
			Kind:    model.ErrorKindTransient,
			Source:  "test-provider",
			Message: "retry model call",
		}},
		responses: []model.Response{
			{
				ID:         "resp-mcp-connect-retry",
				Content:    []model.ResponsePart{{Type: "text", Text: "continued"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	mcpClient := &fakeKernelMCPClient{
		protocolVersion: mcp.LegacyProtocolVersion,
		failInitializeSequences: map[string][]error{
			"https://example.com/mcp": {
				&mcp.HTTPError{Status: http.StatusServiceUnavailable},
				&mcp.HTTPError{Status: http.StatusServiceUnavailable},
				&mcp.HTTPError{Status: http.StatusServiceUnavailable},
			},
		},
	}
	currentNow := now.Add(3 * time.Millisecond)
	executor := AgentExecutor{
		Store:                    fixture.Store,
		ModelResolver:            liveTestModelResolver(fixture.Store, modelClient),
		MCP:                      mcpClient,
		Now:                      func() time.Time { return currentNow },
		MCPInitializationBackoff: func(int) time.Duration { return 0 },
		ModelRetryDelay:          immediateKernelModelRetryDelay,
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, input), "execute first model attempt")
	retry := continueTurnOnNewLeaseForKernelTest(t, ctx, fixture, input, now.Add(time.Hour))
	currentNow = retry.Now
	require.NoError(t, executor.ExecuteModelWork(ctx, retry), "execute retried model call")
	require.Equal(t, 3, mcpClient.initializeCount, "unexpected mcp calls")
	require.Equal(t, 0, mcpClient.notifyCount, "unexpected mcp calls")
	require.Equal(t, 0, mcpClient.listToolsCount, "unexpected mcp calls")
	require.Equal(t, 2, modelClient.preparedCount())
	for _, prepared := range modelClient.prepared {
		requireKernelToolNames(t, prepared.ToolSpecs,
			toolcatalog.ToolNameStorageList, toolcatalog.ToolNameStorageRead, toolcatalog.ToolNameStorageSearch)
	}
	conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, kernelTestProjectID, launch.Agent.ID, "docs")
	require.NoError(t, err, "load mcp connection")
	require.True(t, found, "load mcp connection")
	if conn.State != executionstore.MCPConnectionStateFailed ||
		!strings.Contains(conn.InitializeError, "unexpected HTTP status 503") {
		t.Fatalf("mcp connection should store exhausted retry failure, got %+v", conn)
	}
}

func TestAgentExecutorMCPInitializationFailsWhenListToolsFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	user, err := storagetest.CreateVerifiedUser(ctx, fixture.Pool, storagetest.CreateVerifiedUserInput{
		Email:       "kernel-mcp-list-tools-failure@example.com",
		DisplayName: "Kernel MCP List Tools Failure User",
	})
	require.NoError(t, err, "create user")
	sourceYAML := `
instruction: Continue even if MCP tools/list fails.
model:
  provider_config: openai-prod
  name: test-model
mcp:
  docs:
    url: https://example.com/mcp
    permission:
      mode: always_allow
`
	agent := fixture.createConfigAndProfileBookmark(t, ctx, "Kernel MCP List Tools Failure",
		"kernel-mcp-list-tools-failure-agent", sourceYAML)
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      kernelTestProjectID,
		ProfileID:      agent.ID,
		AgentConfigID:  agent.CurrentConfigID,
		LaunchedBy:     kernelTestUserPrincipal(user.ID),
		IdempotencyKey: "kernel-mcp-list-tools-failure-agent",
	})
	require.NoError(t, err, "launch agent")
	input := fixture.admitContentInputTurn(t, ctx, launch.Agent.ID, kernelTestUserID, "hello", now.Add(2*time.Millisecond))
	modelClient := &sequenceKernelModel{
		providerModelSlug: "test-model",
		responses: []model.Response{
			{
				ID:         "resp-mcp-list-tools-failure",
				Content:    []model.ResponsePart{{Type: "text", Text: "continued"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	mcpClient := &fakeKernelMCPClient{
		protocolVersion:    mcp.LegacyProtocolVersion,
		initializeAgentIDs: []string{"remote-session-1", "remote-session-2", "remote-session-3"},
		listToolsErrors: []error{
			&mcp.HTTPError{Status: http.StatusServiceUnavailable},
			&mcp.HTTPError{Status: http.StatusServiceUnavailable},
			&mcp.HTTPError{Status: http.StatusServiceUnavailable},
		},
	}
	executor := AgentExecutor{
		Store:                    fixture.Store,
		ModelResolver:            liveTestModelResolver(fixture.Store, modelClient),
		MCP:                      mcpClient,
		Now:                      func() time.Time { return now.Add(3 * time.Millisecond) },
		MCPInitializationBackoff: func(int) time.Duration { return 0 },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, input), "execute turn")
	require.Equal(t, 3, mcpClient.initializeCount, "unexpected mcp calls")
	require.Equal(t, 3, mcpClient.notifyCount, "unexpected mcp calls")
	require.Equal(t, 3, mcpClient.listToolsCount, "unexpected mcp calls")
	require.Equal(t, 1, modelClient.preparedCount())
	requireKernelToolNames(t, modelClient.prepared[0].ToolSpecs,
		toolcatalog.ToolNameStorageList, toolcatalog.ToolNameStorageRead, toolcatalog.ToolNameStorageSearch)
	conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, kernelTestProjectID, launch.Agent.ID, "docs")
	require.NoError(t, err, "load mcp connection")
	require.True(t, found, "load mcp connection")
	if conn.State != executionstore.MCPConnectionStateFailed ||
		!strings.Contains(conn.InitializeError, "list mcp tools") ||
		!strings.Contains(conn.InitializeError, "unexpected HTTP status 503") {
		t.Fatalf("mcp connection should store tools/list failure, got %+v", conn)
	}
}

func TestAgentExecutorRecoversMCPConnectionBeforeContinuation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		retryError      error
		interrupt       bool
		failBegin       bool
		wantInitializes int
		wantSession     string
	}{
		{name: "ready refresh is reused", wantInitializes: 2, wantSession: "session-2"},
		{
			name: "refreshed session expires again", retryError: mcp.ErrSessionExpired,
			wantInitializes: 3, wantSession: "session-3",
		},
		{name: "interrupted refresh", interrupt: true, wantInitializes: 3, wantSession: "session-3"},
		{name: "initialization storage failure", retryError: mcp.ErrSessionExpired, failBegin: true, wantInitializes: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			fixture := newKernelFixture(t, ctx)
			profile := fixture.createConfigAndProfileBookmark(t, ctx, "MCP Recovery", "mcp-recovery", `
instruction: Use MCP tools.
model:
  provider_config: openai-prod
  name: test-model
mcp:
  docs:
    url: https://example.com/mcp
    permission:
      mode: always_allow
`)
			launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
				ProjectID: kernelTestProjectID, ProfileID: profile.ID, AgentConfigID: profile.CurrentConfigID,
				LaunchedBy: kernelTestUserPrincipal(kernelTestUserID), IdempotencyKey: "mcp-recovery",
			})
			require.NoError(t, err)
			input := fixture.admitContentInputTurn(t, ctx, launch.Agent.ID, kernelTestUserID, "use mcp", fixture.Now)
			toolName := toolcatalog.MCPRuntimeToolName("docs", "greet")
			modelClient := &sequenceKernelModel{providerModelSlug: "test-model", responses: []model.Response{
				{ID: "tool", StopReason: model.StopReasonToolUse, Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
					{ID: "call_greet", Name: toolName, Input: json.RawMessage(`{"name":"Ada"}`)},
				})},
				{ID: "final", StopReason: model.StopReasonEndTurn, Content: []model.ResponsePart{{Type: "text", Text: "done"}}},
			}}
			mcpClient := &fakeKernelMCPClient{
				protocolVersion: mcp.LegacyProtocolVersion, initializeAgentIDs: []string{"session-1", "session-2", "session-3"},
				tools:          []*sdkmcp.Tool{{Name: "greet", InputSchema: map[string]any{"type": "object"}}},
				callToolErrors: []error{mcp.ErrSessionExpired, tc.retryError},
				callToolResult: &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "hello"}}},
			}
			executor := AgentExecutor{
				Store: fixture.Store, ModelResolver: liveTestModelResolver(fixture.Store, modelClient), MCP: mcpClient,
				ToolExecutor: tools.Executor{Store: fixture.Store, MCP: mcpClient},
			}
			require.NoError(t, executor.ExecuteModelWork(ctx, input))
			scope := executeNextToolWork(t, ctx, fixture, executor, input)
			select {
			case <-scope.Done():
			case <-time.After(15 * time.Second):
				t.Fatal("async MCP tool work did not finish")
			}
			require.NoError(t, scope.Err())
			if tc.interrupt {
				conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, kernelTestProjectID, launch.Agent.ID, "docs")
				require.NoError(t, err)
				require.True(t, found)
				_, changed, err := fixture.Store.Execution().MarkMCPConnectionExpired(ctx, kernelTestProjectID,
					launch.Agent.ID, conn.ID, conn.Generation)
				require.NoError(t, err)
				require.True(t, changed)
				_, changed, err = fixture.Store.Execution().BeginMCPConnectionInitialization(ctx, kernelTestProjectID,
					launch.Agent.ID, conn.ID)
				require.NoError(t, err)
				require.True(t, changed)
			}
			if tc.failBegin {
				_, err := fixture.Pool.Exec(ctx, `ALTER TABLE agent_mcp_connections
					ADD CONSTRAINT test_block_initialization CHECK (state <> 'initializing') NOT VALID`)
				require.NoError(t, err)
			}
			next := executeNextModelWork(t, ctx, fixture, executor, input)
			require.Equal(t, executionstore.ModelWorkContinue, next.Kind)
			require.Equal(t, tc.wantInitializes, mcpClient.initializeCount)
			require.Equal(t, tc.wantInitializes, mcpClient.notifyCount)
			require.Equal(t, 1, mcpClient.listToolsCount)
			require.Equal(t, 2, mcpClient.callToolCount)
			require.Len(t, mcpClient.callToolConns, 2)
			require.Equal(t, "session-1", mcpClient.callToolConns[0].MCPSessionID)
			require.Equal(t, "session-2", mcpClient.callToolConns[1].MCPSessionID)
			if tc.failBegin {
				require.Len(t, modelClient.prepared, 1, "storage failure must prevent the model request")
				var code, recovery string
				require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT error_code, recovery_kind
					FROM model_call_contexts WHERE agent_id = $1 AND state = 'failed'`, launch.Agent.ID).
					Scan(&code, &recovery))
				require.Equal(t, preSendErrorCodeInitializeMCPFailed, code)
				require.Equal(t, "retry", recovery)
				return
			}
			require.Len(t, modelClient.prepared, 2)
			require.Contains(t, toolSpecSet(modelClient.prepared[1].ToolSpecs), toolName)
			conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, kernelTestProjectID, launch.Agent.ID, "docs")
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, executionstore.MCPConnectionStateReady, conn.State)
			require.Equal(t, tc.wantSession, conn.MCPSessionID)
			require.Empty(t, conn.InitializeError)
		})
	}
}

func TestAgentExecutorAppliesMCPConfigChangeAfterPendingTool(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	oldSource := `
instruction: Use MCP tools.
model:
  provider_config: openai-prod
  name: test-model
mcp:
  docs:
    url: https://old.example.com/mcp
    permission:
      mode: always_allow
`
	profile := fixture.createConfigAndProfileBookmark(t, ctx, "Kernel MCP Config Change", "kernel-mcp-config-change",
		oldSource)
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      kernelTestProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     kernelTestUserPrincipal(kernelTestUserID),
		IdempotencyKey: "kernel-mcp-config-change-launch",
	})
	require.NoError(t, err, "launch agent")
	newSource := strings.Replace(oldSource, "https://old.example.com/mcp", "https://new.example.com/mcp", 1)
	compiled := fixture.compileAgentYAMLResolved(t, ctx, newSource)
	nextConfig := executionstore.CreateAgentConfigInput{
		ProjectID:               kernelTestProjectID,
		Source:                  newSource,
		SourceFormat:            "yaml",
		ConfiguredModelID:       parseConfiguredModelID(t, compiled),
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	}
	var changeErr error
	modelClient := &sequenceKernelModel{
		providerModelSlug: "test-model",
		responses: []model.Response{
			{
				ID:         "resp-mcp-config-change-tool",
				StopReason: model.StopReasonToolUse,
				Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{{
					ID:    "call_mcp_config_change",
					Name:  toolcatalog.MCPRuntimeToolName("docs", "greet"),
					Input: json.RawMessage(`{"name":"Ada"}`),
				}}),
			},
			{
				ID:         "resp-mcp-config-change-final",
				Content:    []model.ResponsePart{{Type: "text", Text: "done"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
		afterRespond: func(response model.Response) {
			if response.ID != "resp-mcp-config-change-tool" {
				return
			}
			_, changeErr = fixture.Store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
				CreateAgentConfigInput: nextConfig,
				AgentID:                launch.Agent.ID,
				Reason:                 "test_mcp_config_change",
				IdempotencyKey:         "kernel-mcp-config-change-live",
			})
		},
	}
	mcpClient := &fakeKernelMCPClient{
		protocolVersion:    mcp.LegacyProtocolVersion,
		initializeAgentIDs: []string{"remote-session-1", "remote-session-2"},
		tools: []*sdkmcp.Tool{{
			Name: "greet", Description: "say hi", InputSchema: map[string]any{"type": "object"},
		}},
		callToolResult: &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "hello"}}},
	}
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		MCP:           mcpClient,
		ToolExecutor:  tools.Executor{Store: fixture.Store, MCP: mcpClient},
		Now:           func() time.Time { return now.Add(3 * time.Millisecond) },
	}
	input := fixture.admitContentInputTurn(t, ctx, launch.Agent.ID, kernelTestUserID,
		"use mcp while its config changes", now.Add(2*time.Millisecond))
	executeAsyncToolTurn(t, ctx, fixture, executor, input)
	require.NoError(t, changeErr, "change mcp config")
	require.Equal(t, 2, mcpClient.initializeCount, "unexpected mcp calls")
	require.Equal(t, 1, mcpClient.callToolCount, "unexpected mcp calls")
	require.Len(t, mcpClient.callToolConns, 1, "unexpected mcp calls")
	called := mcpClient.callToolConns[0]
	if called.EndpointURL != "https://old.example.com/mcp" || called.MCPSessionID != "remote-session-1" {
		t.Fatalf("pending tool used changed mcp connection: %+v", called)
	}
	conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, kernelTestProjectID, launch.Agent.ID, "docs")
	require.NoError(t, err, "load changed mcp connection")
	require.True(t, found, "load changed mcp connection")
	if conn.EndpointURL != "https://new.example.com/mcp" || conn.State != executionstore.MCPConnectionStateReady ||
		conn.MCPSessionID != "remote-session-2" {
		t.Fatalf("new model round did not initialize changed mcp connection: %+v", conn)
	}
}

func TestAgentExecutorMCPRefreshFailureCompletesToolAndRemovesMCPTools(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	user, err := storagetest.CreateVerifiedUser(ctx, fixture.Pool, storagetest.CreateVerifiedUserInput{
		Email:       "kernel-mcp-refresh-failure@example.com",
		DisplayName: "Kernel MCP Refresh Failure User",
	})
	require.NoError(t, err, "create user")
	sourceYAML := `
instruction: Use MCP tools.
model:
  provider_config: openai-prod
  name: test-model
mcp:
  docs:
    url: https://example.com/mcp
    permission:
      mode: always_allow
`
	agent := fixture.createConfigAndProfileBookmark(t, ctx, "Kernel MCP Refresh Failure",
		"kernel-mcp-refresh-failure-agent", sourceYAML)
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      kernelTestProjectID,
		ProfileID:      agent.ID,
		AgentConfigID:  agent.CurrentConfigID,
		LaunchedBy:     kernelTestUserPrincipal(user.ID),
		IdempotencyKey: "kernel-mcp-refresh-failure-agent",
	})
	require.NoError(t, err, "launch agent")
	input := fixture.admitContentInputTurn(t, ctx, launch.Agent.ID, kernelTestUserID, "use mcp failure",
		now.Add(2*time.Millisecond))
	modelClient := &sequenceKernelModel{
		providerModelSlug: "test-model",
		errs: []error{
			nil,
			model.ProviderError{
				Kind:    model.ErrorKindTransient,
				Source:  "test-provider",
				Message: "retry the post-tool model call",
			},
			nil,
		},
		responses: []model.Response{
			{
				ID:         "resp-mcp-failed-tool",
				StopReason: model.StopReasonToolUse,
				Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
					{
						ID:    "call_mcp_failed_greet",
						Name:  toolcatalog.MCPRuntimeToolName("docs", "greet"),
						Input: json.RawMessage(`{"name":"Ada"}`),
					},
				}),
			},
			{
				ID:         "resp-mcp-failed-final",
				Content:    []model.ResponsePart{{Type: "text", Text: "continued after mcp failure"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	mcpClient := &fakeKernelMCPClient{
		agentID:            "remote-session-recovered",
		protocolVersion:    mcp.LegacyProtocolVersion,
		initializeAgentIDs: []string{"remote-session-1"},
		tools: []*sdkmcp.Tool{{
			Name: "greet", Description: "say hi", InputSchema: map[string]any{"type": "object"},
		}},
		callToolErrors: []error{mcp.ErrSessionExpired},
		failInitializeSequences: map[string][]error{
			"https://example.com/mcp": {nil, &mcp.HTTPError{Status: http.StatusUnauthorized}},
		},
	}
	currentNow := now.Add(3 * time.Millisecond)
	executor := AgentExecutor{
		Store:           fixture.Store,
		ModelResolver:   liveTestModelResolver(fixture.Store, modelClient),
		MCP:             mcpClient,
		ToolExecutor:    tools.Executor{Store: fixture.Store, MCP: mcpClient},
		Now:             func() time.Time { return currentNow },
		ModelRetryDelay: immediateKernelModelRetryDelay,
	}
	continuation := executeAsyncToolTurn(t, ctx, fixture, executor, input)
	retry := continueTurnOnNewLeaseForKernelTest(t, ctx, fixture, continuation, now.Add(time.Hour))
	currentNow = retry.Now
	require.NoError(t, executor.ExecuteModelWork(ctx, retry), "execute retried continuation")
	require.Equal(t, 3, modelClient.preparedCount(), "prepared")
	requireKernelToolNames(t, modelClient.prepared[0].ToolSpecs,
		toolcatalog.ToolNameStorageList, toolcatalog.ToolNameStorageRead, toolcatalog.ToolNameStorageSearch,
		toolcatalog.MCPRuntimeToolName("docs", "greet"))
	for _, prepared := range modelClient.prepared[1:] {
		requireKernelToolNames(t, prepared.ToolSpecs,
			toolcatalog.ToolNameStorageList, toolcatalog.ToolNameStorageRead, toolcatalog.ToolNameStorageSearch)
	}
	require.Equal(t, 2, mcpClient.initializeCount, "same-turn model retry reinitialized failed mcp connection: initialize")
	conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, kernelTestProjectID, launch.Agent.ID, "docs")
	require.NoError(t, err, "load failed mcp connection")
	require.True(t, found, "load failed mcp connection")
	require.Equal(t, executionstore.MCPConnectionStateFailed, conn.State, "unexpected failed mcp connection: %+v", conn)
	require.Contains(t, conn.InitializeError, "unexpected HTTP status 401", "unexpected failed mcp connection: %+v", conn)
	var toolResult string
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT block.structured_data::text
FROM tool_call_read_projection call
JOIN tool_call_results result
	  ON result.agent_id = call.agent_id
 AND result.tool_call_id = call.id
JOIN content_blocks block
	  ON block.agent_id = result.agent_id
 AND block.owner_tool_call_result_id = result.id
 AND block.block_kind = 'structured_data'
WHERE call.project_id = $1
  AND call.agent_id = $2
  AND call.provider_call_id = 'call_mcp_failed_greet'
  AND call.state = 'completed'
ORDER BY block.ordinal
LIMIT 1
`, kernelTestProjectID, launch.Agent.ID).Scan(&toolResult), "load mcp failure tool result")
	if !strings.Contains(toolResult, `"error_code": "mcp_connection_failed"`) &&
		!strings.Contains(toolResult, `"error_code":"mcp_connection_failed"`) {
		t.Fatalf("tool result should report mcp connection failure, got %s", toolResult)
	}
}

func TestAgentExecutorMCPInitializationFailuresStoreConnectionErrorWithoutBlocking(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	user, err := storagetest.CreateVerifiedUser(ctx, fixture.Pool, storagetest.CreateVerifiedUserInput{
		Email:       "kernel-mcp-failure@example.com",
		DisplayName: "Kernel MCP Failure User",
	})
	require.NoError(t, err, "create user")
	sourceYAML := `
instruction: Continue even if one MCP server fails.
model:
  provider_config: openai-prod
  name: test-model
mcp:
  bad:
    url: https://example.com/bad-mcp
    permission:
      mode: always_allow
  good:
    url: https://example.com/good-mcp
    permission:
      mode: always_allow
`
	agent := fixture.createConfigAndProfileBookmark(t, ctx, "Kernel MCP Failure", "kernel-mcp-failure-agent",
		sourceYAML)
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      kernelTestProjectID,
		ProfileID:      agent.ID,
		AgentConfigID:  agent.CurrentConfigID,
		LaunchedBy:     kernelTestUserPrincipal(user.ID),
		IdempotencyKey: "kernel-mcp-failure-agent",
	})
	require.NoError(t, err, "launch agent")
	require.Len(t, launch.MCPConnections, 2, "expected two mcp connections")
	input := fixture.admitContentInputTurn(t, ctx, launch.Agent.ID, kernelTestUserID, "hello", now.Add(2*time.Millisecond))
	modelClient := &sequenceKernelModel{
		providerModelSlug: "test-model",
		responses: []model.Response{
			{
				ID:         "resp-mcp-failure",
				Content:    []model.ResponsePart{{Type: "text", Text: "continued"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	mcpClient := &fakeKernelMCPClient{
		agentID:         "remote-session",
		protocolVersion: mcp.LegacyProtocolVersion,
		tools: []*sdkmcp.Tool{{
			Name: "greet", Description: "say hi", InputSchema: map[string]any{"type": "object"},
		}},
		failInitializeEndpoints: map[string]error{
			"https://example.com/bad-mcp": &mcp.HTTPError{Status: http.StatusUnauthorized},
		},
	}
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		MCP:           mcpClient,
		Now:           func() time.Time { return now.Add(3 * time.Millisecond) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, input), "execute turn")
	require.Equal(t, 1, modelClient.preparedCount(), "expected model generation to continue")
	requireKernelToolNames(t, modelClient.prepared[0].ToolSpecs,
		toolcatalog.ToolNameStorageList, toolcatalog.ToolNameStorageRead, toolcatalog.ToolNameStorageSearch,
		toolcatalog.MCPRuntimeToolName("good", "greet"))
	require.Equal(t, 2, mcpClient.initializeCount,
		"non-retryable auth failure should only be attempted once per server, got initialize")
	good, found, err := fixture.Store.Execution().GetMCPConnection(ctx, kernelTestProjectID, launch.Agent.ID, "good")
	require.NoError(t, err, "load good mcp connection")
	require.True(t, found, "load good mcp connection")
	require.Equal(t, executionstore.MCPConnectionStateReady, good.State, "good mcp connection should be ready, got %+v",
		good)
	bad, found, err := fixture.Store.Execution().GetMCPConnection(ctx, kernelTestProjectID, launch.Agent.ID, "bad")
	require.NoError(t, err, "load bad mcp connection")
	require.True(t, found, "load bad mcp connection")
	if bad.State != executionstore.MCPConnectionStateFailed ||
		!strings.Contains(bad.InitializeError, "unexpected HTTP status 401") {
		t.Fatalf("bad mcp connection should store initialize failure, got %+v", bad)
	}
	var count int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
	FROM agent_events event
	JOIN agents agent ON agent.id = event.agent_id
	WHERE agent.project_id = $1
	  AND event.agent_id = $2
	  AND event.event_kind NOT IN ('agent_input', 'model_output', 'tool_result')
`, kernelTestProjectID, launch.Agent.ID).Scan(&count), "query unsupported agent events")
	require.Equal(t, 0, count, "mcp initialization failure should not append unsupported inline error events")
}

func TestAgentExecutorSharesStatelessCatalogAcrossAgents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	user, err := storagetest.CreateVerifiedUser(ctx, fixture.Pool, storagetest.CreateVerifiedUserInput{
		Email:       "kernel-mcp-stateless@example.com",
		DisplayName: "Kernel MCP Stateless User",
	})
	require.NoError(t, err, "create user")
	sourceYAML := `
instruction: Use MCP tools.
model:
  provider_config: openai-prod
  name: test-model
mcp:
  docs:
    url: https://stateless.example.com/mcp
    permission:
      mode: always_allow
`
	mcpClient := &fakeKernelMCPClient{
		stateless:  true,
		toolsTTLMs: 60_000,
		tools: []*sdkmcp.Tool{
			{Name: "greet", Description: "say hi", InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name":   map[string]any{"type": "string"},
					"region": map[string]any{"type": "string", "x-mcp-header": "Region"},
				},
			}},
		},
		callToolResult: &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "hello"}}},
	}
	launchAgent := func(name, key string) executionstore.LaunchAgentResult {
		t.Helper()
		agent := fixture.createConfigAndProfileBookmark(t, ctx, name, key, sourceYAML)
		launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
			ProjectID:      kernelTestProjectID,
			ProfileID:      agent.ID,
			AgentConfigID:  agent.CurrentConfigID,
			LaunchedBy:     kernelTestUserPrincipal(user.ID),
			IdempotencyKey: key,
		})
		require.NoError(t, err, "launch %s", name)
		return launch
	}
	first := launchAgent("Kernel MCP Stateless A", "kernel-mcp-stateless-a")
	second := launchAgent("Kernel MCP Stateless B", "kernel-mcp-stateless-b")

	firstInput := fixture.admitContentInputTurn(t, ctx, first.Agent.ID, kernelTestUserID, "use mcp",
		now.Add(2*time.Millisecond))
	firstModel := &sequenceKernelModel{
		providerModelSlug: "test-model",
		responses: []model.Response{
			{
				ID:         "resp-stateless-tool",
				StopReason: model.StopReasonToolUse,
				Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
					{
						ID:    "call_stateless_greet",
						Name:  toolcatalog.MCPRuntimeToolName("docs", "greet"),
						Input: json.RawMessage(`{"name":"Ada","region":"us-west1"}`),
					},
				}),
			},
			{
				ID:         "resp-stateless-final",
				Content:    []model.ResponsePart{{Type: "text", Text: "done after stateless mcp"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	firstExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, firstModel),
		MCP:           mcpClient,
		ToolExecutor:  tools.Executor{Store: fixture.Store, MCP: mcpClient},
		Now:           func() time.Time { return now.Add(3 * time.Millisecond) },
	}
	_ = executeAsyncToolTurn(t, ctx, fixture, firstExecutor, firstInput)

	require.Equal(t, 1, mcpClient.discoverCount, "unexpected mcp calls after first agent")
	require.Equal(t, 1, mcpClient.listToolsCount, "unexpected mcp calls after first agent")
	require.Equal(t, 0, mcpClient.initializeCount, "unexpected mcp calls after first agent")
	require.Equal(t, 0, mcpClient.notifyCount, "unexpected mcp calls after first agent")
	require.Equal(t, 1, mcpClient.callToolCount, "unexpected mcp calls after first agent")
	require.Len(t, mcpClient.callToolConns, 1, "stateless tool call used a session")
	require.Empty(t, mcpClient.callToolConns[0].MCPSessionID, "stateless tool call used a session")
	require.True(t, mcpClient.callToolConns[0].Stateless(), "stateless tool call used a session")
	call := mcpClient.callToolCalls[0]
	if call.Name != "greet" || len(call.Headers) != 1 || call.Headers[0].Name != "Region" {
		t.Fatalf("stateless tool call did not carry header annotations: %+v", call)
	}
	firstConn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, kernelTestProjectID, first.Agent.ID, "docs")
	require.NoError(t, err, "load first connection")
	require.True(t, found, "load first connection")
	if firstConn.State != executionstore.MCPConnectionStateReady || firstConn.MCPSessionID != "" ||
		firstConn.ProtocolVersion != mcp.StatelessProtocolVersion || !firstConn.UsesCatalog() ||
		firstConn.RequestSequence != 1 || firstConn.Instructions != "fake stateless server" {
		t.Fatalf("unexpected stateless connection: %+v", firstConn)
	}

	secondInput := fixture.admitContentInputTurn(t, ctx, second.Agent.ID, kernelTestUserID, "hello",
		now.Add(4*time.Millisecond))
	secondModel := &sequenceKernelModel{
		providerModelSlug: "test-model",
		responses: []model.Response{
			{
				ID:         "resp-stateless-b",
				Content:    []model.ResponsePart{{Type: "text", Text: "done"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	secondExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, secondModel),
		MCP:           mcpClient,
		Now:           func() time.Time { return now.Add(5 * time.Millisecond) },
	}
	require.NoError(t, secondExecutor.ExecuteModelWork(ctx, secondInput), "execute second agent turn")
	require.Equal(t, 1, mcpClient.discoverCount, "second agent should reuse the cached catalog")
	require.Equal(t, 1, mcpClient.listToolsCount, "second agent should reuse the cached catalog")
	require.Equal(t, 1, secondModel.preparedCount())
	requireKernelToolNames(t, secondModel.prepared[0].ToolSpecs,
		toolcatalog.ToolNameStorageList, toolcatalog.ToolNameStorageRead, toolcatalog.ToolNameStorageSearch,
		toolcatalog.MCPRuntimeToolName("docs", "greet"))
	secondConn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, kernelTestProjectID, second.Agent.ID, "docs")
	require.NoError(t, err, "load second connection")
	require.True(t, found, "load second connection")
	if !secondConn.UsesCatalog() || *secondConn.CatalogID != *firstConn.CatalogID ||
		secondConn.State != executionstore.MCPConnectionStateReady {
		t.Fatalf("second agent bound a different catalog: first=%+v second=%+v", firstConn, secondConn)
	}
}

func TestAgentExecutorSharesSessionBasedCatalogAcrossAgents(t *testing.T) {
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	user, err := storagetest.CreateVerifiedUser(ctx, fixture.Pool, storagetest.CreateVerifiedUserInput{
		Email:       "kernel-mcp-legacy-shared@example.com",
		DisplayName: "Kernel MCP Legacy Shared User",
	})
	require.NoError(t, err, "create user")
	sourceYAML := `
instruction: Use MCP tools.
model:
  provider_config: openai-prod
  name: test-model
mcp:
  docs:
    url: https://legacy.example.com/mcp
    permission:
      mode: always_allow
`
	mcpClient := &fakeKernelMCPClient{
		callToolResult:     &sdkmcp.CallToolResult{},
		initializeAgentIDs: []string{"session-a", "session-b"},
		protocolVersion:    mcp.LegacyProtocolVersion,
		tools: []*sdkmcp.Tool{{
			Name: "greet", Description: "say hi", InputSchema: map[string]any{"type": "object"},
		}},
	}
	deferSessions := true
	runAgent := func(t *testing.T, name, key string, at time.Duration) executionstore.MCPConnectionRecord {
		t.Helper()
		agent := fixture.createConfigAndProfileBookmark(t, ctx, name, key, sourceYAML)
		launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
			ProjectID:      kernelTestProjectID,
			ProfileID:      agent.ID,
			AgentConfigID:  agent.CurrentConfigID,
			LaunchedBy:     kernelTestUserPrincipal(user.ID),
			IdempotencyKey: key,
		})
		require.NoError(t, err, "launch %s", name)
		input := fixture.admitContentInputTurn(t, ctx, launch.Agent.ID, kernelTestUserID, "hello", now.Add(at))
		modelClient := &sequenceKernelModel{
			providerModelSlug: "test-model",
			responses: []model.Response{
				{
					ID:         "resp-" + key,
					Content:    []model.ResponsePart{{Type: "text", Text: "done"}},
					StopReason: model.StopReasonEndTurn,
				},
			},
		}
		executor := AgentExecutor{
			Store:            fixture.Store,
			ModelResolver:    liveTestModelResolver(fixture.Store, modelClient),
			MCP:              mcpClient,
			DeferMCPSessions: deferSessions,
			Now:              func() time.Time { return now.Add(at + time.Millisecond) },
		}
		require.NoError(t, executor.ExecuteModelWork(ctx, input), "execute %s", name)
		require.Equal(t, 1, modelClient.preparedCount(), name)
		requireKernelToolNames(t, modelClient.prepared[0].ToolSpecs,
			toolcatalog.ToolNameStorageList, toolcatalog.ToolNameStorageRead, toolcatalog.ToolNameStorageSearch,
			toolcatalog.MCPRuntimeToolName("docs", "greet"))
		conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, kernelTestProjectID, launch.Agent.ID, "docs")
		require.NoError(t, err, "load %s", name)
		require.True(t, found, "load %s", name)
		return conn
	}
	first := runAgent(t, "Kernel MCP Legacy A", "kernel-mcp-legacy-a", 2*time.Millisecond)
	second := runAgent(t, "Kernel MCP Legacy B", "kernel-mcp-legacy-b", 4*time.Millisecond)

	require.Equal(t, 1, mcpClient.discoverCount, "unexpected mcp calls")
	require.Equal(t, 1, mcpClient.initializeCount, "unexpected mcp calls")
	require.Equal(t, 1, mcpClient.notifyCount, "unexpected mcp calls")
	require.Equal(t, 1, mcpClient.listToolsCount, "unexpected mcp calls")
	require.Equal(t, "session-a", first.MCPSessionID, "each agent must keep its own session")
	require.True(t, second.SessionDeferred)
	require.Empty(t, second.MCPSessionID)
	if !first.UsesCatalog() || !second.UsesCatalog() || *first.CatalogID != *second.CatalogID {
		t.Fatalf("agents did not share the catalog: first=%+v second=%+v", first, second)
	}
	require.Equal(t, int64(2), first.RequestSequence, "request sequences")
	require.Equal(t, int64(1), second.RequestSequence, "request sequences")

	catalogRefreshError := func(t *testing.T) string {
		t.Helper()
		var refreshError string
		require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT refresh_error FROM mcp_server_catalogs WHERE id = $1`,
			*first.CatalogID).Scan(&refreshError))
		return refreshError
	}
	expireCatalogTools := func(t *testing.T) {
		t.Helper()
		_, err := fixture.Pool.Exec(ctx,
			`UPDATE mcp_server_catalogs
			 SET tools_expires_at = statement_timestamp() - interval '1 second'
			 WHERE id = $1`, *first.CatalogID,
		)
		require.NoError(t, err)
	}
	agent, err := fixture.Store.Execution().GetAgentInProject(ctx, kernelTestProjectID, first.AgentID)
	if err != nil {
		t.Fatal(err)
	}
	server := launchedMCPServer(t, ctx, fixture, agent.CurrentConfigID)
	manager := mcp.Manager{
		DeferLegacySessions: true,
		Execution:           fixture.Store.Execution(),
		Secrets:             fixture.Store.Secrets(),
		Client:              mcpClient,
		Backoff:             func(int) time.Duration { return 0 },
	}
	ensure := func(ctx context.Context, conn executionstore.MCPConnectionRecord) (mcp.ConnectionResult, error) {
		return manager.EnsureConnection(ctx, kernelTestOrgID, kernelTestProjectID, conn.AgentID, conn, server,
			mcp.TriggerTurnStart)
	}

	call := func(conn executionstore.MCPConnectionRecord) error {
		_, err := manager.CallTool(ctx, mcp.ToolCallInput{
			OrgID: kernelTestOrgID, ProjectID: kernelTestProjectID, AgentID: conn.AgentID,
			Conn: conn, Server: server, Name: "greet",
		})
		return err
	}

	t.Run("concurrent first calls use one session", func(t *testing.T) {
		result, err := ensure(ctx, second)
		require.NoError(t, err)
		require.True(t, result.Conn.SessionDeferred)
		require.Equal(t, 1, mcpClient.initializeCount)
		store := fixture.Store.Execution()
		_, changed, err := store.BeginMCPConnectionInitialization(ctx, kernelTestProjectID, second.AgentID, second.ID)
		require.NoError(t, err)
		require.False(t, changed)
		_, err = store.MarkMCPConnectionInitializationFailed(ctx, kernelTestProjectID,
			second.AgentID, second.ID, 1, "late cold initializer", false)
		require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict)
		errs := make(chan error, 6)
		for range cap(errs) {
			go func() { errs <- call(second) }()
		}
		for range cap(errs) {
			require.NoError(t, <-errs)
		}
		require.NoError(t, call(second), "stale snapshot after another call opened the session")
		require.Equal(t, 2, mcpClient.initializeCount)
		require.Equal(t, 2, mcpClient.notifyCount)
		require.Equal(t, 1, mcpClient.discoverCount)
		require.Equal(t, 1, mcpClient.listToolsCount)
		require.Len(t, mcpClient.callToolConns, cap(errs)+1)
		for _, conn := range mcpClient.callToolConns {
			require.Equal(t, "session-b", conn.MCPSessionID)
		}
	})

	t.Run("an expired opener cannot fail the session that replaced it", func(t *testing.T) {
		conn := runAgent(t, "No session ID", "kernel-mcp-no-id", 6*time.Millisecond)
		store := fixture.Store.Execution()
		old, claimed, err := store.ClaimDeferredMCPSession(ctx, kernelTestProjectID, conn.AgentID, conn, time.Minute)
		require.NoError(t, err)
		require.True(t, claimed)
		_, err = fixture.Pool.Exec(ctx, `UPDATE agent_mcp_connections
			SET session_open_lease_expires_at = statement_timestamp() WHERE id = $1`, conn.ID)
		require.NoError(t, err)
		mcpClient.initializeAgentIDs = []string{""}
		before := mcpClient.initializeCount
		require.NoError(t, call(conn))
		_, err = store.MarkMCPConnectionInitializationFailed(ctx, kernelTestProjectID,
			conn.AgentID, conn.ID, old.Generation, "late failure", false)
		require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict)
		require.NoError(t, call(conn))
		require.Equal(t, before+1, mcpClient.initializeCount)
		opened, found, err := store.GetMCPConnectionByID(ctx, kernelTestProjectID, conn.AgentID, conn.ID)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, executionstore.MCPConnectionStateReady, opened.State)
		require.False(t, opened.SessionDeferred)
		require.Empty(t, opened.MCPSessionID)
	})

	t.Run("losing the bound catalog stops waiters and fences the abandoned opener", func(t *testing.T) {
		conn := runAgent(t, "Unbound", "kernel-mcp-unbound", 7*time.Millisecond)
		store := fixture.Store.Execution()
		owner, claimed, err := store.ClaimDeferredMCPSession(ctx, kernelTestProjectID, conn.AgentID, conn, time.Minute)
		require.NoError(t, err)
		require.True(t, claimed)
		_, err = fixture.Pool.Exec(ctx, `UPDATE agent_mcp_connections
			SET catalog_id = NULL, session_open_lease_expires_at = statement_timestamp() WHERE id = $1`, conn.ID)
		require.NoError(t, err)
		current, claimed, err := store.ClaimDeferredMCPSession(ctx, kernelTestProjectID, conn.AgentID, conn, time.Minute)
		require.NoError(t, err)
		require.False(t, claimed)
		require.False(t, current.SessionDeferred)
		begun, changed, err := store.BeginMCPConnectionInitialization(ctx, kernelTestProjectID, conn.AgentID, conn.ID)
		require.NoError(t, err)
		require.True(t, changed)
		require.Greater(t, begun.Generation, owner.Generation)
	})

	t.Run("without the rollout flag a warm agent still opens its session", func(t *testing.T) {
		deferSessions = false
		defer func() { deferSessions = true }()
		before := mcpClient.initializeCount
		conn := runAgent(t, "Eager", "kernel-mcp-eager", 7*time.Millisecond)
		require.False(t, conn.SessionDeferred)
		require.Equal(t, before+1, mcpClient.initializeCount)
	})

	t.Run("authority loss and caller timeout leave the session available to another caller", func(t *testing.T) {
		conn := runAgent(t, "Released", "kernel-mcp-released", 8*time.Millisecond)
		before := mcpClient.initializeCount
		checks := 0
		_, err := manager.CallTool(ctx, mcp.ToolCallInput{
			OrgID: kernelTestOrgID, ProjectID: kernelTestProjectID, AgentID: conn.AgentID,
			Conn: conn, Server: server, Name: "greet",
			BeforeSend: func(context.Context) error {
				checks++
				if checks > 1 {
					return storeerr.ErrStateTransitionConflict
				}
				return nil
			},
		})
		require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict)
		require.Equal(t, before, mcpClient.initializeCount)
		caller, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		slow := manager
		slow.Backoff = func(int) time.Duration { return time.Second }
		mcpClient.failInitializeEndpoints = map[string]error{conn.EndpointURL: context.DeadlineExceeded}
		_, err = slow.CallTool(caller, mcp.ToolCallInput{
			OrgID: kernelTestOrgID, ProjectID: kernelTestProjectID, AgentID: conn.AgentID,
			Conn: conn, Server: server, Name: "greet",
		})
		mcpClient.failInitializeEndpoints = nil
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.False(t, mcp.InitializationRecorded(err))
		require.NoError(t, call(conn))
	})

	for _, tc := range []struct {
		name      string
		cause     error
		retryable bool
	}{
		{"unauthorized", &mcp.HTTPError{Status: http.StatusUnauthorized}, false},
		{"unavailable", &mcp.HTTPError{Status: http.StatusServiceUnavailable}, true},
		{"expired", mcp.ErrSessionExpired, false},
		{"timeout", context.DeadlineExceeded, true},
	} {
		t.Run("opener and waiter agree on "+tc.name, func(t *testing.T) {
			conn := runAgent(t, tc.name, "kernel-mcp-"+tc.name, 9*time.Millisecond)
			before := mcpClient.callToolCount
			mcpClient.failInitializeEndpoints = map[string]error{conn.EndpointURL: tc.cause}
			defer func() { mcpClient.failInitializeEndpoints = nil }()
			openerErr := call(conn)
			waiter, waiterErr := manager.EnsureConnection(ctx, kernelTestOrgID, kernelTestProjectID, conn.AgentID,
				conn, server, mcp.TriggerSessionOpen)
			require.True(t, waiter.Changed)
			require.Equal(t, executionstore.MCPConnectionStateFailed, waiter.Conn.State)
			for _, err := range []error{openerErr, waiterErr} {
				message, retryable, recorded := mcp.RecordedInitializationFailure(err)
				require.True(t, recorded)
				require.Contains(t, message, tc.cause.Error())
				require.Equal(t, tc.retryable, retryable)
			}
			require.Equal(t, before, mcpClient.callToolCount)
			require.Empty(t, catalogRefreshError(t))
		})
	}

	t.Run("internal diagnostics stay private on replay", func(t *testing.T) {
		conn := runAgent(t, "Private", "kernel-mcp-private", 9*time.Millisecond)
		mcpClient.failInitializeEndpoints = map[string]error{
			conn.EndpointURL: errors.Join(mcp.ErrInternal, errors.New("private store error")),
		}
		defer func() { mcpClient.failInitializeEndpoints = nil }()
		require.ErrorIs(t, call(conn), mcp.ErrInternal)
		result, err := manager.EnsureConnection(ctx, kernelTestOrgID, kernelTestProjectID, conn.AgentID,
			conn, server, mcp.TriggerSessionOpen)
		require.ErrorIs(t, err, mcp.ErrInternal)
		require.Empty(t, result.Conn.InitializeError)
		require.True(t, result.Conn.InitRetryable)
		_, _, public := mcp.RecordedInitializationFailure(err)
		require.False(t, public)
	})

	t.Run("missing credentials invalidate deferred tools", func(t *testing.T) {
		conn := runAgent(t, "Revoked", "kernel-mcp-revoked", 9*time.Millisecond)
		revoked := server
		revoked.Auth = &agentconfig.RuntimeMCPAuth{Type: agentconfig.MCPAuthTypeBearer, SecretID: uuid.New()}
		hash, err := executionstore.MCPServerConfigHash(revoked)
		require.NoError(t, err)
		conn.ConfigHash = hash
		_, err = fixture.Pool.Exec(ctx, "UPDATE agent_mcp_connections SET config_hash = $2 WHERE id = $1", conn.ID, hash)
		require.NoError(t, err)
		result, err := manager.EnsureConnection(ctx, kernelTestOrgID, kernelTestProjectID, conn.AgentID,
			conn, revoked, mcp.TriggerTurnStart)
		require.True(t, mcp.InitializationRecorded(err))
		require.Equal(t, executionstore.MCPConnectionStateFailed, result.Conn.State)
		require.False(t, result.Conn.UsesCatalog())
		require.Contains(t, result.Conn.InitializeError, "read mcp auth secret")
	})

	t.Run("expired session during a turn-start refresh reopens the session", func(t *testing.T) {
		expireCatalogTools(t)
		mcpClient.initializeAgentIDs = []string{"session-a2"}
		mcpClient.listToolsErrors = []error{mcp.ErrSessionExpired}
		initializations, lists := mcpClient.initializeCount, mcpClient.listToolsCount
		result, err := ensure(ctx, first)
		require.NoError(t, err, "ensure after session expiry: %+v", result)
		require.True(t, result.Ready, "ensure after session expiry: %+v", result)
		if result.Conn.MCPSessionID != "session-a2" || result.Conn.State != executionstore.MCPConnectionStateReady {
			t.Fatalf("session was not reopened: %+v", result.Conn)
		}
		require.Equal(t, initializations+1, mcpClient.initializeCount, "initializes")
		require.Equal(t, lists+2, mcpClient.listToolsCount, "tool lists")
		require.Equal(t, "", catalogRefreshError(t), "session expiry was recorded against the shared catalog")
		first = result.Conn
	})

	t.Run("caller cancellation during a fetch does not fail the shared catalog", func(t *testing.T) {
		expireCatalogTools(t)
		callerCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		mcpClient.beforeListTools = func(fetchCtx context.Context) error {
			cancel()
			return fetchCtx.Err()
		}
		defer func() { mcpClient.beforeListTools = nil }()
		if _, err := ensure(callerCtx, first); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled caller: %v", err)
		}
		require.Equal(t, "", catalogRefreshError(t), "caller cancellation was recorded against the shared catalog")
		result, err := ensure(ctx, second)
		require.NoError(t, err, "other agent after canceled refresh: %+v", result)
		require.True(t, result.Ready, "other agent after canceled refresh: %+v", result)
	})

	t.Run("a session opener waits for a failed shared catalog to recover", func(t *testing.T) {
		conn := runAgent(t, "Recovery", "kernel-mcp-recovery", 10*time.Millisecond)
		mcpClient.listToolsErrors = []error{&mcp.HTTPError{Status: http.StatusServiceUnavailable}}
		_, err := manager.DiscoverTools(ctx, kernelTestOrgID, kernelTestProjectID, conn.EndpointURL, nil)
		require.Error(t, err)
		store := fixture.Store.Execution()
		failed, found, err := store.GetMCPConnectionByID(ctx, kernelTestProjectID, conn.AgentID, conn.ID)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, executionstore.MCPConnectionStateFailed, failed.State)
		require.True(t, failed.SessionDeferred)
		require.True(t, failed.InitRetryable)
		_, changed, err := store.BeginMCPConnectionInitialization(ctx, kernelTestProjectID, conn.AgentID, conn.ID)
		require.NoError(t, err)
		require.False(t, changed)

		owner := uuid.New()
		catalog, acquired, err := store.AcquireMCPServerCatalogRefreshLease(ctx,
			executionstore.AcquireMCPServerCatalogRefreshLeaseInput{
				Identity:   executionstore.MCPServerCatalogIdentity{OrgID: kernelTestOrgID, EndpointURL: conn.EndpointURL},
				OwnerToken: owner,
				TTL:        time.Minute,
			})
		require.NoError(t, err)
		require.True(t, acquired)
		opener := manager
		opener.CatalogRefreshWait = func(attempt int) time.Duration {
			require.Zero(t, attempt)
			require.NoError(t, store.ReleaseMCPServerCatalogRefreshLease(ctx, kernelTestOrgID, catalog.ID, owner))
			return 0
		}
		recovered, err := opener.EnsureConnection(ctx, kernelTestOrgID, kernelTestProjectID, conn.AgentID,
			failed, server, mcp.TriggerSessionOpen)
		require.NoError(t, err)
		require.True(t, recovered.Ready)
		require.Equal(t, executionstore.MCPConnectionStateReady, recovered.Conn.State)
		require.Greater(t, recovered.Conn.CatalogRevision, catalog.Revision)
		require.Greater(t, recovered.Conn.Generation, conn.Generation)
		require.False(t, recovered.Conn.InitRetryable)
	})

	t.Run("turn refresh waits for the opener and a removed tool is never dispatched", func(t *testing.T) {
		conn := runAgent(t, "Refresh", "kernel-mcp-refresh", 10*time.Millisecond)
		store := fixture.Store.Execution()
		owner, claimed, err := store.ClaimDeferredMCPSession(ctx, kernelTestProjectID, conn.AgentID, conn, time.Minute)
		require.NoError(t, err)
		require.True(t, claimed)
		expireCatalogTools(t)
		before := mcpClient.initializeCount
		waitCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		_, err = ensure(waitCtx, owner)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, before, mcpClient.initializeCount)
		current, found, err := store.GetMCPConnectionByID(ctx, kernelTestProjectID, conn.AgentID, conn.ID)
		require.NoError(t, err)
		require.True(t, found)
		require.True(t, current.SessionDeferred)
		require.Equal(t, owner.Generation, current.Generation)
		require.NoError(t, store.ReleaseDeferredMCPSession(ctx, kernelTestProjectID, conn.AgentID, owner))
		original := mcpClient.tools
		mcpClient.tools = nil
		calls := mcpClient.callToolCount
		err = call(conn)
		mcpClient.tools = original
		require.ErrorContains(t, err, "no longer available")
		sibling, found, err := store.GetMCPConnectionByID(ctx, kernelTestProjectID, conn.AgentID, conn.ID)
		require.NoError(t, err)
		require.True(t, found)
		require.False(t, sibling.SessionDeferred)
		require.ErrorContains(t, call(sibling), "no longer available")
		require.Equal(t, calls, mcpClient.callToolCount)
		_, err = manager.DiscoverTools(ctx, kernelTestOrgID, kernelTestProjectID, conn.EndpointURL, nil)
		require.NoError(t, err)
	})

	t.Run("a legacy rejection probes for a stateless upgrade and other agents adopt it", func(t *testing.T) {
		conn := runAgent(t, "Upgrade", "kernel-mcp-upgrade", 10*time.Millisecond)
		other := runAgent(t, "Adopt", "kernel-mcp-adopt", 11*time.Millisecond)
		require.True(t, other.SessionDeferred)
		mcpClient.stateless = true
		mcpClient.failInitializeSequences = map[string][]error{
			conn.EndpointURL: {&mcp.RPCError{Code: mcp.CodeUnsupportedProtocolVersion}},
		}
		before := mcpClient.initializeCount
		require.NoError(t, call(conn))
		require.NoError(t, call(other))
		require.Equal(t, before+1, mcpClient.initializeCount)
		require.True(t, mcpClient.callToolConns[len(mcpClient.callToolConns)-1].Stateless())
	})
}

func TestMCPManagerCatalogRecoveryAndProtocolCutover(t *testing.T) {
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	source := `
instruction: Use MCP tools.
model:
  provider_config: openai-prod
  name: test-model
mcp:
  docs:
    url: https://cutover.example.com/mcp
    permission:
      mode: always_allow
`
	profile := fixture.createConfigAndProfileBookmark(t, ctx, "MCP cutover", "mcp-cutover", source)
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      kernelTestProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     kernelTestUserPrincipal(kernelTestUserID),
		IdempotencyKey: "mcp-cutover",
	})
	require.NoError(t, err)
	client := &fakeKernelMCPClient{
		agentID:         "legacy-session",
		protocolVersion: mcp.LegacyProtocolVersion,
		tools:           []*sdkmcp.Tool{nil, {Name: "greet", InputSchema: map[string]any{"type": "object"}}},
	}
	var clockSkew time.Duration
	var nextClockSkews []time.Duration
	manager := mcp.Manager{
		Execution: fixture.Store.Execution(),
		Secrets:   fixture.Store.Secrets(),
		Client:    client,
		Backoff:   func(int) time.Duration { return 0 },
		Now: func() time.Time {
			if len(nextClockSkews) != 0 {
				skew := nextClockSkews[0]
				nextClockSkews = nextClockSkews[1:]
				return time.Now().Add(skew)
			}
			return time.Now().Add(clockSkew)
		},
	}
	server := launchedMCPServer(t, ctx, fixture, profile.CurrentConfigID)
	expireTools := func() { clockSkew = mcp.DefaultCatalogMinFreshness + time.Minute }
	restoreClock := func() { clockSkew = 0 }
	load := func(t *testing.T) executionstore.MCPConnectionRecord {
		t.Helper()
		conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, kernelTestProjectID, launch.Agent.ID, "docs")
		require.NoError(t, err, "load connection")
		require.True(t, found, "load connection")
		return conn
	}
	ensure := func(conn executionstore.MCPConnectionRecord) (mcp.ConnectionResult, error) {
		return manager.EnsureConnection(ctx, kernelTestOrgID, kernelTestProjectID, launch.Agent.ID, conn, server,
			mcp.TriggerTurnStart)
	}
	ensureReady := func(t *testing.T, conn executionstore.MCPConnectionRecord) mcp.ConnectionResult {
		t.Helper()
		result, err := ensure(conn)
		require.NoError(t, err, "ensure ready: %+v", result)
		require.True(t, result.Ready, "ensure ready: %+v", result)
		return result
	}
	ensureFailed := func(t *testing.T, conn executionstore.MCPConnectionRecord, wantError string) {
		t.Helper()
		result, err := ensure(conn)
		if err == nil || result.Ready || result.Conn.State != executionstore.MCPConnectionStateFailed {
			t.Fatalf("ensure failed: %+v %v", result, err)
		}
		require.Contains(t, load(t).InitializeError, wantError, "initialize error")
	}
	var legacy executionstore.MCPConnectionRecord

	t.Run("legacy initialize drops null tools and bounds the fetch", func(t *testing.T) {
		legacy = ensureReady(t, launch.MCPConnections[0]).Conn
		require.Equal(t, "legacy-session", legacy.MCPSessionID, "session")
		require.NotContains(t, string(legacy.ToolsSnapshot), "null", "null tool persisted: %s",
			legacy.ToolsSnapshot)
		if client.listToolsDeadline.IsZero() || time.Until(client.listToolsDeadline) > 15*time.Second {
			t.Fatalf("catalog fetch bypassed 15s timeout: %v", client.listToolsDeadline)
		}
	})

	t.Run("legacy connection upgrades when the server turns stateless", func(t *testing.T) {
		client.stateless = true
		expireTools()
		upgraded := ensureReady(t, legacy).Conn
		require.Equal(t, mcp.StatelessProtocolVersion, upgraded.ProtocolVersion, "upgrade legacy: %+v", upgraded)
		require.Empty(t, upgraded.MCPSessionID, "upgrade legacy: %+v", upgraded)
	})

	t.Run("stale legacy record adopts the upgrade without listing tools", func(t *testing.T) {
		restoreClock()
		lists := client.listToolsCount
		adopted := ensureReady(t, legacy).Conn
		require.Equal(t, mcp.StatelessProtocolVersion, adopted.ProtocolVersion, "adopt existing upgrade: %+v", adopted)
		require.Empty(t, adopted.MCPSessionID, "adopt existing upgrade: %+v", adopted)
		require.Equal(t, lists, client.listToolsCount, "lists")
	})

	t.Run("rollback to legacy fails without opening a session", func(t *testing.T) {
		client.stateless = false
		expireTools()
		initializations := client.initializeCount
		ensureFailed(t, load(t), "no longer speaks a stateless")
		require.Equal(t, initializations, client.initializeCount, "initializes")
	})

	t.Run("recovers once the server is stateless again", func(t *testing.T) {
		client.stateless = true
		restoreClock()
		ensureReady(t, load(t))
	})

	t.Run("preview failure supersedes the cached snapshot for every reader", func(t *testing.T) {
		client.listToolsErrors = []error{&mcp.HTTPError{Status: http.StatusUnauthorized, Body: []byte("token revoked")}}
		_, err := manager.DiscoverTools(ctx, kernelTestOrgID, kernelTestProjectID, server.URL, nil)
		require.Error(t, err, "preview hid failure")
		require.Contains(t, err.Error(), "token revoked", "preview hid failure")
		failed := load(t)
		require.Equal(t, executionstore.MCPConnectionStateFailed, failed.State, "newer error did not supersede catalog: %+v",
			failed)
		require.Contains(t, failed.InitializeError, "token revoked", "newer error did not supersede catalog: %+v", failed)
		require.Equal(t, "[]", string(failed.ToolsSnapshot), "newer error did not supersede catalog: %+v", failed)
		recovered := ensureReady(t, failed).Conn
		require.Empty(t, recovered.InitializeError, "recover newer catalog: %+v", recovered)
	})

	t.Run("detached connection reconnects instead of using an empty tool set", func(t *testing.T) {
		_, err := fixture.Pool.Exec(ctx, `DELETE FROM mcp_server_catalogs WHERE id = $1`, *load(t).CatalogID)
		require.NoError(t, err)
		detached := load(t)
		require.False(t, detached.UsesCatalog(), "catalog was not detached")
		reconnected := ensureReady(t, detached).Conn
		require.True(t, reconnected.UsesCatalog(), "reconnect orphan: %+v", reconnected)
	})

	t.Run("executor surfaces a recorded refresh failure on an established connection", func(t *testing.T) {
		reconciled, err := fixture.Store.Execution().ReconcileAgentMCPConnections(ctx, kernelTestProjectID,
			launch.Agent.ID, []agentconfig.RuntimeMCPServer{server})
		require.NoError(t, err)
		established := ensureReady(t, reconciled[0]).Conn
		_, err = fixture.Pool.Exec(ctx,
			`UPDATE mcp_server_catalogs
			 SET tools_expires_at = statement_timestamp() - interval '1 second'
			 WHERE id = $1`, *established.CatalogID,
		)
		require.NoError(t, err)
		client.listToolsErrors = []error{
			&mcp.HTTPError{Status: http.StatusUnauthorized, Body: []byte("credentials rejected")},
		}
		executor := AgentExecutor{Store: fixture.Store, MCP: client}
		err = executor.ensureMCPConnections(ctx, kernelTestOrgID,
			ModelWorkExecution{ProjectID: kernelTestProjectID, AgentID: launch.Agent.ID},
			agentconfig.RuntimeContract{MCPServers: []agentconfig.RuntimeMCPServer{server}}, mcp.TriggerTurnStart, nil)
		require.Error(t, err, "executor hid an established connection failure")
		require.Contains(t, err.Error(), "credentials rejected", "executor hid an established connection failure")
		failed := load(t)
		require.Equal(t, executionstore.MCPConnectionStateFailed, failed.State, "failure not recorded: %+v", failed)
		ensureReady(t, load(t))
	})

	t.Run("lease owner adopts a catalog refreshed while it waited", func(t *testing.T) {
		restoreClock()
		ready := ensureReady(t, load(t)).Conn
		nextClockSkews = []time.Duration{mcp.DefaultCatalogMinFreshness + time.Minute}
		lists := client.listToolsCount
		adopted := ensureReady(t, ready).Conn
		require.Equal(t, 0, len(nextClockSkews), "stale clock reading was not consumed")
		require.Equal(t, lists, client.listToolsCount, "lists")
		require.Equal(t, ready.CatalogRevision, adopted.CatalogRevision, "revision")
		catalog := load(t)
		require.Equal(t, executionstore.MCPConnectionStateReady, catalog.State, "connection = %+v", catalog)
	})

	t.Run("header mismatch retries only after the catalog changes", func(t *testing.T) {
		restoreClock()
		ready := ensureReady(t, load(t)).Conn
		mismatch := &mcp.RPCError{Code: mcp.CodeHeaderMismatch, Message: "stale headers", HTTPStatus: http.StatusBadRequest}
		client.callToolResult = &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "hi"}}}
		call := func(t *testing.T) (*sdkmcp.CallToolResult, error) {
			t.Helper()
			return manager.CallTool(ctx, mcp.ToolCallInput{
				OrgID:     kernelTestOrgID,
				ProjectID: kernelTestProjectID,
				AgentID:   launch.Agent.ID,
				Conn:      load(t),
				Server:    server,
				Name:      "greet",
				Arguments: json.RawMessage(`{}`),
			})
		}
		_, err := fixture.Pool.Exec(ctx,
			`UPDATE mcp_server_catalogs
			 SET refresh_owner_token = $2,
			     refresh_lease_expires_at = statement_timestamp() + interval '1 minute'
			 WHERE id = $1`, *ready.CatalogID, uuid.New(),
		)
		require.NoError(t, err)
		client.callToolErrors = []error{mismatch}
		calls, lists := client.callToolCount, client.listToolsCount
		_, err = call(t)
		require.ErrorIs(t, err, mismatch, "call with a held refresh lease")
		require.Equal(t, calls+1, client.callToolCount, "calls")
		require.Equal(t, lists, client.listToolsCount, "tool lists")
		_, err = fixture.Pool.Exec(ctx,
			`UPDATE mcp_server_catalogs
			 SET refresh_owner_token = NULL, refresh_lease_expires_at = NULL
			 WHERE id = $1`, *ready.CatalogID,
		)
		require.NoError(t, err)
		client.callToolErrors = []error{mismatch}
		_, err = call(t)
		require.NoError(t, err, "call after refresh")
		require.Equal(t, calls+3, client.callToolCount, "calls")
		require.Equal(t, lists+1, client.listToolsCount, "tool lists")
		require.Equal(t, ready.CatalogRevision+1, load(t).CatalogRevision, "revision")
	})

	t.Run("missing credential on a ready connection is recorded", func(t *testing.T) {
		server.Auth = &agentconfig.RuntimeMCPAuth{Type: agentconfig.MCPAuthTypeBearer, SecretID: uuid.New()}
		hash, err := executionstore.MCPServerConfigHash(server)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.Pool.Exec(ctx, `UPDATE agent_mcp_connections SET config_hash = $2 WHERE id = $1`,
			load(t).ID, hash); err != nil {
			t.Fatal(err)
		}
		ensureFailed(t, load(t), "read mcp auth secret")
	})
}

func launchedMCPServer(
	t *testing.T, ctx context.Context, fixture kernelFixture, configID uuid.UUID,
) agentconfig.RuntimeMCPServer {
	t.Helper()
	config, found, err := fixture.Store.Execution().GetAgentConfig(ctx, kernelTestProjectID, configID)
	if err != nil || !found {
		t.Fatalf("load config: found=%t err=%v", found, err)
	}
	contract, err := agentconfig.RuntimeContractFromCompiled(config.CompiledDefinition, config.EffectiveDefinitionHash)
	if err != nil || len(contract.MCPServers) != 1 {
		t.Fatalf("runtime contract: %+v %v", contract.MCPServers, err)
	}
	return contract.MCPServers[0]
}

func requireKernelToolNames(t *testing.T, specs []modelcontext.ToolSpec, want ...string) {
	t.Helper()
	names := make([]string, len(specs))
	for i, spec := range specs {
		names[i] = spec.Name
	}
	require.ElementsMatch(t, want, names)
}
