package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/mcp"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

const maxMCPToolResultMediaBytes int64 = 10 * 1024 * 1024

func runMCPToolAsync(
	ctx context.Context,
	call asyncToolContext,
) (asyncPhaseResult, error) {
	content, err := call.Executor.dispatchMCPTool(
		ctx,
		call.Turn,
		call.ToolCallID,
		call.Call,
	)
	if err != nil {
		return failAsynchronously(content, err), nil
	}
	return completeAsynchronously(content), nil
}

func (e Executor) dispatchMCPTool(
	ctx context.Context,
	turn Turn,
	toolCallID uuid.UUID,
	call model.ToolCall,
) (toolResultContent, error) {
	serverKey, remoteName, ok := toolcatalog.SplitMCPRuntimeToolName(call.Name)
	if !ok {
		return toolResultContent{}, fmt.Errorf("invalid mcp tool name \"%s\"", call.Name)
	}
	conn, found, err := e.mcpConnectionForTurn(ctx, turn, serverKey)
	if err != nil {
		return toolResultContent{}, err
	}
	if !found || conn.State != executionstore.MCPConnectionStateReady {
		return toolResultContent{}, fmt.Errorf("mcp server \"%s\" is not ready", serverKey)
	}
	if e.MCP == nil {
		return toolResultContent{}, fmt.Errorf("mcp client is required to call mcp tool \"%s\"", call.Name)
	}
	server, err := e.runtimeMCPServerForTool(ctx, turn, serverKey)
	if err != nil {
		return toolResultContent{}, err
	}
	if err := mcpConnectionServes(conn, server); err != nil {
		if !turn.programCall() {
			return toolResultContent{}, err
		}
		conn, err = e.reconcileMCPConnection(ctx, turn, serverKey, server)
		if err != nil {
			return toolResultContent{}, err
		}
	}
	manager := e.mcpManager()
	result, err := manager.CallTool(ctx, mcp.ToolCallInput{
		OrgID:     turn.OrgID,
		ProjectID: turn.ProjectID,
		AgentID:   turn.AgentID,
		Conn:      conn,
		Server:    server,
		Name:      remoteName,
		Arguments: call.Input,
		BeforeSend: func(ctx context.Context) error {
			return turn.toolAuthority().ensureActive(ctx, e, turn)
		},
		OnSend: turn.markStarted,
	})
	if cause := mcp.InitializationCause(err); cause != nil && (mcp.InitializationRecorded(err) || mcp.IsTimeout(cause)) {
		failed, resultErr := mcpConnectionFailedToolResult(serverKey, remoteName, cause)
		if resultErr != nil {
			return toolResultContent{}, resultErr
		}
		return failed, cause
	}
	var lost *mcp.ResponseLostError
	if errors.As(err, &lost) {
		unknown, resultErr := mcpResponseLostToolResult(serverKey, remoteName, lost)
		if resultErr != nil {
			return toolResultContent{}, resultErr
		}
		unknown.outcomeUnknown = true
		return unknown, err
	}
	if err != nil {
		return toolResultContent{}, err
	}
	return e.mcpToolResultContent(ctx, turn, toolCallID, serverKey, remoteName, result)
}

// mcpConnectionForTurn returns the connection a program call's tool was resolved from, or
// reads it when the turn carries none.
func (e Executor) mcpConnectionForTurn(
	ctx context.Context,
	turn Turn,
	serverKey string,
) (executionstore.MCPConnectionRecord, bool, error) {
	if turn.mcpConn != nil && turn.mcpConn.ServerKey == serverKey {
		return *turn.mcpConn, true, nil
	}
	return e.Store.Execution().GetMCPConnection(ctx, turn.ProjectID, turn.AgentID, serverKey)
}

func (e Executor) runtimeMCPServerForTool(
	ctx context.Context,
	turn Turn,
	serverKey string,
) (agentconfig.RuntimeMCPServer, error) {
	contract, err := e.runtimeContractForTurn(ctx, turn)
	if err != nil {
		return agentconfig.RuntimeMCPServer{}, err
	}
	for _, server := range contract.MCPServers {
		if server.ServerKey == serverKey {
			return server, nil
		}
	}
	return agentconfig.RuntimeMCPServer{}, fmt.Errorf(
		"mcp server \"%s\" is not declared in model context config",
		serverKey,
	)
}

func mcpConnectionServes(conn executionstore.MCPConnectionRecord, server agentconfig.RuntimeMCPServer) error {
	hash, err := executionstore.MCPServerConfigHash(server)
	if err != nil {
		return err
	}
	if conn.ConfigHash != hash {
		return fmt.Errorf("mcp server \"%s\" is not ready for the agent's current configuration", server.ServerKey)
	}
	return nil
}

const programMCPRetryCooldown = 30 * time.Second

