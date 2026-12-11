//go:build integration

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/mcp"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationblob"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

type ownedMCPToolClient struct {
	initializeCount  atomic.Int32
	initializeBudget atomic.Int64
	callToolCount    atomic.Int32
	callTool         func(context.Context) (*sdkmcp.CallToolResult, error)
	initialize       func() error
	// initializeConn, when set, decides each server's initialization by its connection.
	initializeConn func(mcp.Conn) error
}

func (*ownedMCPToolClient) Discover(context.Context, mcp.Conn, string) (mcp.DiscoverResult, error) {
	return mcp.DiscoverResult{}, &mcp.HTTPError{
		Status: http.StatusBadRequest,
		Body:   []byte("Bad Request: session required"),
	}
}

func (c *ownedMCPToolClient) Initialize(
	ctx context.Context,
	conn mcp.Conn,
	_ string,
) (string, mcp.InitializeResult, error) {
	c.initializeCount.Add(1)
	if deadline, ok := ctx.Deadline(); ok {
		c.initializeBudget.Store(int64(time.Until(deadline)))
	}
	if c.initializeConn != nil {
		if err := c.initializeConn(conn); err != nil {
			return "", mcp.InitializeResult{}, err
		}
	}
	if c.initialize != nil {
		if err := c.initialize(); err != nil {
			return "", mcp.InitializeResult{}, err
		}
	}
	return "refreshed-session", mcp.InitializeResult{
		ProtocolVersion:    mcp.LegacyProtocolVersion,
		ServerCapabilities: json.RawMessage(`{"tools":{}}`),
		ServerInfo:         json.RawMessage(`{"name":"fixture"}`),
	}, nil
}

func (*ownedMCPToolClient) Notify(context.Context, mcp.Conn, string, json.RawMessage) error {
	return nil
}

func (*ownedMCPToolClient) Call(
	context.Context,
	mcp.Conn,
	string,
	json.RawMessage,
	int64,
) (json.RawMessage, error) {
	return nil, errors.New("unexpected generic MCP call")
}

func (*ownedMCPToolClient) ListTools(
	context.Context,
	mcp.Conn,
	int64,
	string,
) (mcp.ToolsPage, error) {
	return mcp.ToolsPage{Tools: []*sdkmcp.Tool{{Name: "greet", InputSchema: map[string]any{"type": "object"}}}}, nil
}

func (c *ownedMCPToolClient) CallTool(
	ctx context.Context,
	_ mcp.Conn,
	_ int64,
	_ mcp.ToolCall,
) (*sdkmcp.CallToolResult, error) {
	c.callToolCount.Add(1)
	if c.callTool == nil {
		return nil, errors.New("unexpected MCP tool call")
	}
	return c.callTool(ctx)
}

