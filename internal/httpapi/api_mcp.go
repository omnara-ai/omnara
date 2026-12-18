package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omnara-ai/omnara/internal/authz"
	"github.com/omnara-ai/omnara/internal/httpapi/apimcp"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/observability/metrics"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

func (s *Server) newAPIMCPServer() (*mcp.Server, error) {
	spec, err := openapi.GetSpec()
	if err != nil {
		return nil, fmt.Errorf("load generated openapi spec: %w", err)
	}
	if spec.Info != nil {
		s.apiMCPVersion = spec.Info.Version
	}
	return apimcp.NewServer(spec, apimcp.Tools, apimcp.Options{
		Dispatch:    http.HandlerFunc(s.dispatchAPIRequest),
		APIBasePath: openAPIBasePath,
		Grants:      s.apiMCPGrants,
	})
}

func (s *Server) dispatchAPIRequest(w http.ResponseWriter, r *http.Request) {
	handler := s.apiDispatch.Load()
	if handler == nil {
		http.Error(w, "api handler is not initialized", http.StatusServiceUnavailable)
		return
	}
	(*handler).ServeHTTP(w, r)
}

func (s *Server) apiMCPHandler() http.Handler {
	next := apimcp.NewHandler(s.apiMCP, func(ctx context.Context, summary mcp.StreamableHTTPRequestSummary) {
		markMCPListen(ctx, summary.Method)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writer := &mcpDelivery{ResponseWriter: w, request: r}
		defer writer.finish(r.Context())
		ctx := context.WithValue(r.Context(), mcpDeliveryKey{}, writer)
		next.ServeHTTP(writer, r.WithContext(ctx))
	})
}

func markMCPListen(ctx context.Context, method string) {
	if method == "subscriptions/listen" {
		apiRequestTimer(ctx).Attempt(metrics.MCPSubscription)
	}
}

func observeMCPListen(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		markMCPListen(ctx, method)
		return next(ctx, method, req)
	}
}

func observeMCPAcknowledgement(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		result, err := next(ctx, method, req)
		if err != nil || method != "notifications/subscriptions/acknowledged" {
			return result, err
		}
		ack, ok := req.GetParams().(*mcp.SubscriptionsAcknowledgedParams)
		if !ok {
			return result, nil
		}
		n := ack.Notifications
		if n.ToolsListChanged || n.PromptsListChanged || n.ResourcesListChanged || len(n.ResourceSubscriptions) > 0 {
			apiRequestTimer(ctx).Open()
		}
		return result, nil
	}
}

func (s *Server) apiDispatchMiddlewares(mux *http.ServeMux) []middleware {
	return []middleware{
		requestEvents(s.log, s.recorder, mux),
		attachMCPToolCall,
		s.limitAPIRequests,
		dropRepeatedTraceParent,
		s.openAPIRequestValidator,
	}
}

func attachMCPToolCall(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if call, ok := apimcp.ToolCallFromContext(r.Context()); ok {
			logpkg.Attach(r.Context(), logpkg.Fields{
				"mcp.tool":             call.Tool,
				"openapi.operation_id": call.OperationID,
			})
		}
		next.ServeHTTP(w, r)
	})
}

type apiMCPGrants struct {
	server    *Server
	principal identitystore.PrincipalRecord
	roles     *identitystore.PrincipalRoles
}

func (s *Server) apiMCPGrants(ctx context.Context) apimcp.Grants {
	grants := &apiMCPGrants{server: s}
	if principal, ok := principalFromContext(ctx); ok {
		grants.principal = principal
	}
	return grants
}

var customScopeDiscovery = map[operationID]func(*apiMCPGrants, context.Context) (bool, error){
	operationCreateProjectMachineGrant: (*apiMCPGrants).anyOrgManage,
	operationDeleteProjectMachineGrant: (*apiMCPGrants).anyOrgManage,
}