// ProgramMCPServerFailure says why one of an agent's MCP servers cannot serve calls from
// commands yet.
type ProgramMCPServerFailure struct {
	// Retryable reports that the server may become ready without a configuration change.
	Retryable bool
	// CoolingDown reports that the server failed recently, so it is not retried until
	// programMCPRetryCooldown has passed.
	CoolingDown bool
	// Diagnostic is safe to show to the command: the failure recorded on the connection, or a
	// generic note when the failure was Omnara's own.
	Diagnostic string
}

// ProgramMCPReadiness lists the prepared MCP servers that are not ready, by server key.
type ProgramMCPReadiness struct {
	Unready map[string]ProgramMCPServerFailure
}

func (r *ProgramMCPReadiness) fail(serverKey string, failure ProgramMCPServerFailure) {
	if r.Unready == nil {
		r.Unready = map[string]ProgramMCPServerFailure{}
	}
	r.Unready[serverKey] = failure
}

const programMCPStartingDiagnostic = "the server is still connecting"

func (e Executor) mcpManager() mcp.Manager {
	return mcp.Manager{
		Execution:            e.Store.Execution(),
		Secrets:              e.Store.Secrets(),
		Client:               e.MCP,
		Backoff:              e.MCPInitializationBackoff,
		SigV4CredentialCache: e.SigV4CredentialCache,
		OAuthHTTPClient:      e.MCPAuthHTTPClient,
	}
}

// PrepareProgramMCPConnections connects the agent's MCP servers so commands can call their
// tools without waiting for a model turn. With a server key it prepares only that server.
// Servers that cannot connect are reported in the readiness, each with whether retrying may
// help; the error reports Omnara's own failures, which must not be shown to the command.
func (e Executor) PrepareProgramMCPConnections(
	ctx context.Context, orgID, projectID, agentID, agentConfigID uuid.UUID, serverKey string,
) (ProgramMCPReadiness, error) {
	var readiness ProgramMCPReadiness
	contract, err := agentConfigContract(ctx, e.Store, projectID, agentConfigID)
	if err != nil {
		return readiness, err
	}
	servers := make(map[string]agentconfig.RuntimeMCPServer, len(contract.MCPServers))
	for _, server := range contract.MCPServers {
		if serverKey == "" || server.ServerKey == serverKey {
			servers[server.ServerKey] = server
		}
	}
	if len(servers) == 0 {
		return readiness, nil
	}
	connections, err := e.Store.Execution().ListAgentMCPConnections(ctx, projectID, agentID)
	if err != nil {
		return readiness, err
	}
	readyForRequest := func(conn executionstore.MCPConnectionRecord) bool {
		return conn.State == executionstore.MCPConnectionStateReady && (serverKey == "" || !conn.SessionDeferred)
	}
	ready := 0
	for _, conn := range connections {
		server, wanted := servers[conn.ServerKey]
		if wanted && readyForRequest(conn) && mcpConnectionServes(conn, server) == nil {
			ready++
		}
	}
	if ready == len(servers) {
		return readiness, nil
	}
	if e.MCP == nil {
		return readiness, errors.New("mcp client is required to prepare mcp connections")
	}
	connections, err = e.Store.Execution().ReconcileAgentMCPConnections(ctx, projectID, agentID, contract.MCPServers)
	if err != nil {
		return readiness, err
	}
	manager := e.mcpManager()
	type outcome struct {
		serverKey string
		failure   ProgramMCPServerFailure
		unready   bool
		err       error
	}
	outcomes := make(chan outcome, len(connections))
	var wg sync.WaitGroup
	for _, conn := range connections {
		server, wanted := servers[conn.ServerKey]
		if !wanted || readyForRequest(conn) {
			continue
		}
		if conn.State == executionstore.MCPConnectionStateFailed &&
			time.Since(conn.UpdatedAt) < programMCPRetryCooldown {
			outcomes <- outcome{serverKey: conn.ServerKey, unready: true, failure: coolingMCPFailure(conn)}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			failure, unready, err := e.prepareProgramMCPConnection(ctx, manager, orgID, projectID, agentID, conn, server)
			outcomes <- outcome{serverKey: conn.ServerKey, failure: failure, unready: unready, err: err}
		}()
	}
	wg.Wait()
	close(outcomes)
	var errs []error
	for result := range outcomes {
		if result.unready {
			readiness.fail(result.serverKey, result.failure)
		}
		if result.err != nil {
			errs = append(errs, fmt.Errorf("prepare mcp server %q: %w", result.serverKey, result.err))
		}
	}
	return readiness, errors.Join(errs...)
}