func TestMCPConnectionRefreshesAndPersistsExpiredOAuthToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "mcp-oauth-refresh", true)

	var refreshCount atomic.Int32
	firstRefreshStarted := make(chan struct{})
	releaseFirstRefresh := make(chan struct{})
	secondRefreshStarted := make(chan struct{})
	releaseSecondRefresh := make(chan struct{})
	firstRefreshReleased := false
	secondRefreshReleased := false
	defer func() {
		if !firstRefreshReleased {
			close(releaseFirstRefresh)
		}
		if !secondRefreshReleased {
			close(releaseSecondRefresh)
		}
	}()
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("resource") != "https://example.com/mcp" {
			http.Error(w, "invalid refresh request", http.StatusBadRequest)
			return
		}
		var release <-chan struct{}
		var response string
		switch refreshCount.Add(1) {
		case 1:
			if r.Form.Get("refresh_token") != "refresh-old" {
				http.Error(w, "invalid first refresh token", http.StatusBadRequest)
				return
			}
			close(firstRefreshStarted)
			release = releaseFirstRefresh
			response = `{"access_token":"access-new","refresh_token":"refresh-new","token_type":"Bearer","expires_in":3600}`
		case 2:
			if r.Form.Get("refresh_token") != "refresh-new" {
				http.Error(w, "invalid second refresh token", http.StatusBadRequest)
				return
			}
			close(secondRefreshStarted)
			release = releaseSecondRefresh
			response = `{"access_token":"access-stale","refresh_token":"refresh-stale","token_type":"Bearer","expires_in":3600}`
		default:
			http.Error(w, "unexpected refresh request", http.StatusBadRequest)
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(response)); err != nil {
			t.Errorf("write OAuth refresh response: %v", err)
		}
	}))
	t.Cleanup(tokenServer.Close)

	secret, initialVersion, err := fixture.Store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          toolsTestOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: toolsTestProjectID,
		Name:           "mcp-oauth-refresh",
		Material: secrets.OAuthTokenSetMaterial{
			AccessToken:         "access-old",
			AccessTokenLifetime: secrets.FixedOAuthAccessTokenLifetime(time.Hour),
			Refresh: &secrets.OAuthRefreshMaterial{
				RefreshToken:  "refresh-old",
				TokenEndpoint: tokenServer.URL,
				ClientID:      "client-id",
				Resource:      "https://example.com/mcp",
			},
		},
		Actor: toolsTestUserPrincipal(fixture.User.ID),
	})
	require.NoError(t, err, "create MCP OAuth secret")
	_, err = fixture.Pool.Exec(ctx, `
		UPDATE secret_versions
		SET created_at = statement_timestamp() - interval '2 hours',
		    oauth_access_token_expires_at = statement_timestamp() - interval '1 hour'
		WHERE org_id = $1 AND id = $2
	`, toolsTestOrgID, initialVersion.ID)
	require.NoError(t, err, "expire MCP OAuth access token")
	conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, toolsTestProjectID, fixture.Agent.ID, "docs")
	require.NoError(t, err, "load MCP connection")
	require.True(t, found, "load MCP connection")
	server := agentconfig.RuntimeMCPServer{
		ServerKey: "docs",
		URL:       conn.EndpointURL,
		Auth:      &agentconfig.RuntimeMCPAuth{Type: agentconfig.MCPAuthTypeOAuth, SecretID: secret.ID},
	}
	bindIntegrationMCPConnection(t, &conn, server)
	manager := mcp.Manager{
		Execution:            fixture.Store.Execution(),
		Secrets:              fixture.Store.Secrets(),
		OAuthHTTPClient:      tokenServer.Client(),
		OAuthRefreshLeaseTTL: 10 * time.Second,
	}

	type connectionResult struct {
		conn mcp.Conn
		err  error
	}
	refreshCtx, cancelRefresh := context.WithCancel(ctx)
	connected := make(chan connectionResult, 1)
	go func() {
		wireConn, _, connectErr := manager.Connection(refreshCtx, toolsTestOrgID, toolsTestProjectID, conn, server, "",
			"")
		connected <- connectionResult{conn: wireConn, err: connectErr}
	}()
	select {
	case <-firstRefreshStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first OAuth refresh request did not start")
	}
	cancelRefresh()
	close(releaseFirstRefresh)
	firstRefreshReleased = true
	connection := <-connected
	require.NoError(t, connection.err, "connect with expired MCP OAuth token")
	wireConn := connection.conn
	require.Equal(t, "access-new", wireConn.BearerToken, "refreshed MCP connection token")
	require.Equal(t, int32(1), refreshCount.Load(), "refreshed MCP connection token")
	payload, err := fixture.Store.Secrets().ReadProjectAvailableSecretPayload(
		ctx,
		secretstore.ReadProjectAvailableSecretPayloadInput{
			OrgID: toolsTestOrgID, ProjectID: toolsTestProjectID, SecretID: secret.ID, Kind: secrets.KindOAuthTokenSet,
		},
	)
	require.NoError(t, err, "read refreshed MCP OAuth secret")
	if payload.CurrentVersionID == initialVersion.ID || payload.Payload[secrets.KeyAccessToken] != "access-new" ||
		payload.Payload[secrets.KeyRefreshToken] != "refresh-new" ||
		payload.OAuthAccessTokenRemaining <= 50*time.Minute {
		t.Fatalf("refreshed MCP OAuth secret = %+v", payload)
	}
	_, err = fixture.Pool.Exec(ctx, `
		UPDATE secret_versions
		SET created_at = statement_timestamp() - interval '2 hours',
		    oauth_access_token_expires_at = statement_timestamp() - interval '1 hour'
		WHERE org_id = $1 AND id = $2
	`, toolsTestOrgID, payload.CurrentVersionID)
	require.NoError(t, err, "expire refreshed MCP OAuth access token")
	connected = make(chan connectionResult, 1)
	go func() {
		wireConn, _, connectErr := manager.Connection(context.Background(), toolsTestOrgID, toolsTestProjectID, conn,
			server, "", "")
		connected <- connectionResult{conn: wireConn, err: connectErr}
	}()
	select {
	case <-secondRefreshStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("second OAuth refresh request did not start")
	}
	manualSecret, _, err := fixture.Store.Secrets().CreateSecretVersion(ctx, secretstore.CreateSecretVersionInput{
		OrgID:    toolsTestOrgID,
		SecretID: secret.ID,
		Material: secrets.OAuthTokenSetMaterial{
			AccessToken:         "access-manual",
			AccessTokenLifetime: secrets.FixedOAuthAccessTokenLifetime(time.Hour),
			Refresh: &secrets.OAuthRefreshMaterial{
				RefreshToken:  "refresh-manual",
				TokenEndpoint: tokenServer.URL,
				ClientID:      "client-id",
				Resource:      "https://example.com/mcp",
			},
		},
		Actor: toolsTestUserPrincipal(fixture.User.ID),
	})
	require.NoError(t, err, "manual OAuth update during provider refresh")
	close(releaseSecondRefresh)
	secondRefreshReleased = true
	connection = <-connected
	require.NoError(t, connection.err, "connect after manual OAuth replacement")
	require.Equal(t, "access-manual", connection.conn.BearerToken, "connection after manual replacement token")
	require.Equal(t, int32(2), refreshCount.Load(), "connection after manual replacement token")
	payload, err = fixture.Store.Secrets().ReadProjectAvailableSecretPayload(
		ctx,
		secretstore.ReadProjectAvailableSecretPayloadInput{
			OrgID: toolsTestOrgID, ProjectID: toolsTestProjectID, SecretID: secret.ID, Kind: secrets.KindOAuthTokenSet,
		},
	)
	require.NoError(t, err, "read manually replaced MCP OAuth secret")
	if payload.CurrentVersionID != manualSecret.CurrentVersionID ||
		payload.Payload[secrets.KeyAccessToken] != "access-manual" ||
		payload.Payload[secrets.KeyRefreshToken] != "refresh-manual" {
		t.Fatalf("manually replaced MCP OAuth secret = %+v", payload)
	}

	wireConn, _, err = manager.Connection(ctx, toolsTestOrgID, toolsTestProjectID, conn, server, "", "")
	require.NoError(t, err, "connect with persisted MCP OAuth token")
	require.Equal(t, "access-manual", wireConn.BearerToken, "persisted MCP connection token")
	require.Equal(t, int32(2), refreshCount.Load(), "persisted MCP connection token")
}

