package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/httpapi/publicevents"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

const (
	defaultTurnPageLimit  = executionstore.DefaultAgentTurnsReadPageLimit
	maxTurnPageLimit      = executionstore.MaxAgentTurnsReadPageLimit
	defaultEventPageLimit = executionstore.DefaultAgentEventsReadPageLimit
	maxEventPageLimit     = executionstore.MaxAgentEventsReadPageLimit
)

func (s strictOpenAPIServer) CancelAgent(
	ctx context.Context,
	request openapi.CancelAgentRequestObject,
) (openapi.CancelAgentResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.cancelAgent(ctx, request, scope.project, scope.agent)
}

func (s strictOpenAPIServer) cancelAgent(
	ctx context.Context,
	request openapi.CancelAgentRequestObject,
	project identitystore.ProjectRecord,
	agent executionstore.AgentRecord,
) (openapi.CancelAgentResponseObject, error) {
	principal, ok := principalFromContext(ctx)
	if !ok || principal.ID == uuid.Nil {
		return nil, apierror.FromCode(openapi.ErrorCodeUnauthorized, "unauthorized")
	}
	var actorParams *openapi.ExternalActorParams
	if request.Body != nil {
		actorParams = request.Body.Actor
	}
	actor, err := requestActorParams(project, principal, actorParams)
	if err != nil {
		return nil, err
	}
	cancelResult, err := s.server.store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: project.ID,
		AgentID:   agent.ID,
		Actor:     actor,
	})
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	response := openapi.CancelAgentResponse{
		Affected:               cancelResult.Affected,
		Event:                  nullableFromPtr[openapi.AgentEvent](nil),
		RuntimeCancelRequested: cancelResult.RuntimeCancelRequested,
	}
	if cancelResult.ActorID != uuid.Nil {
		actorID, err := publicID(publicid.KindActor, cancelResult.ActorID)
		if err != nil {
			return nil, err
		}
		response.ActorId = &actorID
	}
	if cancelResult.Event.ID == uuid.Nil {
		return openapi.CancelAgent200JSONResponse(response), nil
	}
	record, err := s.server.store.Execution().GetAgentEventForRead(
		ctx, project.ID, agent.ID, cancelResult.Event.Sequence,
	)
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	eventResponse, err := publicevents.EventFromReadRecord(record)
	if err != nil {
		return nil, err
	}
	response.Event = nullableFromValue(eventResponse)
	return openapi.CancelAgent200JSONResponse(response), nil
}

func (s strictOpenAPIServer) ArchiveAgent(
	ctx context.Context,
	request openapi.ArchiveAgentRequestObject,
) (openapi.ArchiveAgentResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.archiveAgent(ctx, request, scope.project, scope.agent)
}

func (s strictOpenAPIServer) archiveAgent(
	ctx context.Context,
	_ openapi.ArchiveAgentRequestObject,
	project identitystore.ProjectRecord,
	agent executionstore.AgentRecord,
) (openapi.ArchiveAgentResponseObject, error) {
	principal, ok := principalFromContext(ctx)
	if !ok || principal.ID == uuid.Nil {
		return nil, apierror.FromCode(openapi.ErrorCodeUnauthorized, "unauthorized")
	}
	archived, machines, err := s.server.store.Execution().ArchiveAgent(ctx, project.ID, agent.ID, principal)
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	s.server.startPoolMachineDeletion(ctx, machines)
	response, err := currentAgentEnvelope(archived)
	if err != nil {
		return nil, err
	}
	return openapi.ArchiveAgent200JSONResponse(response), nil
}

func (s strictOpenAPIServer) ListQueuedBacklogInputs(
	ctx context.Context,
	request openapi.ListQueuedBacklogInputsRequestObject,
) (openapi.ListQueuedBacklogInputsResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.listQueuedBacklogInputs(ctx, request, scope.project, scope.agent)
}

