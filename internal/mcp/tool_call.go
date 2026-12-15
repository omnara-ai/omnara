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
	OrgID      uuid.UUID
	ProjectID  uuid.UUID
	AgentID    uuid.UUID
	Conn       executionstore.MCPConnectionRecord
	Server     agentconfig.RuntimeMCPServer
	Name       string
	Arguments  json.RawMessage
	BeforeSend func(context.Context) error
	OnSend     func()
}

func (m Manager) CallTool(ctx context.Context, input ToolCallInput) (*sdkmcp.CallToolResult, error) {
	for retry := false; ; retry = true {
		deferred := input.Conn.SessionDeferred
		if deferred {
			opened, err := m.openDeferredSession(ctx, input, false)
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) && !InitializationRecorded(err) {
					return nil, &InitializationError{Cause: err, Err: err}
				}
				return nil, err
			}
			input.Conn = opened.Conn
		}
		if input.Conn.State != executionstore.MCPConnectionStateReady || input.Conn.SessionDeferred {
			return nil, fmt.Errorf("mcp server %q is not ready", input.Conn.ServerKey)
		}
		result, err := m.callTool(ctx, input, deferred || retry)
		var rpcErr *RPCError
		switch {
		case errors.Is(err, ErrSessionExpired):
			if err := input.checkAuthority(ctx); err != nil {
				return nil, err
			}
			if retry {
				if _, _, expireErr := m.Execution.MarkMCPConnectionExpired(
					ctx, input.ProjectID, input.AgentID, input.Conn.ID, input.Conn.Generation,
				); expireErr != nil {
					return nil, expireErr
				}
				return nil, &InitializationError{Cause: err, Recorded: true, Err: err}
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
		case !retry && errors.As(err, &rpcErr) && rpcErr.Code == CodeHeaderMismatch:
			refreshed, refreshErr := m.refreshCatalogNow(
				ctx, input.OrgID, input.ProjectID, input.AgentID, input.Conn, input.Server,
			)
			if refreshErr != nil || !refreshed.Ready {
				return nil, err
			}
			input.Conn = refreshed.Conn
		default:
			return result, err
		}
	}
}

func (m Manager) callTool(
	ctx context.Context, input ToolCallInput, refreshed bool,
) (*sdkmcp.CallToolResult, error) {
	conn := input.Conn
	call := ToolCall{Name: input.Name, Arguments: input.Arguments}
	requestID := NextStatelessRequestID()
	sessionID := ""
	stateless := IsStatelessProtocolVersion(conn.ProtocolVersion)
	if stateless || refreshed {
		headers, err := catalogToolHeaders(conn, input.Name)
		if err != nil {
			return nil, err
		}
		if stateless {
			call.Headers = headers
		}
	}
	if !stateless {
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

func (m Manager) openDeferredSession(
	ctx context.Context, input ToolCallInput, canDefer bool,
) (ConnectionResult, error) {
	if err := input.checkAuthority(ctx); err != nil {
		return ConnectionResult{}, err
	}
	for {
		conn, claimed, err := m.waitForDeferredSession(ctx, input)
		if err != nil {
			return ConnectionResult{}, err
		}
		if !claimed {
			if conn.State == executionstore.MCPConnectionStateFailed {
				cause := &recordedInitializationError{message: conn.InitializeError, retryable: conn.InitRetryable}
				return ConnectionResult{Conn: conn}, &InitializationError{Cause: cause, Recorded: true, Err: cause}
			}
			if conn.State != executionstore.MCPConnectionStateReady {
				return ConnectionResult{}, fmt.Errorf("mcp server %q is not ready", conn.ServerKey)
			}
			return ConnectionResult{Conn: conn, Ready: true}, nil
		}
		var result ConnectionResult
		authorityErr := input.checkAuthority(ctx)
		if authorityErr == nil {
			openCtx, stop := context.WithTimeout(ctx, operationTimeout)
			result, err = m.initializeOrMarkFailed(
				openCtx, input.OrgID, input.ProjectID, input.AgentID, conn, input.Server, canDefer,
			)
			stop()
			if err == nil || InitializationRecorded(err) {
				result.Changed = true
				return result, err
			}
		}
		cleanup, done := failureRecordContext(ctx)
		releaseErr := m.Execution.ReleaseDeferredMCPSession(cleanup, input.ProjectID, input.AgentID, conn)
		done()
		if authorityErr != nil || releaseErr != nil || !errors.Is(err, storeerr.ErrStateTransitionConflict) {
			return ConnectionResult{}, errors.Join(authorityErr, err, releaseErr)
		}
		input.Conn = conn
	}
}

func (m Manager) waitForDeferredSession(
	ctx context.Context, input ToolCallInput,
) (executionstore.MCPConnectionRecord, bool, error) {
	const leaseTTL = operationTimeout + catalogRefreshOwnerHeadroom
	waitCtx, cancel := context.WithTimeout(ctx, 2*leaseTTL)
	defer cancel()
	conn := input.Conn
	for delay := 25 * time.Millisecond; ; delay = min(2*delay, 250*time.Millisecond) {
		current, claimed, err := m.Execution.ClaimDeferredMCPSession(waitCtx, input.ProjectID, input.AgentID, conn, leaseTTL)
		if err != nil || claimed || !current.SessionDeferred {
			return current, claimed, err
		}
		conn = current
		if err := sleepBackoff(waitCtx, delay); err != nil {
			return conn, false, leaseWaitFailure(err, "the mcp session to open")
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
	return nil, fmt.Errorf("mcp tool %q is no longer available on server %q", remoteName, conn.ServerKey)
}