func TestSigV4MCPConnectionRechecksSecretGrant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "mcp-aws-grant", true)
	var authorization atomic.Value
	var sessionToken atomic.Value
	var requests atomic.Int32
	endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		authorization.Store(r.Header.Get("Authorization"))
		sessionToken.Store(r.Header.Get("X-Amz-Security-Token"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	defer endpoint.Close()
	secret, _, err := fixture.Store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     toolsTestOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "aws-read-only",
		Material: secrets.AWSCredentialsMaterial{
			AccessKeyID:     "AKIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "session-token",
		},
		Actor: toolsTestUserPrincipal(fixture.User.ID),
	})
	require.NoError(t, err, "create AWS credentials secret")
	grant, err := fixture.Store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           toolsTestOrgID,
		SecretID:        secret.ID,
		TargetProjectID: toolsTestProjectID,
		Actor:           toolsTestUserPrincipal(fixture.User.ID),
	})
	require.NoError(t, err, "grant AWS credentials secret")
	conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, toolsTestProjectID, fixture.Agent.ID, "docs")
	require.NoError(t, err, "load MCP connection")
	require.True(t, found, "load MCP connection")
	conn.EndpointURL = endpoint.URL
	server := agentconfig.RuntimeMCPServer{
		ServerKey: "docs",
		URL:       conn.EndpointURL,
		Auth: &agentconfig.RuntimeMCPAuth{
			Type:     agentconfig.MCPAuthTypeSigV4,
			SecretID: secret.ID,
			Service:  "execute-api",
			Region:   "us-west-2",
		},
	}
	bindIntegrationMCPConnection(t, &conn, server)
	manager := mcp.Manager{Secrets: fixture.Store.Secrets()}
	wireConn, _, err := manager.Connection(ctx, toolsTestOrgID, toolsTestProjectID, conn, server, "", "")
	require.NoError(t, err, "connect with granted AWS credentials")
	client := mcp.New(mcp.Options{HTTPClient: endpoint.Client()})
	_, err = client.Call(ctx, wireConn, "ping", json.RawMessage(`{}`), 1)
	require.NoError(t, err, "call with granted AWS credentials")
	gotAuthorization, _ := authorization.Load().(string)
	require.Contains(t, gotAuthorization, "AWS4-HMAC-SHA256 Credential=AKIAEXAMPLE/",
		"unexpected AWS Authorization header")
	require.Contains(t, gotAuthorization, "/us-west-2/execute-api/aws4_request", "unexpected AWS Authorization header")
	gotSessionToken, _ := sessionToken.Load().(string)
	require.Equal(t, "session-token", gotSessionToken, "AWS session token")
	_, err = fixture.Store.Secrets().DeleteSecretGrant(ctx, secretstore.DeleteSecretGrantInput{
		OrgID:    toolsTestOrgID,
		SecretID: secret.ID,
		GrantID:  grant.ID,
		Actor:    toolsTestUserPrincipal(fixture.User.ID),
	})
	require.NoError(t, err, "delete AWS credentials grant")
	_, _, err = manager.Connection(ctx, toolsTestOrgID, toolsTestProjectID, conn, server, "", "")
	require.Error(t, err, "expected revoked AWS credentials grant to block the connection")
	require.Equal(t, int32(1), requests.Load(), "AWS MCP requests after grant revocation")
}

func TestMCPDispatchRunsAsynchronouslyUnderRuntimeOwnership(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "mcp-async-runtime", true)
	markIntegrationMCPConnectionReady(t, ctx, fixture)
	call := fixture.recordToolCall(t, ctx, "call_mcp_async_runtime", toolcatalog.MCPRuntimeToolName("docs", "greet"),
		`{"name":"Ada"}`, fixture.Now.Add(20*time.Second))

	started := make(chan struct{})
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	client := &ownedMCPToolClient{callTool: func(ctx context.Context) (*sdkmcp.CallToolResult, error) {
		close(started)
		select {
		case <-release:
			return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "hello"}}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	executor := Executor{Store: fixture.Store, MCP: client}
	scope := NewAsyncExecutionScope(nil)
	result, err := executor.Dispatch(WithAsyncExecutionScope(ctx, scope), fixture.turn(), call)
	require.NoError(t, err, "dispatch MCP tool")
	require.Equal(t, DispatchDeferred, result.Disposition, "MCP dispatch result = %+v, want deferred", result)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("MCP HTTP call did not start")
	}
	toolCallID := fixture.toolCallID(t, ctx, call.ID)
	var toolType string
	var state string
	var runtimeLockID uuid.UUID
	require.NoError(t, fixture.Pool.QueryRow(
		ctx,
		`
SELECT call.type, call.state, call.runtime_lock_id
FROM tool_calls call
WHERE call.id = $1
`,
		toolCallID,
	).Scan(&toolType, &state, &runtimeLockID), "load running MCP tool call")
	require.Equal(t, toolcatalog.ToolTypeMCP, toolType, "running MCP tool call type")
	require.Equal(t, "running", state, "running MCP tool call state")
	require.Equal(t, fixture.Lock.ID, runtimeLockID, "running MCP tool call runtime lock")
	duplicateScope := NewAsyncExecutionScope(NewAsyncExecutionLimiter(1))
	duplicateResult, err := executor.Dispatch(WithAsyncExecutionScope(ctx, duplicateScope), fixture.turn(), call)
	require.NoError(t, err, "duplicate MCP dispatch")
	require.Equal(t, DispatchDeferred, duplicateResult.Disposition, "duplicate MCP dispatch result = %+v, want deferred",
		duplicateResult)
	duplicateScope.Seal()
	select {
	case <-duplicateScope.Done():
	case <-time.After(time.Second):
		t.Fatal("duplicate MCP dispatch did not release its unused async reservation")
	}
	require.False(t, duplicateScope.Started(), "duplicate MCP dispatch marked its unused async reservation as started")
	require.Equal(t, int32(1), client.callToolCount.Load(), "MCP tool calls after duplicate dispatch")
	released = true
	close(release)
	settleIntegrationAsyncDispatch(t, scope)
	assertIntegrationToolCallState(t, ctx, fixture, toolCallID, "completed")
}