func (s strictOpenAPIServer) listQueuedBacklogInputs(
	ctx context.Context,
	request openapi.ListQueuedBacklogInputsRequestObject,
	project identitystore.ProjectRecord,
	agent executionstore.AgentRecord,
) (openapi.ListQueuedBacklogInputsResponseObject, error) {
	limit, after, err := parseAgentInputQueuePageParams(request.Params.Limit, request.Params.Cursor)
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	page, err := s.server.store.Execution().ListQueuedBacklogInputs(ctx, executionstore.ListQueuedBacklogInputsInput{
		ProjectID: project.ID,
		AgentID:   agent.ID,
		Limit:     limit,
		After:     after,
	})
	if err != nil {
		return nil, agentInputCommandAPIError(err)
	}
	response, err := publicAgentInputResponsesFromRecords(page.Inputs)
	if err != nil {
		return nil, err
	}
	var nextCursor *string
	if len(page.Inputs) > 0 {
		nextCursor, err = encodeNextAgentInputQueueCursor(page.HasMore, page.Inputs[len(page.Inputs)-1])
		if err != nil {
			return nil, err
		}
	}
	return openapi.ListQueuedBacklogInputs200JSONResponse(
		openapi.ListAgentInputsResponse{Data: response, NextCursor: nullableFromPtr(nextCursor)},
	), nil
}

func (s strictOpenAPIServer) CancelQueuedBacklogInput(
	ctx context.Context,
	request openapi.CancelQueuedBacklogInputRequestObject,
) (openapi.CancelQueuedBacklogInputResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.cancelQueuedBacklogInput(ctx, request, scope.project, scope.agent)
}

func (s strictOpenAPIServer) cancelQueuedBacklogInput(
	ctx context.Context,
	request openapi.CancelQueuedBacklogInputRequestObject,
	project identitystore.ProjectRecord,
	agent executionstore.AgentRecord,
) (openapi.CancelQueuedBacklogInputResponseObject, error) {
	inputID, ok := parseOpenAPIPublicID(publicid.KindAgentInput, request.InputID)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	err := s.server.store.Execution().CancelQueuedBacklogInput(ctx, executionstore.CancelQueuedBacklogInputInput{
		ProjectID: project.ID,
		AgentID:   agent.ID,
		InputID:   inputID,
	})
	if err != nil {
		return nil, agentInputCommandAPIError(err)
	}
	return openapi.CancelQueuedBacklogInput200JSONResponse(openapi.OKResponse{Ok: true}), nil
}

func (s strictOpenAPIServer) MoveQueuedBacklogInput(
	ctx context.Context,
	request openapi.MoveQueuedBacklogInputRequestObject,
) (openapi.MoveQueuedBacklogInputResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.moveQueuedBacklogInput(ctx, request, scope.project, scope.agent)
}

func (s strictOpenAPIServer) moveQueuedBacklogInput(
	ctx context.Context,
	request openapi.MoveQueuedBacklogInputRequestObject,
	project identitystore.ProjectRecord,
	agent executionstore.AgentRecord,
) (openapi.MoveQueuedBacklogInputResponseObject, error) {
	inputID, ok := parseOpenAPIPublicID(publicid.KindAgentInput, request.InputID)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	if request.Body == nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "request body is required")
	}
	anchorID := uuid.Nil
	if request.Body.AnchorInputId != nil && *request.Body.AnchorInputId != "" {
		var ok bool
		anchorID, ok = parseOpenAPIPublicID(publicid.KindAgentInput, *request.Body.AnchorInputId)
		if !ok {
			return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid anchor_input_id")
		}
	}
	err := s.server.store.Execution().MoveQueuedBacklogInput(ctx, executionstore.MoveQueuedBacklogInputInput{
		ProjectID:     project.ID,
		AgentID:       agent.ID,
		InputID:       inputID,
		Position:      executionstore.MoveQueuedBacklogInputPosition(request.Body.Position),
		AnchorInputID: anchorID,
	})
	if err != nil {
		return nil, agentInputCommandAPIError(err)
	}
	return openapi.MoveQueuedBacklogInput200JSONResponse(openapi.OKResponse{Ok: true}), nil
}

func (s strictOpenAPIServer) PromoteQueuedInputToSteering(
	ctx context.Context,
	request openapi.PromoteQueuedInputToSteeringRequestObject,
) (openapi.PromoteQueuedInputToSteeringResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.promoteQueuedInputToSteering(ctx, request, scope.project, scope.agent)
}

