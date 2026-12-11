//go:build integration

package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/mcp"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

type mcpCatalogHarness struct {
	t       *testing.T
	ctx     context.Context
	fixture kernelFixture
	client  *fakeKernelMCPClient
	manager mcp.Manager
	url     string
}

type mcpCatalogAgent struct {
	id     uuid.UUID
	conn   executionstore.MCPConnectionRecord
	server agentconfig.RuntimeMCPServer
}

func newMCPCatalogHarness(t *testing.T, url string, client *fakeKernelMCPClient) *mcpCatalogHarness {
	t.Helper()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	if client.tools == nil {
		client.tools = []*sdkmcp.Tool{{Name: "greet", InputSchema: map[string]any{"type": "object"}}}
	}
	if client.callToolResult == nil {
		client.callToolResult = &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "hi"}}}
	}
	return &mcpCatalogHarness{
		t:       t,
		ctx:     ctx,
		fixture: fixture,
		client:  client,
		url:     url,
		manager: mcp.Manager{
			Execution: fixture.Store.Execution(),
			Secrets:   fixture.Store.Secrets(),
			Client:    client,
			Backoff:   func(int) time.Duration { return 0 },
		},
	}
}

func (h *mcpCatalogHarness) launch(key string) mcpCatalogAgent {
	h.t.Helper()
	profile := h.fixture.createConfigAndProfileBookmark(h.t, h.ctx, "MCP catalog "+key, key, `
instruction: Use MCP tools.
model:
  provider_config: openai-prod
  name: test-model
mcp:
  docs:
    url: `+h.url+`
    permission:
      mode: always_allow
`)
	launch, err := h.fixture.Store.Execution().LaunchAgent(h.ctx, executionstore.LaunchAgentInput{
		ProjectID:      kernelTestProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     kernelTestUserPrincipal(kernelTestUserID),
		IdempotencyKey: key,
	})
	require.NoError(h.t, err, "launch %s", key)
	return mcpCatalogAgent{
		id:     launch.Agent.ID,
		conn:   launch.MCPConnections[0],
		server: launchedMCPServer(h.t, h.ctx, h.fixture, profile.CurrentConfigID),
	}
}

func (h *mcpCatalogHarness) ensure(
	agent mcpCatalogAgent, conn executionstore.MCPConnectionRecord,
) (mcp.ConnectionResult, error) {
	return h.manager.EnsureConnection(h.ctx, kernelTestOrgID, kernelTestProjectID, agent.id, conn, agent.server,
		mcp.TriggerTurnStart)
}

func (h *mcpCatalogHarness) ensureReady(
	agent mcpCatalogAgent, conn executionstore.MCPConnectionRecord,
) executionstore.MCPConnectionRecord {
	h.t.Helper()
	result, err := h.ensure(agent, conn)
	require.NoError(h.t, err, "ensure connection: %+v", result)
	require.True(h.t, result.Ready, "ensure connection: %+v", result)
	return result.Conn
}

// connectFromCatalog starts an agent whose connection becomes ready from the shared catalog,
// and fails the test if doing so reached the server.
func (h *mcpCatalogHarness) connectFromCatalog(key string) (mcpCatalogAgent, executionstore.MCPConnectionRecord) {
	h.t.Helper()
	agent := h.launch(key)
	before := h.client.calls()
	conn := h.ensureReady(agent, agent.conn)
	require.Equal(h.t, before, h.client.calls(), "%s reached the server although the catalog was fresh", key)
	require.Contains(h.t, string(conn.ToolsSnapshot), `"greet"`, "%s got no tools from the catalog", key)
	return agent, conn
}

func (h *mcpCatalogHarness) load(agent mcpCatalogAgent) executionstore.MCPConnectionRecord {
	h.t.Helper()
	conn, found, err := h.fixture.Store.Execution().GetMCPConnection(h.ctx, kernelTestProjectID, agent.id, "docs")
	require.NoError(h.t, err, "load connection")
	require.True(h.t, found, "load connection")
	return conn
}

