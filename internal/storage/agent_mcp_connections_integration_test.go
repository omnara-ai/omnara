//go:build integration

package storage

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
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
		"wrong project")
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
		conn.Generation, failure)
	require.NoError(t, err)
	require.Equal(t, failure, failed.InitializeError)
	assertInitializeError(&failure)
	retrying, changed, err := store.Execution().BeginMCPConnectionInitialization(ctx, testProjectID, launch.Agent.ID,
		conn.ID)
	require.NoError(t, err)
	require.True(t, changed)
	require.Empty(t, retrying.InitializeError)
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
		"stale failure")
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
		failure)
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
		updated[0].Generation, "")
	require.NoError(t, err)
	assertInitializeError(nil)
}

func TestAgentMCPConnectionDeferredSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user, err := store.CreateVerifiedUser(ctx,
		CreateVerifiedUserInput{Email: "mcp-deferred@example.com", DisplayName: "MCP Deferred Session User"})
	require.NoError(t, err, "create user")
	agent := createLaunchTestAgent(t, ctx, store, "idem-mcp-deferred-agent", `
instruction: Use MCP later.
model:
  provider_config: openai-prod
  name: gpt-test
mcp:
  docs:
    url: https://example.com/deferred
    permission:
      mode: always_ask
      parameters: {}
`)
	launch, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      agent.ID,
		AgentConfigID:  agent.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-mcp-deferred-agent",
	})
	require.NoError(t, err, "launch agent")
	conn := launch.MCPConnections[0]
	require.False(t, conn.SessionDeferred, "new connection = %+v", conn)
	catalog := seedCatalogForTest(t, ctx, store, "https://example.com/deferred", `[{"name":"search"}]`)
	execution := store.Execution()

	markDeferred := func(t *testing.T, generation int64) executionstore.MCPConnectionRecord {
		t.Helper()
		ready, err := execution.MarkMCPConnectionReady(ctx, executionstore.MarkMCPConnectionReadyInput{
			ProjectID:          testProjectID,
			AgentID:            launch.Agent.ID,
			ID:                 conn.ID,
			GenerationObserved: generation,
			SessionDeferred:    true,
			ProtocolVersion:    "2025-11-25",
			CatalogID:          catalog.ID,
		})
		require.NoError(t, err, "mark ready with a deferred session")
		require.Equal(t, executionstore.MCPConnectionStateReady, ready.State, "deferred connection = %+v", ready)
		require.True(t, ready.SessionDeferred, "deferred connection = %+v", ready)
		require.Empty(t, ready.MCPSessionID, "deferred connection = %+v", ready)
		require.True(t, jsoncanonical.Equal(ready.ToolsSnapshot, json.RawMessage(`[{"name":"search"}]`)),
			"deferred connection did not read the catalog: %+v", ready)
		return ready
	}
	acquire := func(t *testing.T, generation int64, owner uuid.UUID) bool {
		t.Helper()
		leased, acquired, err := execution.AcquireMCPConnectionSessionOpenLease(ctx,
			executionstore.AcquireMCPConnectionSessionOpenLeaseInput{
				ProjectID:          testProjectID,
				AgentID:            launch.Agent.ID,
				ID:                 conn.ID,
				GenerationObserved: generation,
				OwnerToken:         owner,
				TTL:                time.Minute,
			})
		require.NoError(t, err, "acquire session open lease")
		if acquired {
			require.True(t, leased.SessionDeferred, "leased connection = %+v", leased)
			require.True(t, leased.UsesCatalog(), "leased connection = %+v", leased)
		}
		return acquired
	}
	establish := func(generation int64, owner uuid.UUID, sessionID string) (executionstore.MCPConnectionRecord, error) {
		return execution.EstablishMCPConnectionSession(ctx, executionstore.EstablishMCPConnectionSessionInput{
			ProjectID:          testProjectID,
			AgentID:            launch.Agent.ID,
			ID:                 conn.ID,
			GenerationObserved: generation,
			OwnerToken:         owner,
			MCPSessionID:       sessionID,
			ProtocolVersion:    "2025-06-18",
		})
	}
	reinitialize := func(t *testing.T, generation int64) int64 {
		t.Helper()
		expired, changed, err := execution.MarkMCPConnectionExpired(ctx, testProjectID, launch.Agent.ID, conn.ID,
			generation)
		require.NoError(t, err, "expire connection")
		require.True(t, changed, "expire connection")
		require.False(t, expired.SessionDeferred, "expired connection = %+v", expired)
		_, changed, err = execution.BeginMCPConnectionInitialization(ctx, testProjectID, launch.Agent.ID, conn.ID)
		require.NoError(t, err, "begin initialization")
		require.True(t, changed, "begin initialization")
		return expired.Generation
	}

	_, err = execution.MarkMCPConnectionReady(ctx, executionstore.MarkMCPConnectionReadyInput{
		ProjectID:          testProjectID,
		AgentID:            launch.Agent.ID,
		ID:                 conn.ID,
		GenerationObserved: conn.Generation,
		MCPSessionID:       "session",
		SessionDeferred:    true,
		ProtocolVersion:    "2025-11-25",
		CatalogID:          catalog.ID,
	})
	require.Error(t, err, "a deferred session cannot already have a session id")
	generation := conn.Generation

	t.Run("one caller at a time opens the session and a session without an id is still a session", func(t *testing.T) {
		deferred := markDeferred(t, generation)
		first, second := uuid.New(), uuid.New()
		require.False(t, acquire(t, generation+1, first), "lease acquired for another generation")
		require.True(t, acquire(t, generation, first), "first caller did not get the lease")
		require.False(t, acquire(t, generation, second), "second caller got a lease that is held")
		_, err := establish(generation, second, "intruder-session")
		require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "establish without the lease")
		opened, err := establish(generation, first, "")
		require.NoError(t, err, "establish a session the server gave no id")
		require.False(t, opened.SessionDeferred, "opened connection = %+v", opened)
		require.Empty(t, opened.MCPSessionID, "opened connection = %+v", opened)
		require.Equal(t, "2025-06-18", opened.ProtocolVersion, "opened connection = %+v", opened)
		require.Equal(t, deferred.Generation, opened.Generation, "opening a session must not change the generation")
		require.False(t, acquire(t, generation, second), "lease acquired after the session was opened")
		_, err = establish(generation, first, "late-session")
		require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "establish twice")
	})

	t.Run("an expired lease is taken over and its old owner cannot record or release", func(t *testing.T) {
		generation = reinitialize(t, generation)
		markDeferred(t, generation)
		stopped, successor := uuid.New(), uuid.New()
		require.True(t, acquire(t, generation, stopped), "first caller did not get the lease")
		_, err := pool.Exec(ctx,
			`UPDATE agent_mcp_connections
			 SET session_open_lease_expires_at = statement_timestamp() - interval '1 second'
			 WHERE id = $1`, conn.ID)
		require.NoError(t, err, "expire the lease")
		require.True(t, acquire(t, generation, successor), "expired lease was not taken over")
		_, err = establish(generation, stopped, "stale-session")
		require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "establish with a lease that was taken over")
		require.NoError(t, execution.ReleaseMCPConnectionSessionOpenLease(ctx, testProjectID, launch.Agent.ID, conn.ID,
			stopped), "release a lease that was taken over")
		require.False(t, acquire(t, generation, uuid.New()), "the old owner released its successor's lease")
		require.NoError(t, execution.ReleaseMCPConnectionSessionOpenLease(ctx, testProjectID, launch.Agent.ID, conn.ID,
			successor), "release lease")
		retry := uuid.New()
		require.True(t, acquire(t, generation, retry), "released lease was not available")
		opened, err := establish(generation, retry, "session-1")
		require.NoError(t, err, "establish session")
		require.Equal(t, "session-1", opened.MCPSessionID, "opened connection = %+v", opened)
		require.False(t, opened.SessionDeferred, "opened connection = %+v", opened)
	})

	t.Run("rebinding keeps a session-based connection's session and a stateless catalog ends it", func(t *testing.T) {
		other := seedCatalogForTest(t, ctx, store, "https://example.com/deferred-other", `[{"name":"fetch"}]`)
		rebind := func(catalogID uuid.UUID, protocolVersion string) (executionstore.MCPConnectionRecord, error) {
			return execution.SetMCPConnectionCatalog(ctx, executionstore.SetMCPConnectionCatalogInput{
				ProjectID:              testProjectID,
				AgentID:                launch.Agent.ID,
				ID:                     conn.ID,
				GenerationObserved:     generation,
				CatalogProtocolVersion: protocolVersion,
				CatalogID:              catalogID,
			})
		}
		rebound, err := rebind(other.ID, "2025-11-25")
		require.NoError(t, err, "rebind an opened session")
		if rebound.MCPSessionID != "session-1" || rebound.ProtocolVersion != "2025-06-18" || rebound.SessionDeferred ||
			*rebound.CatalogID != other.ID {
			t.Fatalf("rebinding changed an opened session: %+v", rebound)
		}

		generation = reinitialize(t, generation)
		markDeferred(t, generation)
		require.True(t, acquire(t, generation, uuid.New()), "lease not acquired")
		rebound, err = rebind(other.ID, "2025-11-25")
		require.NoError(t, err, "rebind a deferred session")
		require.True(t, rebound.SessionDeferred, "rebinding opened a deferred session: %+v", rebound)
		require.False(t, acquire(t, generation, uuid.New()), "rebinding dropped a held lease")

		stateless, err := rebind(catalog.ID, "2026-07-28")
		require.NoError(t, err, "rebind to a stateless catalog")
		if stateless.SessionDeferred || stateless.MCPSessionID != "" || stateless.ProtocolVersion != "2026-07-28" {
			t.Fatalf("stateless rebind kept session state: %+v", stateless)
		}
		require.False(t, acquire(t, generation, uuid.New()), "lease acquired on a stateless connection")
		_, err = rebind(other.ID, "2025-11-25")
		require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "stateless connection downgraded")
	})

	t.Run("leaving the ready state drops the deferred session", func(t *testing.T) {
		generation = reinitialize(t, generation)
		markDeferred(t, generation)
		require.True(t, acquire(t, generation, uuid.New()), "lease not acquired")
		failed, err := execution.MarkMCPConnectionFailed(ctx, testProjectID, launch.Agent.ID, conn.ID, generation,
			"session could not be opened")
		require.NoError(t, err, "fail a deferred connection")
		require.False(t, failed.SessionDeferred, "failed connection = %+v", failed)
		require.False(t, acquire(t, generation, uuid.New()), "lease acquired on a failed connection")

		_, changed, err := execution.BeginMCPConnectionInitialization(ctx, testProjectID, launch.Agent.ID, conn.ID)
		require.NoError(t, err, "begin initialization")
		require.True(t, changed, "begin initialization")
		markDeferred(t, generation)
		servers := append([]agentconfig.RuntimeMCPServer(nil), launch.MCPServers...)
		servers[0].URL = "https://changed.example.com/deferred"
		updated, err := execution.ReconcileAgentMCPConnections(ctx, testProjectID, launch.Agent.ID, servers)
		require.NoError(t, err, "reconcile a changed server")
		require.Len(t, updated, 1)
		if updated[0].SessionDeferred || updated[0].State != executionstore.MCPConnectionStateInitializing {
			t.Fatalf("changed server kept a deferred session: %+v", updated[0])
		}

		_, err = pool.Exec(ctx, `UPDATE agent_mcp_connections SET session_deferred = true WHERE id = $1`, conn.ID)
		require.ErrorContains(t, err, "agent_mcp_connections_deferred_session_check",
			"only a ready session-based connection can defer its session")
	})
}