func (s strictOpenAPIServer) promoteQueuedInputToSteering(
	ctx context.Context,
	request openapi.PromoteQueuedInputToSteeringRequestObject,
	project identitystore.ProjectRecord,
	agent executionstore.AgentRecord,
) (openapi.PromoteQueuedInputToSteeringResponseObject, error) {
	inputID, ok := parseOpenAPIPublicID(publicid.KindAgentInput, request.InputID)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	cancelOpenInteractions := request.Body != nil &&
		request.Body.CancelOpenInteractions != nil &&
		*request.Body.CancelOpenInteractions
	err := s.server.store.Execution().PromoteQueuedInputToSteering(
		ctx,
		executionstore.PromoteQueuedInputToSteeringInput{
			ProjectID:              project.ID,
			AgentID:                agent.ID,
			InputID:                inputID,
			CancelOpenInteractions: cancelOpenInteractions,
		},
	)
	if err != nil {
		return nil, agentInputCommandAPIError(err)
	}
	return openapi.PromoteQueuedInputToSteering200JSONResponse(openapi.OKResponse{Ok: true}), nil
}

func (s strictOpenAPIServer) DemoteSteeringInputToQueued(
	ctx context.Context,
	request openapi.DemoteSteeringInputToQueuedRequestObject,
) (openapi.DemoteSteeringInputToQueuedResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.demoteSteeringInputToQueued(ctx, request, scope.project, scope.agent)
}

func (s strictOpenAPIServer) demoteSteeringInputToQueued(
	ctx context.Context,
	request openapi.DemoteSteeringInputToQueuedRequestObject,
	project identitystore.ProjectRecord,
	agent executionstore.AgentRecord,
) (openapi.DemoteSteeringInputToQueuedResponseObject, error) {
	inputID, ok := parseOpenAPIPublicID(publicid.KindAgentInput, request.InputID)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	err := s.server.store.Execution().DemoteSteeringInputToQueued(
		ctx,
		executionstore.DemoteSteeringInputToQueuedInput{
			ProjectID: project.ID,
			AgentID:   agent.ID,
			InputID:   inputID,
		},
	)
	if err != nil {
		return nil, agentInputCommandAPIError(err)
	}
	return openapi.DemoteSteeringInputToQueued200JSONResponse(openapi.OKResponse{Ok: true}), nil
}

func (s strictOpenAPIServer) CreateAgentInput(
	ctx context.Context,
	request openapi.CreateAgentInputRequestObject,
) (openapi.CreateAgentInputResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.createAgentInput(ctx, request, scope.project, scope.agent)
}

const maxScheduledInputDelay = 90 * 24 * time.Hour

func (s strictOpenAPIServer) createAgentInput(
	ctx context.Context,
	request openapi.CreateAgentInputRequestObject,
	project identitystore.ProjectRecord,
	agent executionstore.AgentRecord,
) (openapi.CreateAgentInputResponseObject, error) {
	if request.Body == nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "request body is required")
	}
	principal, ok := principalFromContext(ctx)
	if !ok || principal.ID == uuid.Nil {
		return nil, apierror.FromCode(openapi.ErrorCodeUnauthorized, "unauthorized")
	}
	actor, err := requestActorParams(project, principal, request.Body.Actor)
	if err != nil {
		return nil, err
	}
	idempotencyKey := ""
	if request.Params.IdempotencyKey != nil {
		idempotencyKey = *request.Params.IdempotencyKey
	}
	var deliveryMode executionstore.AgentInputDeliveryMode
	if request.Body.DeliveryMode != nil {
		deliveryMode = executionstore.AgentInputDeliveryMode(*request.Body.DeliveryMode)
	}
	cancelOpenInteractions := request.Body.CancelOpenInteractions != nil &&
		*request.Body.CancelOpenInteractions
	if cancelOpenInteractions && deliveryMode != executionstore.DeliveryModeSteering {
		return nil, apierror.FromCode(
			openapi.ErrorCodeInvalidRequest,
			"cancel_open_interactions is allowed only for steering inputs",
		)
	}
	scheduledFor := request.Body.ScheduledFor
	if scheduledFor != nil && cancelOpenInteractions {
		return nil, apierror.FromCode(
			openapi.ErrorCodeInvalidRequest,
			"cancel_open_interactions is not allowed for scheduled inputs",
		)
	}
	contentBlocks, err := rawJSONFromContentBlocks(request.Body.ContentBlocks)
	if err != nil {
		return nil, err
	}
	inputBlocks, artifacts, err := s.server.prepareInputMedia(ctx, agent.ID, contentBlocks)
	if err != nil {
		s.server.cleanupInputMedia(ctx, project.ID, agent.ID, artifacts, err)
		return nil, mediaIngestAPIError(err)
	}
	agentInput, storedContentBlocks, created, err := s.server.store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:              project.ID,
			AgentID:                agent.ID,
			Actor:                  actor,
			ContentBlocks:          inputBlocks,
			PreparedArtifacts:      artifacts,
			DeliveryMode:           deliveryMode,
			IdempotencyKey:         idempotencyKey,
			CancelOpenInteractions: cancelOpenInteractions,
			SourceScheduledFor:     scheduledFor,
			MaxScheduledDelay:      maxScheduledInputDelay,
			TraceParent:            valueOrEmpty(request.Params.Traceparent),
		},
	)
	if err != nil || !created {
		s.server.cleanupInputMedia(ctx, project.ID, agent.ID, artifacts, err)
	}
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	inputResponse, err := publicAgentInputResponseFromRecordWithContent(agentInput, storedContentBlocks)
	if err != nil {
		return nil, err
	}
	response := openapi.AgentInputEnvelope{AgentInput: inputResponse}
	if created {
		return openapi.CreateAgentInput201JSONResponse(response), nil
	}
	return openapi.CreateAgentInput200JSONResponse(response), nil
}