func (h *mcpCatalogHarness) call(
	agent mcpCatalogAgent, conn executionstore.MCPConnectionRecord, beforeSend func(context.Context) error,
) (*sdkmcp.CallToolResult, error) {
	return h.manager.CallTool(h.ctx, mcp.ToolCallInput{
		OrgID:      kernelTestOrgID,
		ProjectID:  kernelTestProjectID,
		AgentID:    agent.id,
		Conn:       conn,
		Server:     agent.server,
		Name:       "greet",
		Arguments:  json.RawMessage(`{}`),
		BeforeSend: beforeSend,
	})
}

func (h *mcpCatalogHarness) expireCatalogTools(conn executionstore.MCPConnectionRecord) {
	h.t.Helper()
	_, err := h.fixture.Pool.Exec(h.ctx,
		`UPDATE mcp_server_catalogs
		 SET tools_expires_at = statement_timestamp() - interval '1 second'
		 WHERE id = $1`, *conn.CatalogID)
	require.NoError(h.t, err, "expire catalog tools")
}

func (h *mcpCatalogHarness) catalogExpiry(conn executionstore.MCPConnectionRecord) (tools, discover time.Time) {
	h.t.Helper()
	require.NoError(h.t, h.fixture.Pool.QueryRow(h.ctx,
		`SELECT tools_expires_at, discover_expires_at FROM mcp_server_catalogs WHERE id = $1`,
		*conn.CatalogID).Scan(&tools, &discover), "load catalog expiry")
	return tools, discover
}

func (h *mcpCatalogHarness) calledSessions() []string {
	h.client.mu.Lock()
	defer h.client.mu.Unlock()
	sessions := make([]string, len(h.client.callToolConns))
	for i, conn := range h.client.callToolConns {
		sessions[i] = conn.MCPSessionID
	}
	return sessions
}

