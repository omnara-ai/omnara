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
	step *modelStepScope,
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
	updated := make([]executionstore.MCPConnectionRecord, len(connections))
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
			updated[index] = result.Conn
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
	if joined == nil && step != nil && step.store != nil {
		// Seed model context from EnsureConnection's returned records only when
		// every server produced a determinate stored connection (a lost
		// initialization claim leaves Conn.ID empty).
		determinate := true
		for _, conn := range updated {
			if conn.ID == uuid.Nil {
				determinate = false
				break
			}
		}
		if determinate {
			step.store.seedMCPConnections(updated)
		}
	}
	return joined
}