func TestMCPDispatchRecordsRemoteToolErrorAsFailed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "mcp-remote-error", true)
	markIntegrationMCPConnectionReady(t, ctx, fixture)
	call := fixture.recordToolCall(t, ctx, "call_mcp_remote_error", toolcatalog.MCPRuntimeToolName("docs", "greet"),
		`{"name":"Ada"}`, fixture.Now.Add(20*time.Second))
	client := &ownedMCPToolClient{callTool: func(context.Context) (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "remote tool rejected the request"}},
			IsError: true,
		}, nil
	}}
	executor := Executor{Store: fixture.Store, MCP: client}
	scope := NewAsyncExecutionScope(nil)
	result, err := executor.Dispatch(WithAsyncExecutionScope(ctx, scope), fixture.turn(), call)
	require.NoError(t, err, "dispatch MCP tool")
	require.Equal(t, DispatchDeferred, result.Disposition, "MCP dispatch result = %+v, want deferred", result)
	toolCallID := fixture.toolCallID(t, ctx, call.ID)
	settleIntegrationAsyncDispatch(t, scope)
	assertIntegrationToolCallState(t, ctx, fixture, toolCallID, "completed")
	record, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, toolCallID)
	require.NoError(t, err, "load failed MCP tool call")
	require.Equal(t, executionstore.ToolResultOutcomeFailed, record.Outcome, "failed MCP tool call = %+v", record)
	require.Contains(t, string(record.ResultContentParts), "remote tool rejected the request",
		"failed MCP tool call = %+v", record)
}

func TestMCPDispatchPersistsMediaAndStructuredContentInOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "mcp-media-result", true,
		storage.WithBlobStore(integrationblob.MustOpen(t, ctx)))
	markIntegrationMCPConnectionReady(t, ctx, fixture)
	call := fixture.recordToolCall(t, ctx, "call_mcp_media_result", toolcatalog.MCPRuntimeToolName("docs", "greet"),
		`{"name":"Ada"}`, fixture.Now.Add(20*time.Second))
	media := []byte("\x89PNG\r\n\x1a\nmcp-result")
	client := &ownedMCPToolClient{callTool: func(context.Context) (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{
				&sdkmcp.TextContent{Text: "before"},
				&sdkmcp.ImageContent{MIMEType: "image/png", Data: media},
			},
			StructuredContent: map[string]any{"count": 1},
		}, nil
	}}
	executor := Executor{Store: fixture.Store, MCP: client}
	scope := NewAsyncExecutionScope(nil)
	result, err := executor.Dispatch(WithAsyncExecutionScope(ctx, scope), fixture.turn(), call)
	require.NoError(t, err, "dispatch MCP media tool")
	require.Equal(t, DispatchDeferred, result.Disposition, "MCP dispatch result = %+v, want deferred", result)
	toolCallID := fixture.toolCallID(t, ctx, call.ID)
	settleIntegrationAsyncDispatch(t, scope)
	assertIntegrationToolCallState(t, ctx, fixture, toolCallID, "completed")
	record, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, toolCallID)
	require.NoError(t, err, "load completed MCP media tool")
	var parts []map[string]any
	require.NoError(t, json.Unmarshal(record.ResultContentParts, &parts), "decode MCP media result")
	if len(parts) != 3 ||
		parts[0]["type"] != "text" ||
		parts[1]["type"] != "media_ref" ||
		parts[2]["type"] != "structured_data" {
		t.Fatalf("MCP media result order = %s", record.ResultContentParts)
	}
	rawArtifactID, ok := parts[1]["artifact_id"].(string)
	if !ok {
		t.Fatalf("MCP media result artifact id = %v", parts[1]["artifact_id"])
	}
	artifactID, err := uuid.Parse(rawArtifactID)
	require.NoError(t, err, "parse MCP result artifact id")
	content, artifact, err := fixture.Store.Artifacts().GetArtifactBlob(ctx, toolsTestProjectID, fixture.Agent.ID,
		artifactID)
	require.NoError(t, err, "load MCP result artifact")
	require.Equal(t, "image/png", artifact.ContentType, "MCP result artifact content_type content=%q", content)
	require.True(t, bytes.Equal(content, media), "MCP result artifact content_type content=%q", content)
}

func TestMCPDispatchRejectsInactiveRuntimeBeforeExternalCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "mcp-inactive-replay", true)
	markIntegrationMCPConnectionReady(t, ctx, fixture)
	call := fixture.recordToolCall(t, ctx, "call_mcp_inactive_replay", toolcatalog.MCPRuntimeToolName("docs", "greet"),
		`{"name":"Ada"}`, fixture.Now.Add(20*time.Second))

	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, toolsTestProjectID, fixture.Agent.ID,
		fixture.Lock.ID), "release runtime lock")
	client := &ownedMCPToolClient{callTool: func(context.Context) (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{}, nil
	}}
	executor := Executor{Store: fixture.Store, MCP: client}
	if _, err := executor.Dispatch(ctx, fixture.turn(), call); !errors.Is(err, storeerr.ErrRuntimeLockInactive) {
		t.Fatalf("dispatch with inactive runtime error = %v, want ErrRuntimeLockInactive", err)
	}
	require.Equal(t, int32(0), client.callToolCount.Load(), "MCP tool calls")
}