func mediaIngestAPIError(err error) apierror.ResponseError {
	var ingestErr mediaIngestError
	if errors.As(err, &ingestErr) {
		return apierror.FromCode(openapi.ErrorCodeInvalidRequest, ingestErr.Error())
	}
	return apierror.ProjectScoped(err)
}

func (s strictOpenAPIServer) ListEvents(
	ctx context.Context,
	request openapi.ListEventsRequestObject,
) (openapi.ListEventsResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	limit, err := publicevents.TimelineLimit(request.Params.Limit, defaultEventPageLimit, maxEventPageLimit)
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	agent := scope.agent
	exec := s.server.store.Execution()
	backwards := request.Params.BeforeSequence != nil
	load := exec.ListAgentEventsForRead
	boundary, name := request.Params.AfterSequence, "after_sequence"
	if backwards {
		load = exec.ListAgentEventsBeforeForRead
		boundary, name = request.Params.BeforeSequence, "before_sequence"
	}
	cursor, err := publicevents.SequenceBoundary(boundary, name)
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	after, before := cursor, int64(0)
	if backwards {
		after, before = 0, cursor
	} else if cursor >= agent.NextEventSequence-1 {
		return openapi.ListEvents200JSONResponse{Data: []openapi.AgentEvent{}, NextAfterSequence: cursor}, nil
	}
	queue, limit := s.server.eventQueue(agent.NextEventSequence, after, before, limit)
	return historyJSON(ctx, queue, agent.OrgID, func(
		ctx context.Context, memory *historyMemory,
	) (executionstore.AgentEventPage, error) {
		return load(ctx, scope.project.ID, agent.ID, cursor, memory.page(limit))
	}, func(page executionstore.AgentEventPage) (*openapi.ListAgentEventsResponse, error) {
		data, err := publicevents.EventsFromReadRecords(page.Events)
		if err != nil {
			return nil, err
		}
		response := &openapi.ListAgentEventsResponse{Data: data, NextAfterSequence: cursor, HasMore: page.HasMore}
		if backwards {
			response.NextBeforeSequence = nullableFromPtr(page.NextBeforeSequence())
		}
		if len(page.Events) > 0 {
			response.NextAfterSequence = page.Events[len(page.Events)-1].Sequence
		}
		return response, nil
	}), nil
}

func (s strictOpenAPIServer) ListTurns(
	ctx context.Context,
	request openapi.ListTurnsRequestObject,
) (openapi.ListTurnsResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	project, agent := scope.project, scope.agent
	beforeTurnSequence, err := publicevents.SequenceBoundary(request.Params.BeforeTurnSequence, "before_turn_sequence")
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	limit, err := publicevents.TimelineLimit(request.Params.Limit, defaultTurnPageLimit, maxTurnPageLimit)
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	queue := s.server.smallHistory
	if limit > defaultTurnPageLimit {
		queue = s.server.bulkHistory
	}
	return historyJSON(ctx, queue, agent.OrgID, func(
		ctx context.Context, memory *historyMemory,
	) (executionstore.AgentTurnPage, error) {
		return s.server.store.Execution().ListAgentTurnsForRead(
			ctx, project.ID, agent.ID, beforeTurnSequence, memory.page(limit),
		)
	}, func(page executionstore.AgentTurnPage) (*openapi.ListAgentTurnsResponse, error) {
		var nextBeforeTurnSequence *int64
		if page.HasMore {
			nextBeforeTurnSequence = int64Ptr(page.Turns[len(page.Turns)-1].TurnSequence)
		}
		response, err := publicevents.TurnsFromReadRecords(page.Turns)
		if err != nil {
			return nil, err
		}
		return &openapi.ListAgentTurnsResponse{
			Data:                   response,
			NextBeforeTurnSequence: nullableFromPtr(nextBeforeTurnSequence),
		}, nil
	}), nil
}

