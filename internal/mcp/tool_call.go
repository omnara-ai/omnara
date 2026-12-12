package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type ToolCallInput struct {
	OrgID     uuid.UUID
	ProjectID uuid.UUID
	AgentID   uuid.UUID
	Conn      executionstore.MCPConnectionRecord
	Server    agentconfig.RuntimeMCPServer
	Name      string
	Arguments json.RawMessage
	// BeforeSend checks authority for session setup as well as tools/call.
	BeforeSend func(context.Context) error
	// OnSend marks the actual tools/call attempt, after any session setup.
	OnSend func()
}

func (m Manager) CallTool(ctx context.Context, input ToolCallInput) (*sdkmcp.CallToolResult, error) {
	if input.Conn.State != executionstore.MCPConnectionStateReady {
		return nil, fmt.Errorf("mcp server %q is not ready", input.Conn.ServerKey)
	}
	result, err := m.callTool(ctx, &input)
	var rpcErr *RPCError
	switch {
	case errors.Is(err, ErrSessionExpired):
		if err := input.checkAuthority(ctx); err != nil {
			return nil, err
		}
		refreshCtx, cancel := context.WithTimeout(ctx, operationTimeout)
		refresh, refreshErr := m.refreshExpired(
			refreshCtx, input.OrgID, input.ProjectID, input.AgentID, input.Conn, input.Server,
		)
		cancel()
		if refreshErr != nil {
			return nil, refreshErr
		}
		input.Conn = refresh.Conn
		result, err = m.callTool(ctx, &input)
		if !errors.Is(err, ErrSessionExpired) {
			return result, err
		}
		if _, _, expireErr := m.Execution.MarkMCPConnectionExpired(
			ctx,
			input.ProjectID,
			input.AgentID,
			input.Conn.ID,
			input.Conn.Generation,
		); expireErr != nil {
			return nil, expireErr
		}
		return nil, &InitializationError{Cause: err, Recorded: true, Err: err}
	case errors.As(err, &rpcErr) && rpcErr.Code == CodeHeaderMismatch:
		refreshed, refreshErr := m.refreshCatalogNow(
			ctx, input.OrgID, input.ProjectID, input.AgentID, input.Conn, input.Server,
		)
		if refreshErr != nil || !refreshed.Ready {
			return nil, err
		}
		input.Conn = refreshed.Conn
		return m.callTool(ctx, &input)
	default:
		return result, err
	}
}

func (m Manager) callTool(ctx context.Context, input *ToolCallInput) (*sdkmcp.CallToolResult, error) {
	// A retry can also pick up a deferred connection from a concurrent refresh.
	if input.Conn.SessionDeferred {
		opened, err := m.openDeferredSession(ctx, *input)
		if err != nil {
			return nil, err
		}
		input.Conn = opened
	}
	conn := input.Conn
	call := ToolCall{Name: input.Name, Arguments: input.Arguments}
	requestID := NextStatelessRequestID()
	sessionID := ""
	if IsStatelessProtocolVersion(conn.ProtocolVersion) {
		headers, err := catalogToolHeaders(conn, input.Name)
		if err != nil {
			return nil, err
		}
		call.Headers = headers
	} else {
		seq, err := m.Execution.NextMCPRequestSequence(ctx, input.ProjectID, input.AgentID, conn.ID)
		if err != nil {
			return nil, err
		}
		requestID = seq
		sessionID = conn.MCPSessionID
	}
	wireConn, _, err := m.Connection(
		ctx, input.OrgID, input.ProjectID, conn, input.Server, sessionID, conn.ProtocolVersion,
	)
	if err != nil {
		return nil, err
	}
	if err := input.checkAuthority(ctx); err != nil {
		return nil, err
	}
	if input.OnSend != nil {
		input.OnSend()
	}
	return m.Client.CallTool(ctx, wireConn, requestID, call)
}

// Wait long enough to take over an abandoned lease. The winner gets its own
// initialization budget, leaving the tool call on its original deadline.
func (m Manager) openDeferredSession(
	ctx context.Context, input ToolCallInput,
) (executionstore.MCPConnectionRecord, error) {
	conn := input.Conn
	if err := input.checkAuthority(ctx); err != nil {
		return conn, err
	}
	const leaseTTL = operationTimeout + catalogRefreshOwnerHeadroom
	waitCtx, cancel := context.WithTimeout(ctx, leaseTTL+time.Second)
	defer cancel()
	for delay := 25 * time.Millisecond; ; delay = min(2*delay, 250*time.Millisecond) {
		current, claimed, err := m.Execution.ClaimDeferredMCPSession(waitCtx, input.ProjectID, input.AgentID, conn, leaseTTL)
		if err != nil {
			return conn, err
		}
		conn = current
		switch {
		case claimed:
			openCtx, stop := context.WithTimeout(ctx, operationTimeout)
			result, err := m.initializeOrMarkFailed(
				openCtx, input.OrgID, input.ProjectID, input.AgentID, conn, input.Server, false,
			)
			stop()
			if err != nil && !InitializationRecorded(err) {
				cleanup, done := failureRecordContext(ctx)
				_ = m.Execution.ReleaseDeferredMCPSession(cleanup, input.ProjectID, input.AgentID, conn)
				done()
				// Another generation won. Read its session before sending the tool.
				if errors.Is(err, storeerr.ErrStateTransitionConflict) {
					continue
				}
			}
			return result.Conn, err
		case conn.State == executionstore.MCPConnectionStateFailed:
			cause := errors.New(conn.InitializeError)
			return conn, &InitializationError{Cause: cause, Recorded: true, Err: cause}
		case conn.State != executionstore.MCPConnectionStateReady:
			return conn, fmt.Errorf("mcp server %q is not ready", conn.ServerKey)
		case !conn.SessionDeferred:
			return conn, nil
		}
		if err := sleepBackoff(waitCtx, delay); err != nil {
			return conn, leaseWaitFailure(err, "the mcp session to open")
		}
	}
}

func (input ToolCallInput) checkAuthority(ctx context.Context) error {
	if input.BeforeSend == nil {
		return nil
	}
	return input.BeforeSend(ctx)
}

func catalogToolHeaders(conn executionstore.MCPConnectionRecord, remoteName string) ([]ToolHeader, error) {
	tools, err := decodeToolsSnapshot(conn.ToolsSnapshot)
	if err != nil {
		return nil, fmt.Errorf("decode mcp tools snapshot for %q: %w", conn.ServerKey, err)
	}
	for _, tool := range tools {
		if tool != nil && tool.Name == remoteName {
			return ToolHeaders(tool)
		}
	}
	return nil, nil
}