func TestMCPDispatchOpensDeferredSessionOnFirstToolCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "mcp-deferred-session", true)
	bindIntegrationMCPConnectionToCatalog(t, ctx, fixture, true)
	call := fixture.recordToolCall(t, ctx, "call_mcp_deferred_session", toolcatalog.MCPRuntimeToolName("docs", "greet"),
		`{"name":"Ada"}`, fixture.Now.Add(20*time.Second))

	var toolBudget atomic.Int64
	client := &ownedMCPToolClient{callTool: func(ctx context.Context) (*sdkmcp.CallToolResult, error) {
		if deadline, ok := ctx.Deadline(); ok {
			toolBudget.Store(int64(time.Until(deadline)))
		}
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "hello Ada"}}}, nil
	}}
	executor := Executor{Store: fixture.Store, MCP: client}
	scope := NewAsyncExecutionScope(nil)
	result, err := executor.Dispatch(WithAsyncExecutionScope(ctx, scope), fixture.turn(), call)
	require.NoError(t, err, "dispatch MCP tool")
	require.Equal(t, DispatchDeferred, result.Disposition, "MCP dispatch result = %+v, want deferred", result)
	toolCallID := fixture.toolCallID(t, ctx, call.ID)
	settleIntegrationAsyncDispatch(t, scope)
	assertIntegrationToolCallState(t, ctx, fixture, toolCallID, "completed")
	record, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, toolCallID)
	require.NoError(t, err, "load MCP tool call")
	require.Equal(t, executionstore.ToolResultOutcomeSucceeded, record.Outcome, "MCP tool call = %+v", record)
	require.Equal(t, int32(1), client.initializeCount.Load(), "sessions opened")
	require.Equal(t, int32(1), client.callToolCount.Load(), "MCP tool calls")
	if budget := time.Duration(client.initializeBudget.Load()); budget <= 0 || budget > 15*time.Second {
		t.Fatalf("session open budget = %s, want at most 15s", budget)
	}
	if budget := time.Duration(toolBudget.Load()); budget <= time.Minute {
		t.Fatalf("tool call budget = %s, want the tool call's own budget", budget)
	}
	conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, toolsTestProjectID, fixture.Agent.ID, "docs")
	require.NoError(t, err, "load MCP connection")
	require.True(t, found, "load MCP connection")
	require.False(t, conn.SessionDeferred, "connection = %+v", conn)
	require.Equal(t, "refreshed-session", conn.MCPSessionID, "connection = %+v", conn)
}

func TestMCPDispatchReportsConnectionFailureWhenDeferredSessionCannotOpen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "mcp-deferred-failure", true)
	bindIntegrationMCPConnectionToCatalog(t, ctx, fixture, true)
	call := fixture.recordToolCall(t, ctx, "call_mcp_deferred_failure", toolcatalog.MCPRuntimeToolName("docs", "greet"),
		`{"name":"Ada"}`, fixture.Now.Add(20*time.Second))

	client := &ownedMCPToolClient{
		initialize: func() error {
			return &mcp.HTTPError{Status: http.StatusUnauthorized, Body: []byte("token revoked")}
		},
		callTool: func(context.Context) (*sdkmcp.CallToolResult, error) { return &sdkmcp.CallToolResult{}, nil },
	}
	executor := Executor{Store: fixture.Store, MCP: client}
	scope := NewAsyncExecutionScope(nil)
	_, err := executor.Dispatch(WithAsyncExecutionScope(ctx, scope), fixture.turn(), call)
	require.NoError(t, err, "dispatch MCP tool")
	toolCallID := fixture.toolCallID(t, ctx, call.ID)
	settleIntegrationAsyncDispatch(t, scope)
	assertIntegrationToolCallState(t, ctx, fixture, toolCallID, "completed")
	record, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, toolCallID)
	require.NoError(t, err, "load MCP tool call")
	require.Equal(t, executionstore.ToolResultOutcomeFailed, record.Outcome, "MCP tool call = %+v", record)
	require.Contains(t, string(record.ResultContentParts), "mcp_connection_failed", "MCP tool call = %+v", record)
	require.Contains(t, string(record.ResultContentParts), "token revoked", "MCP tool call = %+v", record)
	require.Equal(t, int32(1), client.initializeCount.Load(), "session open attempts")
	require.Equal(t, int32(0), client.callToolCount.Load(), "a tool was called without a session")
	conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, toolsTestProjectID, fixture.Agent.ID, "docs")
	require.NoError(t, err, "load MCP connection")
	require.True(t, found, "load MCP connection")
	require.Equal(t, executionstore.MCPConnectionStateFailed, conn.State, "connection = %+v", conn)
	require.Contains(t, conn.InitializeError, "token revoked", "connection = %+v", conn)
}

func TestMCPDispatchDoesNotOpenDeferredSessionAfterOwnershipLoss(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "mcp-deferred-lost", true)
	bindIntegrationMCPConnectionToCatalog(t, ctx, fixture, true)
	call := fixture.recordToolCall(t, ctx, "call_mcp_deferred_lost", toolcatalog.MCPRuntimeToolName("docs", "greet"),
		`{"name":"Ada"}`, fixture.Now.Add(20*time.Second))
	conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, toolsTestProjectID, fixture.Agent.ID, "docs")
	require.NoError(t, err, "load MCP connection")
	require.True(t, found, "load MCP connection")
	contract, err := agentConfigContract(ctx, fixture.Store, toolsTestProjectID, fixture.AgentConfig.ID)
	require.NoError(t, err, "load runtime contract")
	require.Len(t, contract.MCPServers, 1, "runtime contract")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, toolsTestProjectID, fixture.Agent.ID,
		fixture.Lock.ID), "release runtime lock")

	client := &ownedMCPToolClient{callTool: func(context.Context) (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{}, nil
	}}
	executor := Executor{Store: fixture.Store, MCP: client}
	turn := fixture.turn()
	_, err = executor.mcpManager().CallTool(ctx, mcp.ToolCallInput{
		OrgID:     turn.OrgID,
		ProjectID: turn.ProjectID,
		AgentID:   turn.AgentID,
		Conn:      conn,
		Server:    contract.MCPServers[0],
		Name:      call.Name,
		BeforeSend: func(ctx context.Context) error {
			return turn.toolAuthority().ensureActive(ctx, executor, turn)
		},
	})
	require.ErrorIs(t, err, storeerr.ErrRuntimeLockInactive, "tool call after ownership loss")
	require.Equal(t, int32(0), client.initializeCount.Load(), "a turn that lost its lock opened a session")
	require.Equal(t, int32(0), client.callToolCount.Load(), "MCP tool calls")
	current, _, err := fixture.Store.Execution().GetMCPConnection(ctx, toolsTestProjectID, fixture.Agent.ID, "docs")
	require.NoError(t, err, "reload MCP connection")
	require.True(t, current.SessionDeferred, "a turn that lost its lock changed the connection: %+v", current)
}