func TestMCPManagerServesCachedSessionBasedCatalogBeforeOpeningSession(t *testing.T) {
	t.Parallel()
	client := &fakeKernelMCPClient{
		initializeAgentIDs: []string{"session-a", "session-b"},
		protocolVersion:    mcp.LegacyProtocolVersion,
	}
	h := newMCPCatalogHarness(t, "https://deferred.example.com/mcp", client)

	first := h.launch("deferred-first")
	listed := h.ensureReady(first, first.conn)
	require.Equal(t, fakeKernelMCPCalls{Discover: 1, Initialize: 1, Notify: 1, ListTools: 1}, client.calls(),
		"first connection")
	require.Equal(t, "session-a", listed.MCPSessionID, "first connection = %+v", listed)
	require.False(t, listed.SessionDeferred, "first connection = %+v", listed)

	second, deferred := h.connectFromCatalog("deferred-second")
	require.True(t, deferred.SessionDeferred, "second connection = %+v", deferred)
	require.Empty(t, deferred.MCPSessionID, "second connection = %+v", deferred)
	require.Equal(t, *listed.CatalogID, *deferred.CatalogID, "connections must share the catalog")

	t.Run("later turns leave the session unopened while the catalog is fresh", func(t *testing.T) {
		before := client.calls()
		for _, trigger := range []mcp.ConnectionTrigger{
			mcp.TriggerTurnStart, mcp.TriggerTurnResume, mcp.TriggerTurnContinue,
		} {
			result, err := h.manager.EnsureConnection(h.ctx, kernelTestOrgID, kernelTestProjectID, second.id,
				h.load(second), second.server, trigger)
			require.NoError(t, err, "ensure with trigger %d", trigger)
			require.True(t, result.Ready, "ensure with trigger %d: %+v", trigger, result)
			require.False(t, result.Changed, "ensure with trigger %d: %+v", trigger, result)
		}
		require.Equal(t, before, client.calls(), "a fresh catalog must not reach the server")
		require.True(t, h.load(second).SessionDeferred, "session opened without a tool call")
	})

	t.Run("a caller without authority does not open the session", func(t *testing.T) {
		before := client.calls()
		lost := errors.New("runtime lock lost")
		_, err := h.call(second, h.load(second), func(context.Context) error { return lost })
		require.ErrorIs(t, err, lost, "call without authority")
		require.Equal(t, before, client.calls(), "a caller without authority reached the server")
		require.True(t, h.load(second).SessionDeferred, "a caller without authority changed the connection")
	})

	t.Run("the first tool call opens the session and later calls reuse it", func(t *testing.T) {
		var events []string
		client.beforeInitialize = func(context.Context) error {
			events = append(events, "initialize")
			return nil
		}
		defer func() { client.beforeInitialize = nil }()
		beforeSend := func(context.Context) error {
			events = append(events, "before_send")
			return nil
		}
		before := client.calls()
		_, err := h.call(second, deferred, beforeSend)
		require.NoError(t, err, "first tool call")
		require.Equal(t, []string{"before_send", "initialize", "before_send"}, events,
			"authority must be checked before the session is opened and again before the tool is called")
		require.Equal(t, fakeKernelMCPCalls{
			Discover:   before.Discover,
			Initialize: before.Initialize + 1,
			Notify:     before.Notify + 1,
			ListTools:  before.ListTools,
			CallTool:   before.CallTool + 1,
		}, client.calls(), "first tool call")
		opened := h.load(second)
		require.Equal(t, "session-b", opened.MCPSessionID, "opened connection = %+v", opened)
		require.False(t, opened.SessionDeferred, "opened connection = %+v", opened)
		require.Equal(t, deferred.Generation, opened.Generation, "opening the session must not change the generation")
		require.Equal(t, executionstore.MCPConnectionStateReady, opened.State, "opened connection = %+v", opened)

		events = nil
		_, err = h.call(second, opened, beforeSend)
		require.NoError(t, err, "second tool call")
		_, err = h.call(second, deferred, beforeSend)
		require.NoError(t, err, "tool call with a record read before the session was opened")
		after := client.calls()
		require.Equal(t, before.Initialize+1, after.Initialize, "later tool calls opened another session")
		require.Equal(t, before.CallTool+3, after.CallTool, "tool calls")
		require.NotContains(t, events, "initialize", "later tool calls opened another session")
		require.Equal(t, []string{"session-b", "session-b", "session-b"}, h.calledSessions(), "sessions used")
		require.Equal(t, "session-a", h.load(first).MCPSessionID, "the first agent's session changed")
	})
}

func TestMCPManagerOpensDeferredSessionOnServerWithoutSessionIDs(t *testing.T) {
	t.Parallel()
	client := &fakeKernelMCPClient{protocolVersion: mcp.LegacyProtocolVersion}
	h := newMCPCatalogHarness(t, "https://no-session-id.example.com/mcp", client)

	first := h.launch("no-session-id-first")
	listed := h.ensureReady(first, first.conn)
	require.Empty(t, listed.MCPSessionID, "first connection = %+v", listed)
	require.False(t, listed.SessionDeferred, "a session without an id must not look unopened: %+v", listed)
	before := client.calls()
	_, err := h.call(first, listed, nil)
	require.NoError(t, err, "tool call on the first connection")
	require.Equal(t, before.Initialize, client.calls().Initialize, "an opened session without an id was opened again")

	second, deferred := h.connectFromCatalog("no-session-id-second")
	require.True(t, deferred.SessionDeferred, "second connection = %+v", deferred)
	before = client.calls()
	_, err = h.call(second, deferred, nil)
	require.NoError(t, err, "first tool call")
	opened := h.load(second)
	require.Empty(t, opened.MCPSessionID, "opened connection = %+v", opened)
	require.False(t, opened.SessionDeferred, "opened connection = %+v", opened)
	_, err = h.call(second, opened, nil)
	require.NoError(t, err, "second tool call")
	after := client.calls()
	require.Equal(t, before.Initialize+1, after.Initialize,
		"a server that assigns no session id must still be initialized exactly once")
	require.Equal(t, before.Notify+1, after.Notify, "initialized notifications")
	require.Equal(t, before.CallTool+2, after.CallTool, "tool calls")

	result, err := h.ensure(second, opened)
	require.NoError(t, err, "turn start after the session was opened")
	require.False(t, result.Changed, "turn start after the session was opened: %+v", result)
	require.Equal(t, after, client.calls(), "turn start after the session was opened reached the server")
}