// prepareProgramMCPConnection connects one server. When it is not ready it returns why, and
// separately any failure of Omnara's own while connecting it.
func (e Executor) prepareProgramMCPConnection(
	ctx context.Context, manager mcp.Manager, orgID, projectID, agentID uuid.UUID,
	conn executionstore.MCPConnectionRecord, server agentconfig.RuntimeMCPServer,
) (ProgramMCPServerFailure, bool, error) {
	starting := ProgramMCPServerFailure{Retryable: true, Diagnostic: programMCPStartingDiagnostic}
	result, err := manager.EnsureConnection(ctx, orgID, projectID, agentID, conn, server, mcp.TriggerSessionOpen)
	if err == nil && result.Ready && !result.Conn.SessionDeferred {
		return ProgramMCPServerFailure{}, false, nil
	}
	if message, retryable, recorded := mcp.RecordedInitializationFailure(err); recorded {
		return ProgramMCPServerFailure{Retryable: retryable, Diagnostic: message}, true, nil
	}
	if err != nil {
		return starting, true, err
	}
	current, found, err := e.Store.Execution().GetMCPConnection(ctx, projectID, agentID, conn.ServerKey)
	switch {
	case err != nil:
		return starting, true, err
	case found && current.State == executionstore.MCPConnectionStateReady && !current.SessionDeferred:
		return ProgramMCPServerFailure{}, false, nil
	case found && current.State == executionstore.MCPConnectionStateFailed:
		// Another caller's setup just failed; its cooldown applies to this one too.
		return coolingMCPFailure(current), true, nil
	}
	return starting, true, nil
}

func coolingMCPFailure(conn executionstore.MCPConnectionRecord) ProgramMCPServerFailure {
	failure := ProgramMCPServerFailure{Retryable: conn.InitRetryable, CoolingDown: true, Diagnostic: conn.InitializeError}
	if failure.Diagnostic == "" {
		failure.Diagnostic = "the server failed to connect"
		failure.Retryable = true
	}
	return failure
}

func (e Executor) reconcileMCPConnection(
	ctx context.Context,
	turn Turn,
	serverKey string,
	server agentconfig.RuntimeMCPServer,
) (executionstore.MCPConnectionRecord, error) {
	contract, err := e.runtimeContractForTurn(ctx, turn)
	if err != nil {
		return executionstore.MCPConnectionRecord{}, err
	}
	connections, err := e.Store.Execution().ReconcileAgentMCPConnections(
		ctx, turn.ProjectID, turn.AgentID, contract.MCPServers)
	if err != nil {
		return executionstore.MCPConnectionRecord{}, err
	}
	var conn executionstore.MCPConnectionRecord
	for _, c := range connections {
		if c.ServerKey == serverKey {
			conn = c
			break
		}
	}
	if conn.ServerKey == "" {
		return executionstore.MCPConnectionRecord{}, fmt.Errorf(
			"mcp server %q connection not available after reconciliation", serverKey)
	}
	if conn.State == executionstore.MCPConnectionStateReady {
		return conn, mcpConnectionServes(conn, server)
	}
	manager := e.mcpManager()
	result, err := manager.EnsureConnection(
		ctx, turn.OrgID, turn.ProjectID, turn.AgentID, conn, server, mcp.TriggerSessionOpen)
	if err != nil {
		return executionstore.MCPConnectionRecord{}, fmt.Errorf(
			"reconcile mcp connection %q: %w", serverKey, err)
	}
	if !result.Ready {
		return executionstore.MCPConnectionRecord{}, fmt.Errorf(
			"mcp server %q is not ready after reconciliation", serverKey)
	}
	return result.Conn, nil
}

func mcpResponseLostToolResult(
	serverKey, remoteName string,
	lost *mcp.ResponseLostError,
) (toolResultContent, error) {
	result := map[string]any{
		"error_code": "outcome_unknown",
		"message": fmt.Sprintf("MCP tool \"%s\" on server \"%s\" was sent the call, but no usable response "+
			"came back. The call may or may not have taken effect, so check before running it again.",
			remoteName, serverKey),
		"error":          lost.Error(),
		"mcp_server_key": serverKey,
		"mcp_tool_name":  remoteName,
	}
	if status, ok := mcp.HTTPStatus(lost); ok {
		result["http_status"] = status
	}
	return structuredToolResultContent(result)
}

func mcpConnectionFailedToolResult(
	serverKey, remoteName string,
	cause error,
) (toolResultContent, error) {
	message := fmt.Sprintf(
		"MCP connection \"%s\" failed while refreshing before tool \"%s\".",
		serverKey,
		remoteName,
	)
	diagnostic, retryable := mcp.InitializationDiagnostic(cause)
	if diagnostic != "" {
		message += " " + diagnostic
	}
	return structuredToolResultContent(map[string]any{
		"error_code":     "mcp_connection_failed",
		"error":          message,
		"mcp_server_key": serverKey,
		"mcp_tool_name":  remoteName,
		"retryable":      retryable,
	})
}

