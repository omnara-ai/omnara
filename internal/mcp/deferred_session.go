package mcp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

const (
	sessionOpenLeaseTTL = operationTimeout + catalogRefreshOwnerHeadroom
	sessionOpenWait     = 25 * time.Millisecond
	maxSessionOpenWait  = 250 * time.Millisecond
)

// openDeferredSession opens the MCP session of a connection that became ready from the shared
// catalog without one, and returns the connection with its session. Callers that arrive
// together open one session between them: one holds the lease and opens it, the others wait
// and use the session it records.
func (m Manager) openDeferredSession(
	ctx context.Context,
	orgID, projectID, agentID uuid.UUID,
	conn executionstore.MCPConnectionRecord,
	server agentconfig.RuntimeMCPServer,
) (executionstore.MCPConnectionRecord, error) {
	for attempt := 0; ; attempt++ {
		if opened, done, err := sessionOpenedElsewhere(conn); done {
			return opened, err
		}
		owner := uuid.New()
		leased, acquired, err := m.Execution.AcquireMCPConnectionSessionOpenLease(
			ctx,
			executionstore.AcquireMCPConnectionSessionOpenLeaseInput{
				ProjectID:          projectID,
				AgentID:            agentID,
				ID:                 conn.ID,
				GenerationObserved: conn.Generation,
				OwnerToken:         owner,
				TTL:                sessionOpenLeaseTTL,
			},
		)
		if err != nil {
			return executionstore.MCPConnectionRecord{}, err
		}
		if acquired {
			return m.openSessionAsLeaseOwner(ctx, orgID, projectID, agentID, leased, server, owner)
		}
		// The caller's record may simply be out of date: a session opened earlier in the turn
		// is used at once, and only a session another caller is still opening is waited for.
		if attempt > 0 {
			wait := min(sessionOpenWait*time.Duration(attempt), maxSessionOpenWait)
			if err := sleepBackoff(ctx, wait); err != nil {
				return executionstore.MCPConnectionRecord{}, leaseWaitFailure(
					err,
					fmt.Sprintf("the mcp session of %q to open", conn.ServerKey),
				)
			}
		}
		current, found, err := m.Execution.GetMCPConnectionByID(ctx, projectID, agentID, conn.ID)
		if err != nil {
			return executionstore.MCPConnectionRecord{}, err
		}
		if !found {
			return executionstore.MCPConnectionRecord{}, fmt.Errorf("mcp server %q is not ready", conn.ServerKey)
		}
		conn = current
	}
}

// sessionOpenedElsewhere reports whether a connection no longer has a deferred session for
// this caller to open: another caller opened it, or failed to and recorded why, or the
// connection is being set up again.
func sessionOpenedElsewhere(
	conn executionstore.MCPConnectionRecord,
) (executionstore.MCPConnectionRecord, bool, error) {
	switch {
	case conn.State == executionstore.MCPConnectionStateFailed:
		message := conn.InitializeError
		if message == "" {
			message = fmt.Sprintf("mcp server %q failed to connect", conn.ServerKey)
		}
		cause := errors.New(message)
		return executionstore.MCPConnectionRecord{}, true, &InitializationError{Cause: cause, Recorded: true, Err: cause}
	case conn.State != executionstore.MCPConnectionStateReady:
		return executionstore.MCPConnectionRecord{}, true, fmt.Errorf("mcp server %q is not ready", conn.ServerKey)
	case !conn.SessionDeferred:
		return conn, true, nil
	default:
		return executionstore.MCPConnectionRecord{}, false, nil
	}
}

func (m Manager) openSessionAsLeaseOwner(
	ctx context.Context,
	orgID, projectID, agentID uuid.UUID,
	conn executionstore.MCPConnectionRecord,
	server agentconfig.RuntimeMCPServer,
	owner uuid.UUID,
) (executionstore.MCPConnectionRecord, error) {
	leaseHeld := true
	defer func() {
		if leaseHeld {
			_ = m.Execution.ReleaseMCPConnectionSessionOpenLease(
				context.WithoutCancel(ctx), projectID, agentID, conn.ID, owner,
			)
		}
	}()
	session, cause := retryConnectionAttempt(ctx, m, conn.EndpointURL, func() (Conn, error) {
		wireConn, _, err := m.Connection(ctx, orgID, projectID, conn, server, "", "")
		if err != nil {
			return Conn{}, err
		}
		session, _, err := m.openLegacySession(ctx, wireConn)
		if err != nil {
			return Conn{}, fmt.Errorf("mcp server %q: %w", conn.ServerKey, err)
		}
		return session, nil
	})
	if cause != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return executionstore.MCPConnectionRecord{}, cause
		}
		_, err := m.markConnectionFailed(ctx, projectID, agentID, conn, cause, false)
		return executionstore.MCPConnectionRecord{}, err
	}
	established, err := m.Execution.EstablishMCPConnectionSession(ctx, executionstore.EstablishMCPConnectionSessionInput{
		ProjectID:          projectID,
		AgentID:            agentID,
		ID:                 conn.ID,
		GenerationObserved: conn.Generation,
		OwnerToken:         owner,
		MCPSessionID:       session.MCPSessionID,
		ProtocolVersion:    session.ProtocolVersion,
	})
	if errors.Is(err, storeerr.ErrStateTransitionConflict) {
		current, _, err := m.Execution.GetMCPConnectionByID(ctx, projectID, agentID, conn.ID)
		if err != nil {
			return executionstore.MCPConnectionRecord{}, err
		}
		if opened, done, err := sessionOpenedElsewhere(current); done {
			return opened, err
		}
		return executionstore.MCPConnectionRecord{}, fmt.Errorf("mcp server %q is not ready", conn.ServerKey)
	}
	if err != nil {
		return executionstore.MCPConnectionRecord{}, fmt.Errorf("record mcp session of %q: %w", conn.ServerKey, err)
	}
	leaseHeld = false
	return established, nil
}