func TestMCPCatalogSurvivesOAuthAccessTokenRefresh(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "mcp-oauth-catalog", true)
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"access-new","refresh_token":"refresh-new","token_type":"Bearer","expires_in":3600}`))
	}))
	t.Cleanup(tokenServer.Close)
	secret, initialVersion, err := fixture.Store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          toolsTestOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: toolsTestProjectID,
		Name:           "mcp-oauth-catalog",
		Material: secrets.OAuthTokenSetMaterial{
			AccessToken:         "access-old",
			AccessTokenLifetime: secrets.FixedOAuthAccessTokenLifetime(time.Hour),
			Refresh: &secrets.OAuthRefreshMaterial{
				RefreshToken:  "refresh-old",
				TokenEndpoint: tokenServer.URL,
				ClientID:      "client-id",
				Resource:      "https://example.com/mcp",
			},
		},
		Actor: toolsTestUserPrincipal(fixture.User.ID),
	})
	require.NoError(t, err, "create MCP OAuth secret")
	conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, toolsTestProjectID, fixture.Agent.ID, "docs")
	require.NoError(t, err, "load MCP connection")
	require.True(t, found, "load MCP connection")
	server := agentconfig.RuntimeMCPServer{
		ServerKey: "docs",
		URL:       conn.EndpointURL,
		Auth:      &agentconfig.RuntimeMCPAuth{Type: agentconfig.MCPAuthTypeOAuth, SecretID: secret.ID},
	}
	bindIntegrationMCPConnection(t, &conn, server)
	manager := mcp.Manager{
		Execution:       fixture.Store.Execution(),
		Secrets:         fixture.Store.Secrets(),
		OAuthHTTPClient: tokenServer.Client(),
	}
	_, identity, err := manager.Connection(ctx, toolsTestOrgID, toolsTestProjectID, conn, server, "", "")
	require.NoError(t, err, "connect with a fresh token")
	require.Equal(t, initialVersion.ID, identity.Credential.SecretVersionID, "catalog identity before the refresh")
	owner := uuid.New()
	placeholder, acquired, err := fixture.Store.Execution().AcquireMCPServerCatalogRefreshLease(ctx,
		executionstore.AcquireMCPServerCatalogRefreshLeaseInput{Identity: identity, OwnerToken: owner, TTL: time.Minute})
	require.NoError(t, err, "acquire catalog lease")
	require.True(t, acquired, "acquire catalog lease")
	cached, err := fixture.Store.Execution().MarkMCPServerCatalogFetched(ctx,
		executionstore.MarkMCPServerCatalogFetchedInput{
			OrgID:           toolsTestOrgID,
			ID:              placeholder.ID,
			OwnerToken:      owner,
			ProtocolVersion: mcp.LegacyProtocolVersion,
			ToolsSnapshot:   json.RawMessage(`[{"name":"greet"}]`),
			ToolsFreshFor:   time.Hour,
		})
	require.NoError(t, err, "cache catalog")

	_, err = fixture.Pool.Exec(ctx, `
		UPDATE secret_versions
		SET created_at = statement_timestamp() - interval '2 hours',
		    oauth_access_token_expires_at = statement_timestamp() - interval '1 hour'
		WHERE org_id = $1 AND id = $2
	`, toolsTestOrgID, initialVersion.ID)
	require.NoError(t, err, "expire MCP OAuth access token")
	wireConn, refreshed, err := manager.Connection(ctx, toolsTestOrgID, toolsTestProjectID, conn, server, "", "")
	require.NoError(t, err, "connect with an expired token")
	require.Equal(t, "access-new", wireConn.BearerToken, "refreshed token")
	require.NotEqual(t, initialVersion.ID, refreshed.Credential.SecretVersionID, "refresh did not store a new version")
	catalog, found, err := fixture.Store.Execution().GetMCPServerCatalog(ctx, refreshed)
	require.NoError(t, err, "load catalog after the token refresh")
	require.True(t, found, "refreshing the access token discarded the cached catalog")
	require.Equal(t, cached.ID, catalog.ID, "refreshing the access token replaced the cached catalog")
	require.True(t, catalog.ToolsFreshAt(time.Now()), "catalog = %+v", catalog)
}

func TestMCPDispatchBoundsSessionRefreshButNotTheRetriedToolCall(t *testing.T) {
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "mcp-refresh-budget", true)
	markIntegrationMCPConnectionReady(t, ctx, fixture)
	call := fixture.recordToolCall(
		t,
		ctx,
		"call_mcp_refresh_budget",
		toolcatalog.MCPRuntimeToolName("docs", "greet"),
		`{"name":"Ada"}`,
		fixture.Now.Add(20*time.Second),
	)

	var retryBudget atomic.Int64
	client := &ownedMCPToolClient{}
	client.callTool = func(ctx context.Context) (*sdkmcp.CallToolResult, error) {
		if client.callToolCount.Load() == 1 {
			return nil, mcp.ErrSessionExpired
		}
		if deadline, ok := ctx.Deadline(); ok {
			retryBudget.Store(int64(time.Until(deadline)))
		}
		return &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "hello Ada"}},
		}, nil
	}
	executor := Executor{Store: fixture.Store, MCP: client}
	scope := NewAsyncExecutionScope(nil)
	result, err := executor.Dispatch(WithAsyncExecutionScope(ctx, scope), fixture.turn(), call)
	if err != nil {
		t.Fatalf("dispatch MCP tool: %v", err)
	}
	if result.Disposition != DispatchDeferred {
		t.Fatalf("MCP dispatch result = %+v, want deferred", result)
	}
	toolCallID := fixture.toolCallID(t, ctx, call.ID)
	settleIntegrationAsyncDispatch(t, scope)
	assertIntegrationToolCallState(t, ctx, fixture, toolCallID, "completed")
	if client.callToolCount.Load() != 2 || client.initializeCount.Load() != 1 {
		t.Fatalf(
			"MCP tool calls = %d, refreshes = %d; want 2 and 1",
			client.callToolCount.Load(),
			client.initializeCount.Load(),
		)
	}
	if budget := time.Duration(client.initializeBudget.Load()); budget <= 0 || budget > 15*time.Second {
		t.Fatalf("session refresh budget = %s, want at most 15s", budget)
	}
	if budget := time.Duration(retryBudget.Load()); budget <= time.Minute {
		t.Fatalf("retried tool call budget = %s, want the tool call's own budget", budget)
	}
}

func TestMCPDispatchDoesNotRefreshAfterOwnershipLoss(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "mcp-lost-before-refresh", true)
	markIntegrationMCPConnectionReady(t, ctx, fixture)
	call := fixture.recordToolCall(t, ctx, "call_mcp_lost_before_refresh",
		toolcatalog.MCPRuntimeToolName("docs", "greet"), `{"name":"Ada"}`, fixture.Now.Add(20*time.Second))

	client := &ownedMCPToolClient{}
	client.callTool = func(context.Context) (*sdkmcp.CallToolResult, error) {
		if err := fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, toolsTestProjectID, fixture.Agent.ID,
			fixture.Lock.ID); err != nil {
			t.Errorf("release runtime lock after first MCP call: %v", err)
			return nil, fmt.Errorf("release runtime lock after first MCP call: %w", err)
		}
		return nil, mcp.ErrSessionExpired
	}
	executor := Executor{Store: fixture.Store, MCP: client}
	scope := NewAsyncExecutionScope(nil)
	result, err := executor.Dispatch(WithAsyncExecutionScope(ctx, scope), fixture.turn(), call)
	require.NoError(t, err, "dispatch MCP tool before ownership loss")
	require.Equal(t, DispatchDeferred, result.Disposition, "MCP dispatch result = %+v, want deferred", result)
	toolCallID := fixture.toolCallID(t, ctx, call.ID)
	settleIntegrationAsyncDispatch(t, scope)
	assertIntegrationToolCallState(t, ctx, fixture, toolCallID, "completed")
	require.Equal(t, int32(1), client.callToolCount.Load(), "MCP tool calls")
	require.Equal(t, int32(0), client.initializeCount.Load(), "MCP refresh attempts")
}

func TestMCPDispatchRefusesConnectionOfAnotherServerConfig(t *testing.T) {
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "mcp-stale-config", true)
	markIntegrationMCPConnectionReady(t, ctx, fixture)
	setIntegrationMCPConnectionConfigHash(t, ctx, fixture, "another-config")
	call := fixture.recordToolCall(t, ctx, "call_mcp_stale_config", toolcatalog.MCPRuntimeToolName("docs", "greet"),
		`{"name":"Ada"}`, fixture.Now.Add(20*time.Second))
	client := &ownedMCPToolClient{callTool: func(context.Context) (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{}, nil
	}}
	executor := Executor{Store: fixture.Store, MCP: client}
	scope := NewAsyncExecutionScope(nil)
	if _, err := executor.Dispatch(WithAsyncExecutionScope(ctx, scope), fixture.turn(), call); err != nil {
		t.Fatalf("dispatch MCP tool: %v", err)
	}
	settleIntegrationAsyncDispatch(t, scope)
	assertIntegrationMCPCallRefusedForConfig(t, ctx, fixture, call.ID, "not ready for the agent's current configuration")
	if client.callToolCount.Load() != 0 || client.initializeCount.Load() != 0 {
		t.Fatalf("MCP calls = %d, initializations = %d, want none", client.callToolCount.Load(),
			client.initializeCount.Load())
	}
}

func TestMCPDispatchRefusesReloadedConnectionOfAnotherServerConfig(t *testing.T) {
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "mcp-stale-reload", true)
	markIntegrationMCPConnectionReady(t, ctx, fixture)
	call := fixture.recordToolCall(t, ctx, "call_mcp_stale_reload", toolcatalog.MCPRuntimeToolName("docs", "greet"),
		`{"name":"Ada"}`, fixture.Now.Add(20*time.Second))
	client := &ownedMCPToolClient{}
	client.callTool = func(context.Context) (*sdkmcp.CallToolResult, error) {
		setIntegrationMCPConnectionConfigHash(t, ctx, fixture, "another-config")
		return nil, mcp.ErrSessionExpired
	}
	executor := Executor{Store: fixture.Store, MCP: client}
	scope := NewAsyncExecutionScope(nil)
	if _, err := executor.Dispatch(WithAsyncExecutionScope(ctx, scope), fixture.turn(), call); err != nil {
		t.Fatalf("dispatch MCP tool: %v", err)
	}
	settleIntegrationAsyncDispatch(t, scope)
	assertIntegrationMCPCallRefusedForConfig(t, ctx, fixture, call.ID, "no longer for this server configuration")
	if client.callToolCount.Load() != 1 || client.initializeCount.Load() != 0 {
		t.Fatalf("MCP calls = %d, initializations = %d, want only the first call", client.callToolCount.Load(),
			client.initializeCount.Load())
	}
	conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, toolsTestProjectID, fixture.Agent.ID, "docs")
	if err != nil || !found {
		t.Fatalf("load MCP connection: found=%t err=%v", found, err)
	}
	if conn.State == executionstore.MCPConnectionStateFailed {
		t.Fatal("a connection of another config was marked failed by a caller with a stale config")
	}
}

func bindIntegrationMCPConnection(
	t *testing.T, conn *executionstore.MCPConnectionRecord, server agentconfig.RuntimeMCPServer,
) {
	t.Helper()
	hash, err := executionstore.MCPServerConfigHash(server)
	if err != nil {
		t.Fatalf("hash MCP server config: %v", err)
	}
	conn.ConfigHash = hash
}

func setIntegrationMCPConnectionConfigHash(
	t *testing.T, ctx context.Context, fixture integrationToolFixture, hash string,
) {
	t.Helper()
	if _, err := fixture.Pool.Exec(ctx,
		`UPDATE agent_mcp_connections SET config_hash = $1 WHERE agent_id = $2 AND server_key = 'docs'`,
		hash, fixture.Agent.ID); err != nil {
		t.Errorf("set MCP connection config hash: %v", err)
	}
}

func assertIntegrationMCPCallRefusedForConfig(
	t *testing.T, ctx context.Context, fixture integrationToolFixture, callID, message string,
) {
	t.Helper()
	toolCallID := fixture.toolCallID(t, ctx, callID)
	assertIntegrationToolCallState(t, ctx, fixture, toolCallID, "completed")
	record, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, toolCallID)
	if err != nil {
		t.Fatalf("load MCP tool call: %v", err)
	}
	if record.Outcome != executionstore.ToolResultOutcomeFailed ||
		!strings.Contains(string(record.ResultContentParts), message) {
		t.Fatalf("MCP tool call = %s %s, want failed with %q", record.Outcome, record.ResultContentParts, message)
	}
}

func TestMCPDispatchRecordsUnknownOutcomeWhenExecutionIsInterrupted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "mcp-interrupted", true)
	markIntegrationMCPConnectionReady(t, ctx, fixture)
	call := fixture.recordToolCall(t, ctx, "call_mcp_interrupted", toolcatalog.MCPRuntimeToolName("docs", "greet"),
		`{"name":"Ada"}`, fixture.Now.Add(20*time.Second))

	started := make(chan struct{})
	client := &ownedMCPToolClient{callTool: func(ctx context.Context) (*sdkmcp.CallToolResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	executor := Executor{Store: fixture.Store, MCP: client}
	executionCtx, cancelExecution := context.WithCancel(ctx)
	scope := NewAsyncExecutionScope(nil)
	result, err := executor.Dispatch(WithAsyncExecutionScope(executionCtx, scope), fixture.turn(), call)
	require.NoError(t, err, "dispatch MCP tool")
	require.Equal(t, DispatchDeferred, result.Disposition, "MCP dispatch result = %+v, want deferred", result)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("MCP HTTP call did not start")
	}
	cancelExecution()

	toolCallID := fixture.toolCallID(t, ctx, call.ID)
	settleIntegrationAsyncDispatch(t, scope)
	assertIntegrationToolCallState(t, ctx, fixture, toolCallID, "completed")
	record, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, toolCallID)
	require.NoError(t, err, "load interrupted MCP tool call")
	if !strings.Contains(string(record.ResultContentParts), "outcome_unknown") ||
		!strings.Contains(string(record.ResultContentParts), executionpolicy.InterruptedToolMessage) {
		t.Fatalf("interrupted MCP result = %s", record.ResultContentParts)
	}
}

func settleIntegrationAsyncDispatch(t *testing.T, scope *AsyncExecutionScope) {
	t.Helper()
	scope.Seal()
	select {
	case <-scope.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("async MCP tool execution did not finish")
	}
}

func assertIntegrationToolCallState(
	t *testing.T,
	ctx context.Context,
	fixture integrationToolFixture,
	toolCallID uuid.UUID,
	want string,
) {
	t.Helper()
	var state string
	require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT state FROM tool_calls WHERE id = $1`, toolCallID).Scan(
		&state,
	), "load MCP tool call state")
	require.Equal(t, want, state, "MCP tool call state")
}