func (s strictOpenAPIServer) ListTurnEvents(
	ctx context.Context,
	request openapi.ListTurnEventsRequestObject,
) (openapi.ListTurnEventsResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	project, agent := scope.project, scope.agent
	turnID, ok := parseOpenAPIPublicID(publicid.KindAgentTurn, request.TurnID)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	beforeSequence, err := publicevents.SequenceBoundary(request.Params.BeforeSequence, "before_sequence")
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	limit, err := publicevents.TimelineLimit(request.Params.Limit, defaultEventPageLimit, maxEventPageLimit)
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	queue, limit := s.server.eventQueue(agent.NextEventSequence, 0, beforeSequence, limit)
	return historyJSON(ctx, queue, agent.OrgID, func(
		ctx context.Context, memory *historyMemory,
	) (executionstore.AgentEventPage, error) {
		return s.server.store.Execution().ListTurnEventsForRead(
			ctx, project.ID, agent.ID, turnID, beforeSequence, memory.page(limit),
		)
	}, func(page executionstore.AgentEventPage) (*openapi.ListTurnEventsResponse, error) {
		response, err := publicevents.EventsFromReadRecords(page.Events)
		if err != nil {
			return nil, err
		}
		return &openapi.ListTurnEventsResponse{
			Data:               response,
			NextBeforeSequence: nullableFromPtr(page.NextBeforeSequence()),
		}, nil
	}), nil
}

func (s strictOpenAPIServer) StreamEvents(
	ctx context.Context,
	request openapi.StreamEventsRequestObject,
) (openapi.StreamEventsResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.streamEvents(ctx, request, scope.project, scope.agent)
}

const (
	streamFrameChannelSize = 4096
	// The TypeScript SDK treats 35s of silence as a stalled connection (stallTimeoutMs); stay well below that.
	agentEventStreamHeartbeatInterval = 10 * time.Second
)

func (s strictOpenAPIServer) streamEvents(
	ctx context.Context,
	request openapi.StreamEventsRequestObject,
	project identitystore.ProjectRecord,
	agent executionstore.AgentRecord,
) (openapi.StreamEventsResponseObject, error) {
	r, ok := openAPIHTTPRequest(ctx)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeServiceUnavailable, "event stream request is unavailable")
	}
	after := int64(0)
	if request.Params.AfterSequence != nil {
		if *request.Params.AfterSequence < 0 {
			return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "after_sequence must be a non-negative integer")
		}
		after = *request.Params.AfterSequence
	}
	if request.Params.LastEventID != nil {
		if *request.Params.LastEventID < 0 {
			return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "Last-Event-ID must be a non-negative event sequence")
		}
		after = *request.Params.LastEventID
	}
	streamDeltas := request.Params.StreamDeltas != nil && *request.Params.StreamDeltas
	return streamEventsLiveResponse{
		server:       s.server,
		request:      r,
		project:      project,
		agent:        agent,
		after:        after,
		streamDeltas: streamDeltas,
	}, nil
}

type streamEventsLiveResponse struct {
	server       *Server
	request      *http.Request
	project      identitystore.ProjectRecord
	agent        executionstore.AgentRecord
	after        int64
	streamDeltas bool
}

func (response streamEventsLiveResponse) VisitStreamEventsResponse(w http.ResponseWriter) error {
	response.server.streamAgentEvents(
		w,
		response.request,
		response.project,
		response.agent,
		response.after,
		response.streamDeltas,
	)
	return nil
}