func (g *apiMCPGrants) Allows(ctx context.Context, rawOperationID string) (bool, error) {
	opID := operationID(rawOperationID)
	policy, ok := g.server.openAPIAuthorizer.policy(opID)
	if !ok || !principalSatisfies(g.principal, policy.principal) {
		return false, nil
	}
	switch policy.scope.kind {
	case scopeKindNone:
		return true, nil
	case scopeKindCustom:
		discover, ok := customScopeDiscovery[opID]
		if !ok {
			return false, nil
		}
		return discover(g, ctx)
	case scopeKindOrg:
		return g.anyOrgRoleAllows(ctx, policy.scope.action)
	case scopeKindProject, scopeKindAgent:
		if allowed, err := g.anyOrgManage(ctx); err != nil || allowed {
			return allowed, err
		}
		return g.anyProjectRoleAllows(ctx, policy.scope.action)
	case scopeKindMachine:
		if allowed, err := g.anyOrgManage(ctx); err != nil || allowed {
			return allowed, err
		}
		if policy.scope.action != executionstore.MachineActionRead {
			return false, nil
		}
		roles, err := g.loadRoles(ctx)
		if err != nil {
			return false, err
		}
		return len(roles.ProjectRoles) > 0, nil
	default:
		return false, nil
	}
}

func (g *apiMCPGrants) loadRoles(ctx context.Context) (identitystore.PrincipalRoles, error) {
	if g.roles != nil {
		return *g.roles, nil
	}
	roles := identitystore.PrincipalRoles{}
	if g.server.store != nil && identitystore.IsAccountPrincipal(g.principal) {
		loaded, err := g.server.store.Identity().ListPrincipalRoles(ctx, g.principal)
		if err != nil {
			return identitystore.PrincipalRoles{}, err
		}
		roles = loaded
	}
	g.roles = &roles
	return roles, nil
}

func (g *apiMCPGrants) anyOrgManage(ctx context.Context) (bool, error) {
	return g.anyOrgRoleAllows(ctx, authz.OrgManage)
}

func (g *apiMCPGrants) anyOrgRoleAllows(ctx context.Context, action string) (bool, error) {
	roles, err := g.loadRoles(ctx)
	if err != nil {
		return false, err
	}
	for _, role := range roles.OrgRoles {
		if authz.OrgRoleAllows(role, action) {
			return true, nil
		}
	}
	return false, nil
}

func (g *apiMCPGrants) anyProjectRoleAllows(ctx context.Context, action string) (bool, error) {
	roles, err := g.loadRoles(ctx)
	if err != nil {
		return false, err
	}
	for _, role := range roles.ProjectRoles {
		if authz.ProjectRoleAllows(role, action) {
			return true, nil
		}
	}
	return false, nil
}

type mcpDelivery struct {
	http.ResponseWriter
	request   *http.Request
	mu        sync.Mutex
	reads     []mcpHistoryResult
	writeTime time.Duration
}

type mcpHistoryResult struct {
	read *historyRead
	size int
}

type mcpDeliveryKey struct{}

func (d *mcpDelivery) Unwrap() http.ResponseWriter { return d.ResponseWriter }

func (d *mcpDelivery) Write(data []byte) (int, error) {
	start := time.Now()
	n, err := writeBufferedResponse(d.ResponseWriter, data)
	d.writeTime += time.Since(start)
	return n, err
}

func (d *mcpDelivery) hold(read *historyRead, size int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	read.queue.recorder.StartDelivery(size)
	d.reads = append(d.reads, mcpHistoryResult{read, size})
}

func (d *mcpDelivery) finish(ctx context.Context) {
	if d.writeTime > 0 {
		logpkg.Attach(ctx, logpkg.Fields{"mcp.response_write_ms": d.writeTime.Milliseconds()})
	}
	for _, result := range d.reads {
		result.read.queue.recorder.FinishDelivery(result.size)
		result.read.release()
	}
}
