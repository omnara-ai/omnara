package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

func (s strictOpenAPIServer) SocketMachineDaemonRuntime(
	ctx context.Context,
	request openapi.SocketMachineDaemonRuntimeRequestObject,
) (openapi.SocketMachineDaemonRuntimeResponseObject, error) {
	r, ok := openAPIHTTPRequest(ctx)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeServiceUnavailable, "daemon websocket request is unavailable")
	}
	scope, scopeErr := machineDaemonScopeFromContext(ctx)
	if scopeErr != nil {
		return nil, *scopeErr
	}
	if s.server.daemonHub == nil {
		return nil, apierror.FromCode(openapi.ErrorCodeServiceUnavailable, "daemon websocket unavailable")
	}
	runtimeID, ok := parseOpenAPIPublicID(publicid.KindDaemonRuntime, request.RuntimeID)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	registered, err := s.server.store.Execution().RegisteredDaemonRuntimeExists(
		ctx,
		executionstore.DaemonRuntimeAuthority{
			OrgID:           scope.OrgID,
			MachineID:       scope.MachineID,
			DaemonRuntimeID: runtimeID,
			DaemonTokenID:   scope.DaemonTokenID,
		},
	)
	if err != nil {
		return nil, apierror.OrgScoped(err)
	}
	if !registered {
		return daemonRuntimeUnregisteredResponse(), nil
	}
	return socketMachineDaemonRuntimeLiveResponse{server: s.server, request: r, scope: scope, runtimeID: runtimeID}, nil
}

func daemonRuntimeUnregisteredResponse() openapi.SocketMachineDaemonRuntime410JSONResponse {
	return openapi.SocketMachineDaemonRuntime410JSONResponse{
		GoneJSONResponse: openapi.GoneJSONResponse(
			apierror.Body(openapi.ErrorCodeDaemonRuntimeUnregistered),
		),
	}
}

type socketMachineDaemonRuntimeLiveResponse struct {
	server    *Server
	request   *http.Request
	scope     machineDaemonScope
	runtimeID uuid.UUID
}

func (response socketMachineDaemonRuntimeLiveResponse) VisitSocketMachineDaemonRuntimeResponse(
	w http.ResponseWriter,
) error {
	response.server.socketMachineDaemonRuntime(w, response.request, response.scope, response.runtimeID)
	return nil
}

func (s *Server) socketMachineDaemonRuntime(
	w http.ResponseWriter,
	r *http.Request,
	scope machineDaemonScope,
	runtimeID uuid.UUID,
) {
	orgID, machineID, tokenID := scope.OrgID, scope.MachineID, scope.DaemonTokenID
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	timer := apiRequestTimer(r.Context())
	timer.Open()
	conn.SetReadLimit(daemonSocketReadLimitBytes)
	connectionID := uuid.New()
	authority := executionstore.DaemonRuntimeAuthority{
		OrgID: orgID, MachineID: machineID, DaemonRuntimeID: runtimeID, DaemonTokenID: tokenID,
	}
	presence := notifications.DaemonPresence{PresenceOwner: notifications.PresenceOwner{
		ReplicaID: s.daemonHub.replicaID, RuntimeID: runtimeID, ConnectionID: connectionID,
	}}
	ttl := s.daemonRuntimePresenceTTL()
	if err := s.claimMachinePresence(r.Context(), authority, presence, ttl); err != nil {
		timer.Finish(http.StatusSwitchingProtocols)
		if errors.Is(err, notifications.ErrPresenceNotOwned) {
			_ = conn.Close(websocket.StatusNormalClosure, "presence replaced")
			return
		}
		_ = conn.Close(websocket.StatusInternalError, "presence unavailable")
		return
	}
	if err := s.daemonHub.presence.PutRuntime(r.Context(), runtimeID, presence, ttl); err != nil {
		timer.Finish(http.StatusSwitchingProtocols)
		_ = s.daemonHub.presence.DeleteIfOwned(context.WithoutCancel(r.Context()), machineID, presence.PresenceOwner)
		_ = conn.Close(websocket.StatusInternalError, "presence unavailable")
		return
	}
	daemonVersion, registered, err := s.store.Execution().RegisteredDaemonRuntimeVersion(r.Context(), authority)
	var online bool
	if err == nil && registered {
		online, err = s.store.Execution().OnlineDaemonRuntimeExists(r.Context(), authority)
	}
	if err != nil || !registered {
		timer.Finish(http.StatusSwitchingProtocols)
		_ = s.deleteDaemonRuntimePresence(context.WithoutCancel(r.Context()), machineID, runtimeID, connectionID)
		if err != nil {
			_ = conn.Close(websocket.StatusInternalError, "runtime registration unavailable")
		} else {
			_ = conn.Close(websocket.StatusNormalClosure, "runtime ended")
		}
		return
	}
	wire := daemonprotocol.NewBackendSocket(conn, daemonVersion)
	socket := newDaemonSocket(s, wire, connectionID, orgID, machineID, runtimeID, tokenID, !online)
	socket.requestTimer = timer
	socket.run(r.Context())
}

func (s *Server) claimMachinePresence(
	ctx context.Context,
	authority executionstore.DaemonRuntimeAuthority,
	presence notifications.DaemonPresence,
	ttl time.Duration,
) error {
	store := s.daemonHub.presence
	machineID := authority.MachineID
	err := store.PutIfRuntime(ctx, machineID, presence, ttl)
	if !errors.Is(err, notifications.ErrPresenceNotOwned) {
		return err
	}
	current, ok, err := store.Get(ctx, machineID)
	if err != nil {
		return err
	}
	if !ok || current.RuntimeID == authority.DaemonRuntimeID {
		return store.PutIfRuntime(ctx, machineID, presence, ttl)
	}
	authority.DaemonRuntimeID = current.RuntimeID
	registered, err := s.store.Execution().RegisteredDaemonRuntimeExists(ctx, authority)
	if err != nil {
		return err
	}
	if registered {
		return notifications.ErrPresenceNotOwned
	}
	if err := store.DeleteIfOwned(context.WithoutCancel(ctx), machineID, current.PresenceOwner); err != nil {
		return err
	}
	// Leave the old runtime presence for its owning socket to delete or for TTL
	// expiry. A runtime-ended wakeup may already be queued and still needs this
	// runtime-scoped routing hint; the machine key is the only key that blocks
	// the replacement runtime from connecting.
	return store.PutIfRuntime(ctx, machineID, presence, ttl)
}

func (s *Server) deleteDaemonRuntimePresence(
	ctx context.Context,
	machineID, runtimeID uuid.UUID,
	connectionID uuid.UUID,
) error {
	owner := notifications.PresenceOwner{
		RuntimeID:    runtimeID,
		ReplicaID:    s.daemonHub.replicaID,
		ConnectionID: connectionID,
	}
	machineErr := s.daemonHub.presence.DeleteIfOwned(ctx, machineID, owner)
	runtimeErr := s.daemonHub.presence.DeleteRuntimeIfOwned(ctx, runtimeID, owner)
	if machineErr != nil {
		return machineErr
	}
	return runtimeErr
}
