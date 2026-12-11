package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/oteltrace"
	"github.com/omnara-ai/omnara/internal/resourcemeta"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

func (s *Store) CreateAgentContentInput(
	ctx context.Context,
	input CreateAgentContentInputInput,
) (AgentInputRecord, json.RawMessage, bool, error) {
	if input.ProjectID == uuid.Nil {
		return AgentInputRecord{}, nil, false, errors.New("project id is required")
	}
	if input.AgentID == uuid.Nil {
		return AgentInputRecord{}, nil, false, errors.New("agent id is required")
	}
	if input.Origin != nil || input.IntegrationTargetID != uuid.Nil {
		return AgentInputRecord{}, nil, false, storeerr.InvalidRequest(
			errors.New("integration origin requires verified inbox admission"),
		)
	}
	preflightScope := normalizeContentInputIdempotencyScope(input.IdempotencyScope, input.IdempotencyKey)
	preflight, err := s.q.PreflightAgentContentInput(
		ctx,
		dbsqlc.PreflightAgentContentInputParams{
			CheckPending:     !input.CronTriggered && input.SourceScheduledFor == nil,
			PendingCapacity:  executionpolicy.MaxPendingAgentContentInputs,
			ProjectID:        input.ProjectID,
			ID:               input.AgentID,
			IdempotencyScope: preflightScope,
			IdempotencyKey:   input.IdempotencyKey,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentInputRecord{}, nil, false, storeerr.ErrNotFound
	}
	if err != nil {
		return AgentInputRecord{}, nil, false, fmt.Errorf(
			"check agent for content input: %w",
			err,
		)
	}
	input, err = prepareCreateAgentContentInput(input)
	if err != nil {
		return AgentInputRecord{}, nil, false, err
	}
	contentBlocks, err := parseAgentInputContentBlocks(input.ContentBlocks)
	if err != nil {
		return AgentInputRecord{}, nil, false, err
	}
	input.ContentBlocks, err = marshalAgentInputContentBlocks(contentBlocks)
	if err != nil {
		return AgentInputRecord{}, nil, false, err
	}
	if preflight.ExistingInputID != nil {
		return s.loadReplayedAgentContentInput(ctx, input.ProjectID, input.AgentID, *preflight.ExistingInputID)
	}
	if !input.CronTriggered && input.SourceScheduledFor == nil {
		if preflight.State == string(AgentStateArchived) {
			return AgentInputRecord{}, nil, false, fmt.Errorf("agent is archived: %w", storeerr.ErrStateTransitionConflict)
		}
		if err := validateActorParams(input.ProjectID, input.Actor); err != nil {
			return AgentInputRecord{}, nil, false, err
		}
		if err := artifactstore.ValidatePreparedArtifacts(
			input.ProjectID, input.AgentID, input.PreparedArtifacts,
		); err != nil {
			return AgentInputRecord{}, nil, false, err
		}
		if err := agentexecution.ValidateObjectJSON(input.Metadata); err != nil {
			return AgentInputRecord{}, nil, false, err
		}
		if preflight.PendingCount >= executionpolicy.MaxPendingAgentContentInputs {
			return AgentInputRecord{}, nil, false, storeerr.ErrAgentBacklogFull
		}
	}
	type transactionResult struct {
		input         AgentInputRecord
		contentBlocks json.RawMessage
		created       bool
	}
	retried, retryErr := agentexecution.Retry(ctx,
		"create_agent_content_input",
		func(ctx context.Context) (transactionResult, error) {
			unit, err := s.cell.Begin(ctx)
			if err != nil {
				return transactionResult{}, err
			}
			defer func() { _ = unit.Rollback(ctx) }()
			tx := unit.DB()

			qtx := dbsqlc.New(tx)
			result, err := admitAgentContentInputTx(
				ctx,
				unit,
				qtx,
				input,
				contentBlocks,
			)
			if err != nil {
				return transactionResult{}, err
			}
			if err := unit.Commit(ctx, "create agent content input"); err != nil {
				return transactionResult{}, err
			}
			return transactionResult{result.agentInput, result.contentBlocks, result.created}, nil
		})
	return retried.input, retried.contentBlocks, retried.created, retryErr
}

func prepareCreateAgentContentInput(
	input CreateAgentContentInputInput,
) (CreateAgentContentInputInput, error) {
	if input.DeliveryMode == "" {
		input.DeliveryMode = DeliveryModeQueued
	}
	if input.DeliveryMode != DeliveryModeQueued && input.DeliveryMode != DeliveryModeSteering {
		return CreateAgentContentInputInput{}, storeerr.InvalidRequest(errors.New(
			"delivery_mode must be queued or steering",
		))
	}
	if input.DeliveryMode == DeliveryModeQueued && input.CancelOpenInteractions {
		return CreateAgentContentInputInput{}, storeerr.InvalidRequest(errors.New(
			"cancel_open_interactions is allowed only for steering inputs",
		))
	}
	if input.SourceScheduledFor != nil && input.CancelOpenInteractions {
		return CreateAgentContentInputInput{}, storeerr.InvalidRequest(errors.New(
			"cancel_open_interactions is not allowed for scheduled inputs",
		))
	}
	input.IdempotencyScope = normalizeContentInputIdempotencyScope(input.IdempotencyScope, input.IdempotencyKey)
	return input, nil
}

func normalizeContentInputIdempotencyScope(scope, key string) string {
	if key != "" && scope == "" {
		return "content_input"
	}
	return scope
}

type createAgentContentInputTxResult struct {
	agentInput             AgentInputRecord
	contentBlocks          json.RawMessage
	created                bool
	canceledInteractionIDs []uuid.UUID
	artifacts              []artifactstore.ArtifactRecord
}

func admitAgentContentInputTx(
	ctx context.Context,
	unit *agentexecution.Unit,
	qtx *dbsqlc.Queries,
	input CreateAgentContentInputInput,
	contentBlocks []CreateContentBlockInput,
) (createAgentContentInputTxResult, error) {
	var err error
	input, err = prepareCreateAgentContentInput(input)
	if err != nil {
		return createAgentContentInputTxResult{}, err
	}
	tx := unit.DB()
	h, err := lockExecution(ctx, unit, input.ProjectID, input.AgentID, false, uuid.Nil)
	if err != nil {
		return createAgentContentInputTxResult{}, fmt.Errorf("lock agent for content input: %w", err)
	}
	if input.IdempotencyKey != "" {
		existingInput, found, err := loadAgentInputByIdempotencyMaybeTx(
			ctx,
			tx,
			input.ProjectID,
			input.AgentID,
			input.IdempotencyScope,
			input.IdempotencyKey,
		)
		if err != nil {
			return createAgentContentInputTxResult{}, err
		}
		if found {
			existingContentBlocksByInput, err := agentInputContentBlocks(
				ctx,
				qtx,
				existingInput.ProjectID,
				existingInput.AgentID,
				[]uuid.UUID{existingInput.ID},
			)
			if err != nil {
				return createAgentContentInputTxResult{}, err
			}
			return createAgentContentInputTxResult{
				agentInput:    existingInput,
				contentBlocks: existingContentBlocksByInput[existingInput.ID],
			}, nil
		}
	}
	if input.CronTriggered {
		if err := requireCronTriggerWorkAllowedTx(ctx, qtx, dbsqlc.CronTriggerManagedWorkDeniedParams{
			ProjectID: input.ProjectID, AgentID: &input.AgentID,
		}); err != nil {
			return createAgentContentInputTxResult{}, err
		}
	}
	if input.SourceScheduledFor != nil && input.MaxScheduledDelay > 0 {
		// The transaction clock predates the wait for the agent lock.
		now, err := qtx.DBStatementNow(ctx)
		if err != nil {
			return createAgentContentInputTxResult{}, fmt.Errorf("read database time: %w", err)
		}
		if !input.SourceScheduledFor.After(now) {
			return createAgentContentInputTxResult{}, storeerr.InvalidRequest(
				errors.New("scheduled_for must be in the future"))
		}
		if input.SourceScheduledFor.After(now.Add(input.MaxScheduledDelay)) {
			return createAgentContentInputTxResult{}, storeerr.InvalidRequest(fmt.Errorf(
				"scheduled_for must be at most %s in the future", scheduledDelayLabel(input.MaxScheduledDelay)))
		}
	}
	state, err := h.AgentState(ctx)
	if err != nil {
		return createAgentContentInputTxResult{}, err
	}
	if state == agentexecution.AgentArchived {
		return createAgentContentInputTxResult{}, fmt.Errorf("agent is archived: %w", storeerr.ErrStateTransitionConflict)
	}
	return createAgentContentInputTx(ctx, unit, qtx, input, contentBlocks, true)
}

func (s *Store) loadReplayedAgentContentInput(
	ctx context.Context,
	projectID, agentID, inputID uuid.UUID,
) (AgentInputRecord, json.RawMessage, bool, error) {
	row, err := s.q.GetAgentInput(ctx, dbsqlc.GetAgentInputParams{
		ProjectID: projectID,
		AgentID:   agentID,
		ID:        inputID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentInputRecord{}, nil, false, storeerr.ErrNotFound
	}
	if err != nil {
		return AgentInputRecord{}, nil, false, fmt.Errorf("load replayed agent input: %w", err)
	}
	existingInput := agentInputRecordFromGetSQLC(row)
	contentBlocksByInput, err := agentInputContentBlocks(
		ctx,
		s.q,
		existingInput.ProjectID,
		existingInput.AgentID,
		[]uuid.UUID{existingInput.ID},
	)
	if err != nil {
		return AgentInputRecord{}, nil, false, err
	}
	return existingInput, contentBlocksByInput[existingInput.ID], false, nil
}

func createAgentContentInputTx(
	ctx context.Context,
	unit *agentexecution.Unit,
	qtx *dbsqlc.Queries,
	input CreateAgentContentInputInput,
	contentBlocks []CreateContentBlockInput,
	idempotencyChecked bool,
) (createAgentContentInputTxResult, error) {
	if input.IntegrationTargetID != uuid.Nil {
		target, err := qtx.GetInteractionDestinationTarget(ctx, dbsqlc.GetInteractionDestinationTargetParams{
			ProjectID: input.ProjectID, AgentID: input.AgentID, TargetID: input.IntegrationTargetID,
		})
		if err != nil {
			return createAgentContentInputTxResult{}, err
		}
		if target.IntegrationState != string(integrationstore.IntegrationStateActive) {
			return createAgentContentInputTxResult{}, storeerr.ErrUnauthorized
		}
	}
	h, err := unit.Handle(input.ProjectID, input.AgentID)
	if err != nil {
		return createAgentContentInputTxResult{}, err
	}
	parts, err := executionContent(contentBlocks)
	if err != nil {
		return createAgentContentInputTxResult{}, err
	}
	capacityChecked := false
	stateVerified := false
	if idempotencyChecked || input.IdempotencyKey == "" {
		state, err := h.AgentState(ctx)
		if err != nil {
			return createAgentContentInputTxResult{}, err
		}
		if state != agentexecution.AgentActive {
			return createAgentContentInputTxResult{}, fmt.Errorf("agent is archived: %w", storeerr.ErrStateTransitionConflict)
		}
		stateVerified = true
		if err := validateActorParams(input.ProjectID, input.Actor); err != nil {
			return createAgentContentInputTxResult{}, err
		}
		if err := artifactstore.ValidatePreparedArtifacts(
			input.ProjectID, input.AgentID, input.PreparedArtifacts,
		); err != nil {
			return createAgentContentInputTxResult{}, err
		}
		if err := agentexecution.ValidateObjectJSON(input.Metadata); err != nil {
			return createAgentContentInputTxResult{}, err
		}
		if err := h.CheckContentCapacity(ctx, input.SourceScheduledFor != nil); err != nil {
			return createAgentContentInputTxResult{}, err
		}
		capacityChecked = true
	}
	actorID, err := resolveActorWithOrgTx(
		ctx,
		qtx,
		input.ProjectID,
		h.OrgID(),
		input.Actor,
	)
	if err != nil {
		return createAgentContentInputTxResult{}, err
	}
	if len(input.PreparedArtifacts) > 0 && !stateVerified {
		state, err := h.AgentState(ctx)
		if err != nil {
			return createAgentContentInputTxResult{}, err
		}
		if state != agentexecution.AgentActive {
			return createAgentContentInputTxResult{}, fmt.Errorf("agent is archived: %w", storeerr.ErrStateTransitionConflict)
		}
	}
	artifacts, err := artifactstore.InsertPreparedArtifactsLockedTx(ctx,
		unit.DB(),
		input.ProjectID,
		input.AgentID,
		input.PreparedArtifacts)
	if err != nil {
		return createAgentContentInputTxResult{}, err
	}
	received, err := h.ReceiveContent(ctx, agentexecution.ReceiveContentInput{
		SkipIdempotencyCheck: idempotencyChecked,
		SkipCapacityCheck:    capacityChecked,
		ActorID:              actorID, IntegrationTargetID: input.IntegrationTargetID,
		DeliveryMode: string(input.DeliveryMode), IdempotencyScope: input.IdempotencyScope,
		IdempotencyKey: input.IdempotencyKey, Metadata: input.Metadata, Content: parts,
		SourceScheduledFor: input.SourceScheduledFor,
		SourceLinkKind:     input.sourceLinkKind,
		SourceToolCallID:   input.sourceToolCallID,
		// A malformed traceparent is ignored, as its specification requires.
		TraceParent: oteltrace.NormalizeTraceParent(input.TraceParent),
	})
	if err != nil {
		return createAgentContentInputTxResult{}, err
	}
	row, err := qtx.GetAgentInput(
		ctx,
		dbsqlc.GetAgentInputParams{ProjectID: input.ProjectID, AgentID: input.AgentID, ID: received.ID},
	)
	if err != nil {
		return createAgentContentInputTxResult{}, err
	}
	result := createAgentContentInputTxResult{agentInput: agentInputRecordFromGetSQLC(row),
		contentBlocks: input.ContentBlocks, created: true, artifacts: artifacts}
	if input.CancelOpenInteractions {
		result.canceledInteractionIDs, err = h.SupersedeInteractions(ctx, received.ID)
	}
	return result, err
}

func agentInputContentBlocks(
	ctx context.Context,
	q *dbsqlc.Queries,
	projectID, agentID uuid.UUID,
	inputIDs []uuid.UUID,
) (map[uuid.UUID]json.RawMessage, error) {
	contentBlocks := make(map[uuid.UUID]json.RawMessage, len(inputIDs))
	if len(inputIDs) == 0 {
		return contentBlocks, nil
	}
	rows, err := q.ListContentBlocksForAgentInputs(ctx, dbsqlc.ListContentBlocksForAgentInputsParams{
		ProjectID:     projectID,
		AgentID:       agentID,
		AgentInputIds: inputIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("list agent input content blocks: %w", err)
	}
	blocksByInput := make(map[uuid.UUID][]CreateContentBlockInput, len(inputIDs))
	for _, row := range rows {
		metadata, err := resourcemeta.FromJSON(row.Metadata)
		if err != nil {
			return nil, fmt.Errorf("decode agent input content block metadata: %w", err)
		}
		block := CreateContentBlockInput{
			Ordinal:     row.Ordinal,
			BlockKind:   ContentBlockKind(row.BlockKind),
			TextContent: row.TextContent,
			Metadata:    metadata,
		}
		if row.ArtifactID != nil {
			block.ArtifactID = *row.ArtifactID
		}
		inputID := *row.OwnerAgentInputID
		blocksByInput[inputID] = append(blocksByInput[inputID], block)
	}
	for _, inputID := range inputIDs {
		body, err := marshalAgentInputContentBlocks(blocksByInput[inputID])
		if err != nil {
			return nil, fmt.Errorf("marshal agent input content parts: %w", err)
		}
		contentBlocks[inputID] = body
	}
	return contentBlocks, nil
}

type CreateAgentContentInputInput struct {
	PreparedArtifacts      []artifactstore.PreparedArtifact `json:"-"`
	ProjectID              uuid.UUID                        `json:"project_id,omitempty"`
	AgentID                uuid.UUID                        `json:"agent_id,omitempty"`
	Actor                  *ActorParams                     `json:"actor,omitempty"`
	IntegrationTargetID    uuid.UUID                        `json:"integration_target_id,omitempty"`
	Origin                 *AgentInputOrigin                `json:"origin,omitempty"`
	ContentBlocks          json.RawMessage                  `json:"content_blocks"`
	Metadata               json.RawMessage                  `json:"metadata,omitempty"`
	DeliveryMode           AgentInputDeliveryMode           `json:"delivery_mode,omitempty"`
	IdempotencyScope       string                           `json:"idempotency_scope,omitempty"`
	IdempotencyKey         string                           `json:"idempotency_key,omitempty"`
	CancelOpenInteractions bool                             `json:"cancel_open_interactions,omitempty"`
	SourceScheduledFor     *time.Time                       `json:"scheduled_for,omitempty"`
	MaxScheduledDelay      time.Duration                    `json:"-"`
	CronTriggered          bool                             `json:"-"`
	// TraceParent is the W3C traceparent of the request that sent the input.
	// The turn the input opens joins that trace.
	TraceParent      string `json:"-"`
	sourceLinkKind   string
	sourceToolCallID uuid.UUID
}

func scheduledDelayLabel(delay time.Duration) string {
	if delay >= 48*time.Hour && delay%(24*time.Hour) == 0 {
		return fmt.Sprintf("%d days", delay/(24*time.Hour))
	}
	return fmt.Sprintf("%d hours", int(delay.Hours()))
}
