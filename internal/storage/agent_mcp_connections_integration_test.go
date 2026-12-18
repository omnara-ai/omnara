//go:build integration

package storage

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestAgentMCPConnectionsLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user, err := store.CreateVerifiedUser(ctx,
		CreateVerifiedUserInput{Email: "mcp-connection@example.com", DisplayName: "MCP Connection User"})
	require.NoError(t, err, "create user")
	agent := createLaunchTestAgent(t, ctx, store, "idem-mcp-connection-agent", `
instruction: Use MCP later.
model:
  provider_config: openai-prod
  name: gpt-test
mcp:
  docs:
    url: https://example.com/mcp
    permission:
      mode: always_ask
      parameters: {}
`)
	launch, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      agent.ID,
		AgentConfigID:  agent.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-mcp-connection-agent",
	})
	require.NoError(t, err, "launch agent")
	require.Len(t, launch.MCPServers, 1, "expected launch to load mcp config and create connection")
	require.Len(t, launch.MCPConnections, 1, "expected launch to load mcp config and create connection")

	conn := launch.MCPConnections[0]
	assertInitializeError := func(want *string) {
		t.Helper()
		var got *string
		require.NoError(t, pool.QueryRow(ctx, `SELECT initialize_error FROM agent_mcp_connections WHERE id = $1`,
			conn.ID).Scan(&got))
		require.Equal(t, want, got)
	}
	assertInitializeError(nil)
	require.Empty(t, conn.InitializeError)
	if conn.State != executionstore.MCPConnectionStateInitializing || conn.Generation != 1 || conn.RequestSequence != 1 {
		t.Fatalf("unexpected new mcp connection: %+v", conn)
	}
	wrongProjectID := seedAdditionalProjectForTest(t, ctx, pool, "mcp_connection_wrong_scope")
	catalog := seedCatalogForTest(t, ctx, store, "https://example.com/mcp", `[{"name":"search"}]`)
	_, err = store.Execution().MarkMCPConnectionReady(ctx, executionstore.MarkMCPConnectionReadyInput{
		ProjectID:          wrongProjectID,
		AgentID:            launch.Agent.ID,
		ID:                 conn.ID,
		GenerationObserved: conn.Generation,
		MCPSessionID:       "wrong-project-session",
		ProtocolVersion:    "2025-11-25",
		CatalogID:          catalog.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "wrong-project ready error")
	if _, changed, err := store.Execution().BeginMCPConnectionInitialization(ctx, wrongProjectID, launch.Agent.ID,
		conn.ID); err != nil || changed {
		t.Fatalf("wrong-project initialization changed=%t err=%v, want false/nil", changed, err)
	}
	_, err = store.Execution().MarkMCPConnectionFailed(ctx, wrongProjectID, launch.Agent.ID, conn.ID, conn.Generation,
		"wrong project", false)
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "wrong-project failure error")
	if _, changed, err := store.Execution().MarkMCPConnectionExpired(ctx, wrongProjectID, launch.Agent.ID, conn.ID,
		conn.Generation); err != nil || changed {
		t.Fatalf("wrong-project expiration changed=%t err=%v, want false/nil", changed, err)
	}
	_, err = store.Execution().NextMCPRequestSequence(ctx, wrongProjectID, launch.Agent.ID, conn.ID)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "wrong-project request sequence error")
	unchanged, found, err := store.Execution().GetMCPConnection(ctx, testProjectID, launch.Agent.ID, "docs")
	require.NoError(t, err, "load connection after wrong-project mutations")
	require.True(t, found, "load connection after wrong-project mutations")
	if unchanged.State != executionstore.MCPConnectionStateInitializing || unchanged.Generation != conn.Generation ||
		unchanged.RequestSequence != conn.RequestSequence {
		t.Fatalf("wrong-project mutations changed connection: before=%+v after=%+v", conn, unchanged)
	}
	replayedLaunch, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      agent.ID,
		AgentConfigID:  agent.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-mcp-connection-agent",
	})
	require.NoError(t, err, "replay launch")
	if replayedLaunch.Created || replayedLaunch.Agent.ID != launch.Agent.ID ||
		len(replayedLaunch.MCPConnections) != 0 {
		t.Fatalf("launch replay should return only the current agent: %+v", replayedLaunch)
	}

	failure := "upstream unavailable"
	failed, err := store.Execution().MarkMCPConnectionFailed(ctx, testProjectID, launch.Agent.ID, conn.ID,
		conn.Generation, failure, true)
	require.NoError(t, err)
	require.True(t, failed.InitRetryable)
	require.Equal(t, failure, failed.InitializeError)
	assertInitializeError(&failure)
	retrying, changed, err := store.Execution().BeginMCPConnectionInitialization(ctx, testProjectID, launch.Agent.ID,
		conn.ID)
	require.NoError(t, err)
	require.True(t, changed)
	require.Empty(t, retrying.InitializeError)
	require.False(t, retrying.InitRetryable)
	assertInitializeError(nil)

	ready, err := store.Execution().MarkMCPConnectionReady(ctx, executionstore.MarkMCPConnectionReadyInput{
		ProjectID:          testProjectID,
		AgentID:            launch.Agent.ID,
		ID:                 conn.ID,
		GenerationObserved: conn.Generation,
		MCPSessionID:       "remote-session",
		ProtocolVersion:    "2025-11-25",
		CatalogID:          catalog.ID,
	})
	require.NoError(t, err, "mark ready")
	assertInitializeError(nil)
	require.Empty(t, ready.InitializeError)
	if ready.State != executionstore.MCPConnectionStateReady || ready.MCPSessionID != "remote-session" ||
		ready.ProtocolVersion != "2025-11-25" || !ready.UsesCatalog() ||
		!jsoncanonical.Equal(ready.ToolsSnapshot, json.RawMessage(`[{"name":"search"}]`)) {
		t.Fatalf("unexpected ready connection: %+v", ready)
	}
	reconciledReady, err := store.Execution().ReconcileAgentMCPConnections(ctx, testProjectID, launch.Agent.ID,
		launch.MCPServers)
	require.NoError(t, err, "reconcile unchanged ready server")
	listedReady, err := store.Execution().ListAgentMCPConnections(ctx, testProjectID, launch.Agent.ID)
	require.NoError(t, err, "list ready connections")
	require.Equal(t, listedReady, reconciledReady, "unchanged reconciliation returns the catalog-attached connections")
	require.True(t, jsoncanonical.Equal(reconciledReady[0].ToolsSnapshot, json.RawMessage(`[{"name":"search"}]`)),
		"unchanged reconciliation tools snapshot = %s", reconciledReady[0].ToolsSnapshot)
	seq, err := store.Execution().NextMCPRequestSequence(ctx, testProjectID, launch.Agent.ID, conn.ID)
	require.NoError(t, err, "next request sequence")
	require.Equal(t, int64(1), seq, "first request sequence")
	expired, changed, err := store.Execution().MarkMCPConnectionExpired(ctx, testProjectID, launch.Agent.ID, conn.ID,
		ready.Generation)
	require.NoError(t, err, "mark expired")
	if !changed || expired.State != executionstore.MCPConnectionStateExpired || expired.Generation != ready.Generation+1 ||
		expired.MCPSessionID != "" {
		t.Fatalf("unexpected expired connection: changed=%t record=%+v", changed, expired)
	}
	if string(expired.ServerCapabilities) != "{}" || string(expired.ServerInfo) != "{}" ||
		string(expired.ToolsSnapshot) != "[]" {
		t.Fatalf("expired connection should clear ready metadata: %+v", expired)
	}
	_, changed, err = store.Execution().MarkMCPConnectionExpired(ctx, testProjectID, launch.Agent.ID, conn.ID,
		ready.Generation)
	require.NoError(t, err, "stale generation expiration should be no-op")
	require.False(t, changed, "stale generation expiration should be no-op")
	reinitializing, changed, err := store.Execution().BeginMCPConnectionInitialization(ctx, testProjectID,
		launch.Agent.ID, conn.ID)
	require.NoError(t, err, "begin reinitialization")
	if !changed || reinitializing.State != executionstore.MCPConnectionStateInitializing ||
		reinitializing.Generation != expired.Generation {
		t.Fatalf("unexpected reinitializing connection: changed=%t record=%+v", changed, reinitializing)
	}
	_, err = store.Execution().MarkMCPConnectionReady(ctx, executionstore.MarkMCPConnectionReadyInput{
		ProjectID:          testProjectID,
		AgentID:            launch.Agent.ID,
		ID:                 conn.ID,
		GenerationObserved: ready.Generation,
		MCPSessionID:       "stale-session",
		ProtocolVersion:    "2025-11-25",
		CatalogID:          catalog.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "stale generation ready should conflict")
	_, err = store.Execution().MarkMCPConnectionFailed(ctx, testProjectID, launch.Agent.ID, conn.ID, ready.Generation,
		"stale failure", false)
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "stale generation failed should conflict")
	current, found, err := store.Execution().GetMCPConnection(ctx, testProjectID, launch.Agent.ID, "docs")
	require.NoError(t, err, "load current mcp connection")
	require.True(t, found, "load current mcp connection")
	if current.State != executionstore.MCPConnectionStateInitializing || current.Generation != expired.Generation ||
		current.MCPSessionID != "" ||
		current.InitializeError != "" {
		t.Fatalf("stale completion should not mutate current generation: %+v", current)
	}
	if _, found, err := store.Execution().GetMCPConnection(ctx, wrongProjectID, launch.Agent.ID,
		"docs"); err != nil || found {
		t.Fatalf("wrong project lookup should not find connection, found=%t err=%v", found, err)
	}
	removed, err := store.Execution().ReconcileAgentMCPConnections(ctx, testProjectID, launch.Agent.ID, nil)
	require.NoError(t, err, "reconcile removed server")
	require.Len(t, removed, 0, "removed reconciliation returned connections")
	expired, found, err = store.Execution().GetMCPConnection(ctx, testProjectID, launch.Agent.ID, "docs")
	require.NoError(t, err, "load removed connection")
	require.True(t, found, "load removed connection")
	if expired.State != executionstore.MCPConnectionStateExpired || expired.Generation != current.Generation+1 {
		t.Fatalf("removed connection was not expired: %+v", expired)
	}

	readded, err := store.Execution().ReconcileAgentMCPConnections(ctx, testProjectID, launch.Agent.ID,
		launch.MCPServers)
	require.NoError(t, err, "reconcile re-added server")
	if len(readded) != 1 || readded[0].State != executionstore.MCPConnectionStateExpired ||
		readded[0].MCPSessionID != "" || !readded[0].UpdatedAt.Equal(expired.UpdatedAt) {
		t.Fatalf("re-added server reused stale connection: %+v", readded)
	}
	_, _, err = store.Execution().BeginMCPConnectionInitialization(ctx, testProjectID, launch.Agent.ID, conn.ID)
	require.NoError(t, err)
	_, err = store.Execution().MarkMCPConnectionFailed(ctx, testProjectID, launch.Agent.ID, conn.ID, expired.Generation,
		failure, false)
	require.NoError(t, err)
	assertInitializeError(&failure)
	servers := append([]agentconfig.RuntimeMCPServer(nil), launch.MCPServers...)
	servers[0].URL = "https://changed.example.com/mcp"
	updated, err := store.Execution().ReconcileAgentMCPConnections(ctx, testProjectID, launch.Agent.ID, servers)
	require.NoError(t, err)
	require.Len(t, updated, 1)
	require.Empty(t, updated[0].InitializeError)
	assertInitializeError(nil)
	_, err = store.Execution().MarkMCPConnectionFailed(ctx, testProjectID, launch.Agent.ID, conn.ID,
		updated[0].Generation, "", false)
	require.NoError(t, err)
	assertInitializeError(nil)
}