func (e Executor) mcpToolResultContent(
	ctx context.Context,
	turn Turn,
	toolCallID uuid.UUID,
	serverKey, remoteName string,
	result *sdkmcp.CallToolResult,
) (toolResultContent, error) {
	if result == nil {
		return toolResultContent{}, errors.New("MCP tool returned no result")
	}
	var structured json.RawMessage
	if result.StructuredContent != nil {
		raw, err := json.Marshal(result.StructuredContent)
		if err != nil {
			return toolResultContent{}, fmt.Errorf("marshal MCP structured content: %w", err)
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(raw, &object); err != nil || object == nil {
			return toolResultContent{}, errors.New("MCP structured content must be a JSON object")
		}
		structured = raw
	}
	parts := make([]toolResultPart, 0, len(result.Content)+1)
	for ordinal, content := range result.Content {
		if text, ok := content.(*sdkmcp.TextContent); ok && text != nil && structured != nil &&
			jsoncanonical.Equal(json.RawMessage(text.Text), structured) {
			continue
		}
		part, err := e.mcpContentPart(ctx, turn, toolCallID, ordinal, content)
		if err != nil {
			return toolResultContent{}, fmt.Errorf(
				"normalize MCP tool %s/%s content %d: %w",
				serverKey,
				remoteName,
				ordinal,
				err,
			)
		}
		parts = append(parts, part)
	}
	if structured != nil {
		part, err := structuredToolResultPart(structured)
		if err != nil {
			return toolResultContent{}, err
		}
		if turn.programCall() {
			parts = append([]toolResultPart{part}, parts...)
		} else {
			parts = append(parts, part)
		}
	}
	content := newToolResultContent(parts...)
	if result.IsError {
		return content, fmt.Errorf("MCP tool %s/%s returned isError=true", serverKey, remoteName)
	}
	return content, nil
}

func (e Executor) mcpContentPart(
	ctx context.Context,
	turn Turn,
	toolCallID uuid.UUID,
	ordinal int,
	content sdkmcp.Content,
) (toolResultPart, error) {
	switch value := content.(type) {
	case *sdkmcp.TextContent:
		if value == nil {
			return nil, errors.New("MCP text content is nil")
		}
		return textToolResultPart(value.Text), nil
	case *sdkmcp.ImageContent:
		if value == nil {
			return nil, errors.New("MCP image content is nil")
		}
		part, err := e.mcpMediaPart(
			ctx,
			turn,
			toolCallID,
			ordinal,
			value.MIMEType,
			value.Data,
		)
		return part, err
	case *sdkmcp.AudioContent:
		if value == nil {
			return nil, errors.New("MCP audio content is nil")
		}
		part, err := e.mcpMediaPart(
			ctx,
			turn,
			toolCallID,
			ordinal,
			value.MIMEType,
			value.Data,
		)
		return part, err
	case *sdkmcp.EmbeddedResource:
		if value == nil || value.Resource == nil {
			return nil, errors.New("embedded resource is missing its content")
		}
		if len(value.Resource.Blob) > 0 {
			part, err := e.mcpMediaPart(
				ctx,
				turn,
				toolCallID,
				ordinal,
				value.Resource.MIMEType,
				value.Resource.Blob,
			)
			return part, err
		}
		return textToolResultPart(value.Resource.Text), nil
	case *sdkmcp.ResourceLink:
		if value == nil {
			return nil, errors.New("MCP resource link is nil")
		}
		link := map[string]any{
			"type": "mcp_resource_link",
			"uri":  value.URI,
			"name": value.Name,
		}
		if value.Title != "" {
			link["title"] = value.Title
		}
		if value.Description != "" {
			link["description"] = value.Description
		}
		if value.MIMEType != "" {
			link["mime_type"] = value.MIMEType
		}
		if value.Size != nil {
			link["size"] = *value.Size
		}
		return structuredToolResultPart(link)
	default:
		return nil, fmt.Errorf("unsupported MCP content type %T", content)
	}
}

func (e Executor) mcpMediaPart(
	ctx context.Context,
	turn Turn,
	toolCallID uuid.UUID,
	ordinal int,
	contentType string,
	content []byte,
) (toolResultPart, error) {
	if e.Store == nil {
		return nil, errors.New("storage is required for MCP media")
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	artifact, err := e.Store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
		ProjectID:      turn.ProjectID,
		AgentID:        turn.AgentID,
		ContentType:    contentType,
		Content:        content,
		MaxBytes:       maxMCPToolResultMediaBytes,
		IdempotencyKey: fmt.Sprintf("mcp-tool-result:%s:%d", toolCallID, ordinal),
	})
	if err != nil {
		return nil, err
	}
	return mediaToolResultPart(artifact.ID)
}