func markIntegrationMCPConnectionReady(
	t *testing.T,
	ctx context.Context,
	fixture integrationToolFixture,
) {
	t.Helper()
	bindIntegrationMCPConnectionToCatalog(t, ctx, fixture, false)
}

// bindIntegrationMCPConnectionToCatalog makes the fixture's connection ready from a cached
// session-based catalog, either with an open session or with the session still deferred.
func bindIntegrationMCPConnectionToCatalog(
	t *testing.T,
	ctx context.Context,
	fixture integrationToolFixture,
	sessionDeferred bool,
) {
	t.Helper()
	conn, found, err := fixture.Store.Execution().GetMCPConnection(ctx, toolsTestProjectID, fixture.Agent.ID, "docs")
	require.NoError(t, err, "load MCP connection")
	require.True(t, found, "load MCP connection")
	owner := uuid.New()
	placeholder, acquired, err := fixture.Store.Execution().AcquireMCPServerCatalogRefreshLease(
		ctx,
		executionstore.AcquireMCPServerCatalogRefreshLeaseInput{
			Identity: executionstore.MCPServerCatalogIdentity{
				OrgID:       toolsTestOrgID,
				EndpointURL: conn.EndpointURL,
			},
			OwnerToken: owner,
			TTL:        time.Minute,
		},
	)
	require.NoError(t, err, "acquire catalog lease")
	require.True(t, acquired, "acquire catalog lease")
	catalog, err := fixture.Store.Execution().MarkMCPServerCatalogFetched(
		ctx,
		executionstore.MarkMCPServerCatalogFetchedInput{
			OrgID:              toolsTestOrgID,
			ID:                 placeholder.ID,
			OwnerToken:         owner,
			ProtocolVersion:    mcp.LegacyProtocolVersion,
			ServerCapabilities: json.RawMessage(`{"tools":{}}`),
			ServerInfo:         json.RawMessage(`{"name":"fixture"}`),
			ToolsSnapshot:      json.RawMessage(`[{"name":"greet"}]`),
			ToolsFreshFor:      time.Minute,
		},
	)
	require.NoError(t, err, "seed catalog")
	sessionID := "active-session"
	if sessionDeferred {
		sessionID = ""
	}
	_, err = fixture.Store.Execution().MarkMCPConnectionReady(ctx, executionstore.MarkMCPConnectionReadyInput{
		ProjectID:          toolsTestProjectID,
		AgentID:            fixture.Agent.ID,
		ID:                 conn.ID,
		GenerationObserved: conn.Generation,
		MCPSessionID:       sessionID,
		SessionDeferred:    sessionDeferred,
		ProtocolVersion:    mcp.LegacyProtocolVersion,
		CatalogID:          catalog.ID,
	})
	require.NoError(t, err, "mark MCP connection ready")
}
