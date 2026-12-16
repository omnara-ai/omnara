package kernel

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/mcp"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

const (
	mcpInitResultFailed    = "failed"
	mcpInitResultSucceeded = "succeeded"
)

func (e AgentExecutor) ensureMCPConnections(
	ctx context.Context,
	orgID uuid.UUID,
	input ModelWorkExecution,
	contract agentconfig.RuntimeContract,
	trigger mcp.ConnectionTrigger,
) error {
	if len(contract.MCPServers) == 0 {
		connections, err := e.Store.Execution().ListAgentMCPConnections(ctx, input.ProjectID, input.AgentID)
		if err != nil {
			return err
		}
		if len(connections) == 0 {
			return nil
		}
	}
	connections, err := e.Store.Execution().ReconcileAgentMCPConnections(
		ctx,
		input.ProjectID,
		input.AgentID,
		contract.MCPServers,
	)
	if err != nil {
		return err
	}
	if len(connections) == 0 {
		return nil
	}
	if e.MCP == nil {
		return errors.New("kernel mcp client is required to initialize mcp connections")
	}
	servers := make(map[string]agentconfig.RuntimeMCPServer, len(contract.MCPServers))
	for _, server := range contract.MCPServers {
		servers[server.ServerKey] = server
	}
	manager := mcp.Manager{
		Execution:            e.Store.Execution(),
		Secrets:              e.Store.Secrets(),
		Client:               e.MCP,
		DeferLegacySessions:  e.DeferMCPSessions,
		Backoff:              e.MCPInitializationBackoff,
		SigV4CredentialCache: e.SigV4CredentialCache,
		OAuthHTTPClient:      e.MCPAuthHTTPClient,
	}
	readOnly := true
	for _, conn := range connections {
		readOnly = readOnly && mcpConnectionEnsureIsReadOnly(conn, trigger)
	}
	errs := make(chan error, len(connections))
	var wg sync.WaitGroup
	for index, conn := range connections {
		wg.Add(1)
		go func() {
			var resultErr error
			defer wg.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					resultErr = errors.Join(
						resultErr,
						fmt.Errorf(
							"initialize MCP connection %q panicked: %v",
							conn.ServerKey,
							recovered,
						),
					)
				}
				if resultErr != nil {
					errs <- resultErr
				}
			}()
			server, ok := servers[conn.ServerKey]
			if !ok {
				resultErr = errors.New("mcp connection has no matching runtime server config")
				return
			}
			result, err := manager.EnsureConnection(
				ctx,
				orgID,
				input.ProjectID,
				input.AgentID,
				conn,
				server,
				trigger,
			)
			if !result.Changed {
				if err != nil && !mcp.InitializationRecorded(err) {
					resultErr = err
				}
				return
			}
			cause := mcp.InitializationCause(err)
			if err != nil {
				hadTools := conn.State == executionstore.MCPConnectionStateReady || conn.UsesCatalog()
				if !mcp.InitializationRecorded(err) || hadTools {
					resultErr = err
				}
				logConn := result.Conn
				if logConn.ID == uuid.Nil {
					logConn = conn
				}
				logent.MCPInitialization(ctx, index, logConn, mcpInitResultFailed, cause)
				return
			}
			logent.MCPInitialization(ctx, index, result.Conn, mcpInitResultSucceeded, nil)
		}()
	}
	wg.Wait()
	close(errs)
	var joined error
	for err := range errs {
		joined = errors.Join(joined, err)
	}
	if joined == nil && readOnly && e.step != nil && e.step.store != nil {
		// Reconciliation returned the stored connection for every contract
		// server and initialization left them untouched, so model context can
		// use them instead of listing the connections again.
		e.step.store.seedMCPConnections(connections)
	}
	return joined
}