func (s *Server) streamAgentEvents(
	w http.ResponseWriter,
	r *http.Request,
	project identitystore.ProjectRecord,
	agent executionstore.AgentRecord,
	after int64,
	streamDeltasEnabled bool,
) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		apierror.Write(w, openapi.ErrorCodeServiceUnavailable, "streaming unsupported")
		return
	}
	var stats historyStats
	defer stats.log(r.Context())
	var replay *historyRead
	if agent.NextEventSequence-1 > after {
		queue, _ := s.eventQueue(agent.NextEventSequence, after, 0, maxEventPageLimit)
		var err error
		replay, err = queue.reserve(&stats, agent.OrgID)
		if err != nil {
			writeAPIError(w, r, historyError(r.Context(), err))
			return
		}
	}
	live := historyMemory{historyBudget: &s.liveEvents, stats: &stats}
	release := func() {
		if replay != nil {
			replay.release()
			replay = nil
		} else {
			live.releaseBytes()
		}
	}
	defer release()
	notify := make(chan struct{}, 1)
	toolCallUpdates := make(chan toolCallStreamUpdate, streamFrameChannelSize)
	var streamDeltas chan json.RawMessage
	if streamDeltasEnabled {
		streamDeltas = make(chan json.RawMessage, streamFrameChannelSize)
	}
	eventSubscription, subErr := s.agentEventWakeupSubscriber.SubscribeAgentEventWakeups(
		r.Context(),
		agent.ID,
		func(context.Context) {
			select {
			case notify <- struct{}{}:
			default:
			}
		},
	)
	if subErr != nil {
		s.log.Warn("agent event subscribe failed", "agent_id", agent.ID, "error", subErr)
		apierror.Write(w, openapi.ErrorCodeServiceUnavailable, "event stream temporarily unavailable")
		return
	}
	defer func() { _ = eventSubscription.Unsubscribe() }()
	toolCallSubscription, subErr := s.agentToolCallUpdateSubscriber.SubscribeAgentToolCallUpdates(
		r.Context(),
		agent.ID,
		func(_ context.Context, update notifications.ToolCallUpdatedCommitted) {
			select {
			case toolCallUpdates <- toolCallStreamUpdate{
				ToolCallUpdatedCommitted: update,
				agent: publicevents.AgentContext{
					OrgID: agent.OrgID, ProjectID: project.ID,
					AgentID: agent.ID, AgentProfileID: agent.AgentProfileID,
					ParentAgentID: agent.ParentAgentID, RootAgentID: agent.RootAgentID,
				},
			}:
			default:
				s.agentStreamRecorder.RecordDrop("tool_call_update")
			}
		},
	)
	if subErr != nil {
		s.log.Warn("tool call update subscribe failed", "agent_id", agent.ID, "error", subErr)
		apierror.Write(w, openapi.ErrorCodeServiceUnavailable, "event stream temporarily unavailable")
		return
	}
	defer func() { _ = toolCallSubscription.Unsubscribe() }()
	var streamSubscription notifications.Subscription
	if streamDeltas != nil {
		streamSubscription, subErr = s.agentStreamDeltaSubscriber.SubscribeAgentStreamDeltas(
			r.Context(),
			agent.ID,
			func(_ context.Context, payload json.RawMessage) {
				if len(payload) == 0 {
					return
				}
				select {
				case streamDeltas <- payload:
				default:
					s.agentStreamRecorder.RecordDrop("model_output_delta")
				}
			},
		)
		if subErr != nil {
			s.log.Warn("agent stream subscribe failed", "agent_id", agent.ID, "error", subErr)
			apierror.Write(w, openapi.ErrorCodeServiceUnavailable, "event stream temporarily unavailable")
			return
		}
		defer func() { _ = streamSubscription.Unsubscribe() }()
	}
	if s.agentEventStreamReconciler == nil {
		apierror.Write(w, openapi.ErrorCodeServiceUnavailable, "event stream temporarily unavailable")
		return
	}
	reconciliation, ok := s.agentEventStreamReconciler.register(agent.ID, after, notify)
	if !ok {
		apierror.Write(w, openapi.ErrorCodeServiceUnavailable, "event stream temporarily unavailable")
		return
	}
	defer reconciliation.unregister()
	streamCtx, cancelStream := context.WithCancelCause(r.Context())
	//nolint:contextcheck // server shutdown must also cancel this request-derived stream context
	stopCloseWatch := context.AfterFunc(reconciliation.closeContext(), func() { cancelStream(logpkg.ErrSSEShutdown) })
	defer func() {
		stopCloseWatch()
		cancelStream(nil)
	}()
	subagents := newSubagentStreamSubscriptions(s, agent.OrgID, project.ID, agent.ID, toolCallUpdates)
	defer subagents.close()
	if err := subagents.refresh(streamCtx); err != nil {
		s.log.Warn("subagent stream subscribe failed", "agent_id", agent.ID, "error", err)
		apierror.Write(w, openapi.ErrorCodeServiceUnavailable, "event stream temporarily unavailable")
		return
	}
	completedModelCallContexts := map[string]struct{}{}
	nextBatch := func() (*streamBatch, error) {
		memory := &live
		if replay != nil {
			memory = &replay.historyMemory
		}
		batch, err := buildHistory(streamCtx, replay, func(ctx context.Context) (executionstore.AgentEventPage, error) {
			return s.store.Execution().ListAgentEventsForRead(
				ctx, project.ID, agent.ID, after, memory.page(defaultEventPageLimit),
			)
		}, func(ctx context.Context, page executionstore.AgentEventPage) (*streamBatch, error) {
			return encodeStreamBatch(ctx, page, completedModelCallContexts)
		})
		if err == nil {
			err = memory.reserveBytes(int64(cap(batch.frames)))
		}
		if err != nil {
			release()
			return nil, err
		}
		return batch, nil
	}
	var batch *streamBatch
	var err error
	if replay != nil {
		batch, err = nextBatch()
		if streamCtx.Err() != nil {
			writeAPIError(w, r, historyError(streamCtx, err))
			return
		}
		if err != nil {
			writeStreamError(streamCtx, w, err, false)
			return
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	heartbeat := s.timer.Ticker(agentEventStreamHeartbeatInterval)
	defer heartbeat.Stop()
	if err := replay.write(w, []byte(": ok\n\n")); err != nil {
		return
	}
	timer := apiRequestTimer(r.Context())
	timer.Open()
	defer timer.Finish(http.StatusOK)
	for ; streamCtx.Err() == nil; batch = nil {
		if batch == nil {
			batch, err = nextBatch()
			if err != nil {
				if streamCtx.Err() == nil {
					writeStreamError(streamCtx, w, err, true)
				}
				return
			}
		}
		if batch.last > 0 {
			if err := replay.write(w, batch.frames); err != nil {
				return
			}
			after = batch.last
			reconciliation.advance(after)
		}
		if batch.hasMore && replay != nil && replay.queue == s.bulkHistory {
			replay.releaseBytes()
			continue
		}
		release()
		if batch.hasMore {
			replay, err = s.bulkHistory.reserve(&stats, agent.OrgID)
			if err != nil {
				writeStreamError(streamCtx, w, err, true)
				return
			}
			continue
		}
		if batch.last > 0 {
			if err := subagents.refresh(streamCtx); err != nil {
				if streamCtx.Err() != nil {
					return
				}
				s.log.Warn("subagent stream refresh failed", "agent_id", agent.ID, "error", err)
			}
		}
	waitForDurableWakeup:
		for {
			// Prefer a buffered durable wakeup; at most one racing best-effort
			// frame can precede reconciliation.
			select {
			case <-notify:
				break waitForDurableWakeup
			default:
			}
			select {
			case <-streamCtx.Done():
				return
			case <-notify:
				break waitForDurableWakeup
			case update := <-toolCallUpdates:
				if update.AgentID != agent.ID {
					if err := subagents.refresh(streamCtx); err != nil {
						if streamCtx.Err() != nil {
							return
						}
						s.log.Warn("subagent stream refresh failed", "agent_id", agent.ID, "error", err)
					}
				}
				if err := writeToolCallUpdateFrame(w, update.ToolCallUpdatedCommitted, update.agent); err != nil {
					if errors.Is(err, errInvalidStreamEvent) {
						writeStreamError(streamCtx, w, err, true)
					}
					return
				}
				flusher.Flush()
			case payload := <-streamDeltas:
				if err := writeModelOutputDeltaFrame(w, payload, completedModelCallContexts); err != nil {
					return
				}
				flusher.Flush()
			case <-heartbeat.C:
				if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	}
}

var errInvalidStreamEvent = errors.New("cannot encode agent event for streaming")

type streamBatch struct {
	frames  []byte
	hasMore bool
	last    int64
}

func encodeStreamBatch(
	ctx context.Context, page executionstore.AgentEventPage, completed map[string]struct{},
) (*streamBatch, error) {
	batch := &streamBatch{hasMore: page.HasMore}
	frames := make(sseFrames, 0, 3*len(page.Events))
	for _, record := range page.Events {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := frames.appendEvent(record, completed); err != nil {
			return nil, fmt.Errorf("%w at sequence %d: %w", errInvalidStreamEvent, record.Sequence, err)
		}
		batch.last = record.Sequence
	}
	batch.frames = bytes.Join(frames, nil)
	return batch, nil
}

type sseFrames [][]byte

func (f *sseFrames) appendEvent(record executionstore.AgentEventReadRecord, completed map[string]struct{}) error {
	event, err := publicevents.EventFromReadRecord(record)
	if err != nil {
		return err
	}
	id := strconv.FormatInt(record.Sequence, 10)
	body, err := event.MarshalJSON()
	if err != nil {
		return err
	}
	if err := f.appendFrame(record.EventKind, id, body); err != nil {
		return err
	}
	if record.EventKind == "model_output" && record.ModelCallContextID != uuid.Nil {
		contextID, err := publicID(publicid.KindModelCallContext, record.ModelCallContextID)
		if err != nil {
			return err
		}
		completed[contextID] = struct{}{}
	}
	return nil
}

func writeStreamError(ctx context.Context, w http.ResponseWriter, err error, started bool) {
	var response apierror.ResponseError
	if errors.As(err, &response) && response.Code == openapi.ErrorCodeConcurrencyLimited {
		logpkg.Escalate(ctx, logpkg.WarnLevel)
	} else {
		logpkg.Error(ctx, err)
	}
	if errors.Is(err, errInvalidStreamEvent) {
		response = apierror.FromCode(openapi.ErrorCodeInternalError, "")
		if !started {
			w.Header().Set("Content-Type", "text/event-stream")
		}
	} else {
		if response.Code != openapi.ErrorCodeServiceUnavailable {
			response = apierror.FromCode(openapi.ErrorCodeServiceUnavailable, "event stream unavailable").
				WithRetryAfter(historyRetryDelay)
		}
		if !started {
			apierror.WriteError(w, response)
			return
		}
	}
	defer responseWriteDeadline(w, 0)()
	if response.RetryAfter > 0 {
		if _, err := fmt.Fprintf(w, "retry: %d\n", response.RetryAfter.Milliseconds()); err != nil {
			return
		}
	}
	if writeSSEJSONFrame(w, "error", "", response.Body()) == nil {
		_ = http.NewResponseController(w).Flush()
	}
}

func writeToolCallUpdateFrame(
	w http.ResponseWriter,
	update notifications.ToolCallUpdatedCommitted,
	agent publicevents.AgentContext,
) error {
	state := openapi.ToolCallState(update.State)
	if !state.Valid() {
		return nil
	}
	response, err := publicevents.ToolCallUpdate(update, agent)
	if err != nil {
		return fmt.Errorf("%w: tool call update: %w", errInvalidStreamEvent, err)
	}
	return writeSSEJSONFrame(w, "tool_call_update", "", response)
}

func writeModelOutputDeltaFrame(
	w http.ResponseWriter,
	payload json.RawMessage,
	completedModelCallContexts map[string]struct{},
) error {
	var envelope struct {
		ModelCallContextID string `json:"model_call_context_id"`
	}
	if json.Unmarshal(payload, &envelope) == nil {
		_, completed := completedModelCallContexts[envelope.ModelCallContextID]
		if envelope.ModelCallContextID == "" || !completed {
			return writeSSEFrame(w, "model_output_delta", "", payload)
		}
	}
	return nil
}

func int64Ptr(value int64) *int64 {
	return &value
}

func writeSSEJSONFrame(w io.Writer, eventName, id string, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writeSSEFrame(w, eventName, id, body)
}

func writeSSEFrame(w io.Writer, eventName, id string, data []byte) error {
	var frames sseFrames
	if err := frames.appendFrame(eventName, id, data); err != nil {
		return err
	}
	_, err := w.Write(bytes.Join(frames, nil))
	return err
}

func (f *sseFrames) appendFrame(eventName, id string, data []byte) error {
	if strings.ContainsAny(eventName, "\r\n") || strings.ContainsAny(id, "\x00\r\n") {
		return errors.New("invalid SSE event name or ID")
	}
	var header string
	if id != "" {
		header = "id: " + id + "\n"
	}
	if eventName != "" {
		header += "event: " + eventName + "\n"
	}
	if bytes.ContainsAny(data, "\r\n") {
		data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		data = bytes.ReplaceAll(data, []byte("\r"), []byte("\n"))
		data = bytes.ReplaceAll(data, []byte("\n"), []byte("\ndata: "))
	}
	*f = append(*f, []byte(header+"data: "), data, []byte("\n\n"))
	return nil
}