func TestMCPManagerOpensDeferredSessionOnceForConcurrentToolCalls(t *testing.T) {
	t.Parallel()
	client := &fakeKernelMCPClient{
		initializeAgentIDs: []string{"session-a", "session-b"},
		protocolVersion:    mcp.LegacyProtocolVersion,
	}
	h := newMCPCatalogHarness(t, "https://concurrent.example.com/mcp", client)
	first := h.launch("concurrent-first")
	h.ensureReady(first, first.conn)

	t.Run("callers that arrive together share one session", func(t *testing.T) {
		second, deferred := h.connectFromCatalog("concurrent-second")
		const callers = 8
		opening := make(chan struct{})
		release := make(chan struct{})
		var openingOnce sync.Once
		client.beforeInitialize = func(ctx context.Context) error {
			openingOnce.Do(func() { close(opening) })
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		defer func() { client.beforeInitialize = nil }()
		before := client.calls()
		errs := make(chan error, callers)
		var authorized sync.WaitGroup
		authorized.Add(callers)
		for range callers {
			go func() {
				var once sync.Once
				_, err := h.call(second, deferred, func(context.Context) error {
					once.Do(authorized.Done)
					return nil
				})
				errs <- err
			}()
		}
		select {
		case <-opening:
		case <-time.After(10 * time.Second):
			t.Fatal("no caller started opening the session")
		}
		authorized.Wait()
		time.Sleep(200 * time.Millisecond)
		require.Equal(t, before.Initialize+1, client.calls().Initialize,
			"callers waiting for the session opened sessions of their own")
		require.True(t, h.load(second).SessionDeferred, "session recorded before it was opened")
		close(release)
		for range callers {
			require.NoError(t, <-errs, "concurrent tool call")
		}
		after := client.calls()
		require.Equal(t, before.Initialize+1, after.Initialize, "sessions opened")
		require.Equal(t, before.Notify+1, after.Notify, "initialized notifications")
		require.Equal(t, before.CallTool+callers, after.CallTool, "tool calls")
		for _, session := range h.calledSessions() {
			require.Equal(t, "session-b", session, "a tool call used another session")
		}
		opened := h.load(second)
		require.Equal(t, "session-b", opened.MCPSessionID, "opened connection = %+v", opened)
		require.Equal(t, deferred.Generation, opened.Generation, "opened connection = %+v", opened)
	})

	t.Run("a caller takes over from one that stopped while opening the session", func(t *testing.T) {
		third, deferred := h.connectFromCatalog("concurrent-third")
		_, err := h.fixture.Pool.Exec(h.ctx,
			`UPDATE agent_mcp_connections
			 SET session_open_owner_token = $2,
			     session_open_lease_expires_at = statement_timestamp() + interval '400 milliseconds'
			 WHERE id = $1`, deferred.ID, uuid.New())
		require.NoError(t, err, "leave a lease behind")
		client.initializeAgentIDs = []string{"session-c"}
		before := client.calls()
		started := time.Now()
		_, err = h.call(third, deferred, nil)
		require.NoError(t, err, "tool call behind an abandoned lease")
		require.GreaterOrEqual(t, time.Since(started), 300*time.Millisecond, "caller did not wait for the lease")
		require.Equal(t, before.Initialize+1, client.calls().Initialize, "sessions opened")
		opened := h.load(third)
		require.Equal(t, "session-c", opened.MCPSessionID, "opened connection = %+v", opened)
		require.False(t, opened.SessionDeferred, "opened connection = %+v", opened)
	})
}

func TestMCPManagerRecordsDeferredSessionFailure(t *testing.T) {
	t.Parallel()
	const url = "https://deferred-failure.example.com/mcp"
	client := &fakeKernelMCPClient{
		initializeAgentIDs: []string{"session-a"},
		agentID:            "session-later",
		protocolVersion:    mcp.LegacyProtocolVersion,
	}
	h := newMCPCatalogHarness(t, url, client)
	first := h.launch("failure-first")
	h.ensureReady(first, first.conn)
	unavailable := &mcp.HTTPError{Status: http.StatusServiceUnavailable, Body: []byte("try later")}
	rejected := &mcp.HTTPError{Status: http.StatusUnauthorized, Body: []byte("token revoked")}

	t.Run("a failure that may pass is retried while opening the session", func(t *testing.T) {
		agent, deferred := h.connectFromCatalog("failure-retried")
		client.failInitializeSequences = map[string][]error{url: {unavailable, nil}}
		before := client.calls()
		_, err := h.call(agent, deferred, nil)
		require.NoError(t, err, "tool call after a retried session open")
		after := client.calls()
		require.Equal(t, before.Initialize+2, after.Initialize, "session open attempts")
		require.Equal(t, before.CallTool+1, after.CallTool, "tool calls")
		require.False(t, h.load(agent).SessionDeferred, "connection = %+v", h.load(agent))
	})

	t.Run("a failed session open fails the connection for every waiting caller", func(t *testing.T) {
		agent, deferred := h.connectFromCatalog("failure-recorded")
		opening := make(chan struct{})
		release := make(chan struct{})
		var openingOnce sync.Once
		client.beforeInitialize = func(ctx context.Context) error {
			openingOnce.Do(func() { close(opening) })
			select {
			case <-release:
				return rejected
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		before := client.calls()
		const callers = 3
		errs := make(chan error, callers)
		for range callers {
			go func() {
				_, err := h.call(agent, deferred, nil)
				errs <- err
			}()
		}
		select {
		case <-opening:
		case <-time.After(10 * time.Second):
			t.Fatal("no caller started opening the session")
		}
		time.Sleep(200 * time.Millisecond)
		close(release)
		for range callers {
			err := <-errs
			require.Error(t, err, "tool call on a server that rejects the session")
			require.True(t, mcp.InitializationRecorded(err), "failure was not recorded: %v", err)
			require.Contains(t, mcp.InitializationCause(err).Error(), "token revoked", "failure cause")
		}
		client.beforeInitialize = nil
		after := client.calls()
		require.Equal(t, before.Initialize+1, after.Initialize, "a rejected session must not be retried")
		require.Equal(t, before.CallTool, after.CallTool, "a tool was called without a session")
		failed := h.load(agent)
		require.Equal(t, executionstore.MCPConnectionStateFailed, failed.State, "connection = %+v", failed)
		require.Contains(t, failed.InitializeError, "token revoked", "connection = %+v", failed)
		require.False(t, failed.SessionDeferred, "connection = %+v", failed)
		require.False(t, failed.UsesCatalog(), "connection = %+v", failed)

		_, err := h.call(agent, failed, nil)
		require.ErrorContains(t, err, "is not ready", "tool call on a failed connection")

		t.Run("the next turn reconnects in full instead of deferring again", func(t *testing.T) {
			client.failInitializeEndpoints = map[string]error{url: rejected}
			before := client.calls()
			result, err := h.ensure(agent, failed)
			require.Error(t, err, "turn start while the server still rejects the session")
			require.True(t, mcp.InitializationRecorded(err), "failure was not recorded: %v", err)
			require.Equal(t, executionstore.MCPConnectionStateFailed, result.Conn.State, "connection = %+v", result.Conn)
			require.Equal(t, before.Initialize+1, client.calls().Initialize,
				"a failed connection must reach the server when the turn starts")

			client.failInitializeEndpoints = nil
			recovered := h.ensureReady(agent, h.load(agent))
			require.False(t, recovered.SessionDeferred, "recovered connection = %+v", recovered)
			require.Equal(t, "session-later", recovered.MCPSessionID, "recovered connection = %+v", recovered)
			_, err = h.call(agent, recovered, nil)
			require.NoError(t, err, "tool call after recovery")
		})
	})

	t.Run("a canceled caller leaves the session for the next one", func(t *testing.T) {
		agent, deferred := h.connectFromCatalog("failure-canceled")
		callerCtx, cancel := context.WithCancel(h.ctx)
		client.beforeInitialize = func(ctx context.Context) error {
			cancel()
			<-ctx.Done()
			return ctx.Err()
		}
		_, err := h.manager.CallTool(callerCtx, mcp.ToolCallInput{
			OrgID: kernelTestOrgID, ProjectID: kernelTestProjectID, AgentID: agent.id, Conn: deferred,
			Server: agent.server, Name: "greet", Arguments: json.RawMessage(`{}`),
		})
		require.ErrorIs(t, err, context.Canceled, "canceled tool call")
		client.beforeInitialize = nil
		current := h.load(agent)
		require.Equal(t, executionstore.MCPConnectionStateReady, current.State, "connection = %+v", current)
		require.True(t, current.SessionDeferred, "connection = %+v", current)
		started := time.Now()
		_, err = h.call(agent, current, nil)
		require.NoError(t, err, "tool call after a canceled one")
		require.Less(t, time.Since(started), 5*time.Second, "a canceled caller kept its lease")
		require.False(t, h.load(agent).SessionDeferred, "connection = %+v", h.load(agent))
	})
}

func TestMCPManagerRefreshesExpiredCatalogForDeferredSession(t *testing.T) {
	t.Parallel()
	client := &fakeKernelMCPClient{
		initializeAgentIDs: []string{"session-a", "session-b"},
		protocolVersion:    mcp.LegacyProtocolVersion,
	}
	h := newMCPCatalogHarness(t, "https://deferred-ttl.example.com/mcp", client)
	first := h.launch("ttl-first")
	listed := h.ensureReady(first, first.conn)
	toolsExpiry, _ := h.catalogExpiry(listed)
	require.WithinDuration(t, time.Now().Add(mcp.DefaultCatalogMinFreshness), toolsExpiry, time.Minute,
		"a session-based catalog is kept for the default freshness")

	second, deferred := h.connectFromCatalog("ttl-second")
	third, thirdDeferred := h.connectFromCatalog("ttl-third")
	fourth, fourthDeferred := h.connectFromCatalog("ttl-fourth")
	require.True(t, thirdDeferred.SessionDeferred && fourthDeferred.SessionDeferred, "connections were not deferred")

	t.Run("an expired catalog is listed again through a session of the connection's own", func(t *testing.T) {
		h.expireCatalogTools(deferred)
		client.tools = append(client.tools, &sdkmcp.Tool{Name: "wave", InputSchema: map[string]any{"type": "object"}})
		before := client.calls()
		result, err := h.ensure(second, deferred)
		require.NoError(t, err, "turn start with an expired catalog: %+v", result)
		require.True(t, result.Ready && result.Changed, "turn start with an expired catalog: %+v", result)
		require.Equal(t, fakeKernelMCPCalls{
			Discover:   before.Discover + 1,
			Initialize: before.Initialize + 1,
			Notify:     before.Notify + 1,
			ListTools:  before.ListTools + 1,
			CallTool:   before.CallTool,
		}, client.calls(), "refresh of an expired catalog")
		refreshed := result.Conn
		require.Equal(t, "session-b", refreshed.MCPSessionID, "refreshed connection = %+v", refreshed)
		require.False(t, refreshed.SessionDeferred, "refreshed connection = %+v", refreshed)
		require.Equal(t, *deferred.CatalogID, *refreshed.CatalogID, "refresh must keep the shared catalog")
		require.Equal(t, deferred.CatalogRevision+1, refreshed.CatalogRevision, "catalog revision")
		require.Contains(t, string(refreshed.ToolsSnapshot), `"wave"`, "refreshed tools")
		toolsExpiry, _ := h.catalogExpiry(refreshed)
		require.True(t, toolsExpiry.After(time.Now().Add(time.Minute)), "refresh did not renew the ttl: %s", toolsExpiry)

		before = client.calls()
		_, err = h.call(second, refreshed, nil)
		require.NoError(t, err, "tool call after the refresh")
		require.Equal(t, before.Initialize, client.calls().Initialize, "the session opened for the refresh was not reused")
	})

	t.Run("other deferred connections see the refreshed catalog without reaching the server", func(t *testing.T) {
		before := client.calls()
		result, err := h.ensure(third, thirdDeferred)
		require.NoError(t, err, "turn start after another connection refreshed the catalog")
		require.False(t, result.Changed, "turn start after another connection refreshed the catalog: %+v", result)
		require.Equal(t, before, client.calls(), "a refreshed catalog must not reach the server again")
		current := h.load(third)
		require.True(t, current.SessionDeferred, "connection = %+v", current)
		require.Contains(t, string(current.ToolsSnapshot), `"wave"`, "connection did not see the refreshed tools")
	})

	t.Run("a deferred connection upgrades when the server turns stateless", func(t *testing.T) {
		client.stateless = true
		h.expireCatalogTools(thirdDeferred)
		before := client.calls()
		upgraded := h.ensureReady(third, h.load(third))
		after := client.calls()
		require.Equal(t, before.Initialize, after.Initialize, "a stateless server was sent a session handshake")
		require.Equal(t, before.ListTools+1, after.ListTools, "tool lists")
		require.Equal(t, mcp.StatelessProtocolVersion, upgraded.ProtocolVersion, "upgraded connection = %+v", upgraded)
		require.False(t, upgraded.SessionDeferred, "upgraded connection = %+v", upgraded)

		before = client.calls()
		adopted := h.ensureReady(fourth, fourthDeferred)
		require.Equal(t, before, client.calls(), "adopting a fresh stateless catalog reached the server")
		require.Equal(t, mcp.StatelessProtocolVersion, adopted.ProtocolVersion, "adopted connection = %+v", adopted)
		require.False(t, adopted.SessionDeferred, "adopted connection = %+v", adopted)
		_, err := h.call(fourth, adopted, nil)
		require.NoError(t, err, "stateless tool call")
		_, err = h.call(fourth, fourthDeferred, nil)
		require.NoError(t, err, "tool call with a record read before the upgrade")
		require.Equal(t, before.Initialize, client.calls().Initialize, "a stateless server was sent a session handshake")
	})
}

func TestMCPManagerRespectsStatelessCatalogTTLs(t *testing.T) {
	t.Parallel()
	const hour = int(time.Hour / time.Millisecond)
	client := &fakeKernelMCPClient{stateless: true, discoverTTLMs: hour}
	h := newMCPCatalogHarness(t, "https://stateless-ttl.example.com/mcp", client)
	first := h.launch("stateless-ttl-first")
	conn := h.ensureReady(first, first.conn)
	require.Equal(t, fakeKernelMCPCalls{Discover: 1, ListTools: 1}, client.calls(), "first connection")
	toolsExpiry, discoverExpiry := h.catalogExpiry(conn)
	require.WithinDuration(t, time.Now().Add(mcp.DefaultCatalogMinFreshness), toolsExpiry, time.Minute,
		"tools without a ttl are kept for the default freshness")
	require.WithinDuration(t, time.Now().Add(time.Hour), discoverExpiry, time.Minute,
		"server/discover is kept for the ttl the server asked for")

	second, cached := h.connectFromCatalog("stateless-ttl-second")
	require.Equal(t, mcp.StatelessProtocolVersion, cached.ProtocolVersion, "second connection = %+v", cached)
	result, err := h.ensure(second, cached)
	require.NoError(t, err, "turn start with a fresh catalog")
	require.False(t, result.Changed, "turn start with a fresh catalog: %+v", result)
	require.Equal(t, fakeKernelMCPCalls{Discover: 1, ListTools: 1}, client.calls(),
		"a fresh stateless catalog must not reach the server")

	t.Run("expired tools are listed again without repeating a fresh server/discover", func(t *testing.T) {
		h.expireCatalogTools(conn)
		before := client.calls()
		h.ensureReady(first, conn)
		refreshed := h.load(first)
		require.Equal(t, fakeKernelMCPCalls{Discover: before.Discover, ListTools: before.ListTools + 1},
			client.calls(), "refresh of expired tools")
		require.Equal(t, conn.CatalogRevision+1, refreshed.CatalogRevision, "catalog revision")
		require.Equal(t, "fake stateless server", refreshed.Instructions, "refresh lost the cached server/discover")
		toolsExpiry, discoverAfter := h.catalogExpiry(conn)
		require.True(t, toolsExpiry.After(time.Now().Add(time.Minute)), "refresh did not renew the tools ttl")
		require.WithinDuration(t, discoverExpiry, discoverAfter, 5*time.Second,
			"reusing server/discover must not extend how long it is kept")
		conn = refreshed
	})

	t.Run("a cached server/discover the server no longer accepts is fetched again", func(t *testing.T) {
		h.expireCatalogTools(conn)
		data, err := json.Marshal(map[string]any{"supported": []string{mcp.StatelessProtocolVersion}})
		require.NoError(t, err)
		client.listToolsErrors = []error{&mcp.RPCError{
			Code: mcp.CodeUnsupportedProtocolVersion, Message: "unsupported", Data: data,
			HTTPStatus: http.StatusBadRequest,
		}}
		before := client.calls()
		conn = h.ensureReady(first, conn)
		require.Equal(t, fakeKernelMCPCalls{Discover: before.Discover + 1, ListTools: before.ListTools + 2},
			client.calls(), "refresh after the cached server/discover was rejected")
	})

	t.Run("an expired server/discover is fetched again with the tools", func(t *testing.T) {
		_, err := h.fixture.Pool.Exec(h.ctx,
			`UPDATE mcp_server_catalogs
			 SET tools_expires_at = statement_timestamp() - interval '1 second',
			     discover_expires_at = statement_timestamp() - interval '1 second'
			 WHERE id = $1`, *conn.CatalogID)
		require.NoError(t, err, "expire catalog")
		before := client.calls()
		conn = h.ensureReady(first, conn)
		require.Equal(t, fakeKernelMCPCalls{Discover: before.Discover + 1, ListTools: before.ListTools + 1},
			client.calls(), "refresh of an expired catalog")
	})

	t.Run("a preview always asks the server", func(t *testing.T) {
		before := client.calls()
		_, err := h.manager.DiscoverTools(h.ctx, kernelTestOrgID, kernelTestProjectID, h.url, nil)
		require.NoError(t, err, "preview")
		require.Equal(t, fakeKernelMCPCalls{Discover: before.Discover + 1, ListTools: before.ListTools + 1},
			client.calls(), "preview of a fresh catalog")
	})

	t.Run("the tools ttl the server asks for is honored within bounds", func(t *testing.T) {
		for name, tc := range map[string]struct {
			ttlMs int
			want  time.Duration
		}{
			"shorter than the minimum": {ttlMs: 1_000, want: mcp.DefaultCatalogMinFreshness},
			"within bounds":            {ttlMs: 2 * hour, want: 2 * time.Hour},
			"longer than the maximum":  {ttlMs: 24 * 365 * hour, want: mcp.MaxCatalogFreshness},
		} {
			client.toolsTTLMs = tc.ttlMs
			h.expireCatalogTools(conn)
			conn = h.ensureReady(first, conn)
			toolsExpiry, _ := h.catalogExpiry(conn)
			require.WithinDuration(t, time.Now().Add(tc.want), toolsExpiry, time.Minute, "tools ttl %s", name)
		}
	})
}
