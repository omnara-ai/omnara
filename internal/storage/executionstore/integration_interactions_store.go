package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
)

func (s *Store) GetInteractionSelection(
	ctx context.Context,
	projectID, agentID uuid.UUID,
) (InteractionSelection, error) {
	row, err := s.q.GetInteractionSelection(
		ctx,
		dbsqlc.GetInteractionSelectionParams{ProjectID: projectID, AgentID: agentID},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return InteractionSelection{}, storeerr.ErrNotFound
	}
	return interactionSelectionFromRow(row), err
}

func (s *Store) ReconcileInteractionSelectionInUnit(
	ctx context.Context,
	unit *agentexecution.Unit,
	projectID, agentID uuid.UUID,
) (InteractionSelection, error) {
	h, err := lockExecution(ctx, unit, projectID, agentID, false, uuid.Nil)
	if err != nil {
		return InteractionSelection{}, err
	}
	selection, destination, err := loadSelectedInteractionDestinationTx(ctx, unit.DB(), projectID, agentID)
	if err != nil || selection.HandlerKey == "" || destination != nil {
		return selection, err
	}
	_, err = h.SetInteractionTarget(ctx, uuid.Nil, "", selection.AutoSelect)
	return InteractionSelection{AutoSelect: selection.AutoSelect}, err
}

func (r *ToolCallReader) ListInteractionHandlers(
	ctx context.Context,
	offset int,
	limit int,
) (agentconfig.InteractionHandlerPage, error) {
	t := r.transaction
	return listInteractionHandlers(ctx, t.tx, t.input.ProjectID, t.input.AgentID, offset, limit)
}

func listInteractionHandlers(
	ctx context.Context,
	tx dbsqlc.DBTX,
	projectID, agentID uuid.UUID,
	offset int,
	limit int,
) (agentconfig.InteractionHandlerPage, error) {
	q := dbsqlc.New(tx)
	if _, err := agentconfig.ListInteractionHandlers(nil, nil, offset, limit); err != nil {
		return agentconfig.InteractionHandlerPage{}, storeerr.InvalidRequest(err)
	}
	selection, handlers, err := loadInteractionHandlers(ctx, q, projectID, agentID)
	if err != nil {
		return agentconfig.InteractionHandlerPage{}, err
	}
	entries := make(map[string]agentconfig.InteractionHandlerEntry, len(handlers))
	var current *agentconfig.HandlerSelection
	for key, handler := range handlers {
		destination, err := resolveInteractionHandlerDestination(ctx, tx, projectID, agentID, key, handler)
		if err != nil {
			return agentconfig.InteractionHandlerPage{}, err
		}
		if destination == nil {
			continue
		}
		scope, err := integrationdefinition.ParseConversation(
			handler.definition.Provider,
			destination.Address.Kind,
			destination.Address.Ref,
		)
		if err != nil {
			return agentconfig.InteractionHandlerPage{}, err
		}
		conversation, err := scope.ConversationJSON()
		if err != nil {
			return agentconfig.InteractionHandlerPage{}, err
		}
		entries[key] = agentconfig.InteractionHandlerEntry{
			Description: handler.prepared.Description,
			InputSchema: handler.prepared.InputSchema,
			Destination: conversation,
		}
		if selection.HandlerKey == key && selection.IntegrationTargetID == destination.IntegrationTargetID {
			integrationID, err := publicid.Encode(publicid.KindIntegration, destination.IntegrationID)
			if err != nil {
				return agentconfig.InteractionHandlerPage{}, err
			}
			current = &agentconfig.HandlerSelection{
				Handler:       key,
				IntegrationID: integrationID,
				Args:          json.RawMessage(`{}`),
				Destination:   conversation,
			}
		}
	}
	page, err := agentconfig.ListInteractionHandlers(entries, current, offset, limit)
	page.AutoSelect = selection.AutoSelect
	return page, err
}

type SelectInteractionHandlerInput struct {
	AutoSelect *bool
	HandlerKey string
	Args       json.RawMessage
}

func SetInteractionHandlerForToolCall(
	input SelectInteractionHandlerInput,
	completion ToolCallCompletionBuilder[InteractionSelection],
) ToolCallCommand {
	replay := replayInteractionSelection(input, completion)
	return replayableToolCommand(replay, func(ctx context.Context, t *toolCallTransaction) (any, error) {
		if completion == nil {
			return nil, errors.New("interaction selection completion builder is required")
		}
		selected := InteractionSelection{HandlerKey: input.HandlerKey}
		reader := &ToolCallReader{transaction: t}
		call, err := reader.GetToolCall(ctx)
		if err != nil {
			return nil, err
		}
		original, _, err := reader.RuntimeContract(ctx, call.ModelCallContextID)
		if err != nil {
			return nil, err
		}
		replay := func() (any, error) {
			result, err := completion(selected)
			if err != nil {
				return nil, err
			}
			_, err = t.completeToolCall(ctx, result)
			return nil, err
		}
		if call.State == ToolCallStateCompleted {
			return replay()
		}
		var capability agentconfig.IntegrationCapabilityCompiled
		if selected.HandlerKey != "" {
			var found bool
			capability, found = original.InteractionHandlers[selected.HandlerKey]
			if !found {
				return nil, storeerr.ErrUnauthorized
			}
			project, err := loadProjectTx(ctx, t.q, t.input.ProjectID)
			if err != nil {
				return nil, err
			}
			if err := lifecyclelock.EnterActiveProject(
				ctx,
				t.tx,
				project.OrgID,
				t.input.ProjectID,
			); err != nil {
				return nil, err
			}
			if err := integrationstore.LockIntegrationsTx(
				ctx,
				t.tx,
				t.input.ProjectID,
				[]uuid.UUID{capability.IntegrationID},
			); err != nil {
				return nil, err
			}
		} else {
			if len(input.Args) > 0 &&
				!jsoncanonical.Equal(input.Args, json.RawMessage(`{}`)) {
				return nil, storeerr.InvalidRequest(
					errors.New("dashboard-only selection requires empty args"),
				)
			}
		}
		if err := t.lockOrAcceptExisting(ctx); err != nil {
			return nil, err
		}
		if t.disposition == ToolCallDispositionCompleted {
			return replay()
		}
		previous, current, err := loadInteractionContract(ctx, t.q, t.input.ProjectID, t.input.AgentID)
		if err != nil {
			return nil, err
		}
		if !interactionSelectionToolAuthorized(original, current) {
			return nil, storeerr.ErrUnauthorized
		}
		if selected.HandlerKey != "" {
			handlers, err := prepareInteractionHandlers(
				ctx,
				t.q,
				t.input.ProjectID,
				map[string]agentconfig.IntegrationCapabilityCompiled{selected.HandlerKey: capability},
			)
			if err != nil {
				return nil, err
			}
			handler, ok := handlers[selected.HandlerKey]
			if !ok {
				return nil, storeerr.ErrUnauthorized
			}
			// A replacement handler integration would require an earlier lock class than the held agent lock.
			integrations := map[uuid.UUID]agentconfig.IntegrationResolution{
				handler.prepared.IntegrationID: {
					IntegrationID:   handler.prepared.IntegrationID,
					IntegrationKind: handler.definition.IntegrationKind,
				},
			}
			_, err = agentconfig.ResolveInteractionHandlerAuthority(
				original,
				current, selected.HandlerKey, integrations)
			if err != nil {
				return nil, storeerr.ErrUnauthorized
			}
			if err := validateInteractionObject(input.Args, InteractionDestinationMaxBytes); err != nil {
				return nil, storeerr.InvalidRequest(err)
			}
			if err := handler.definition.InteractionHandler.ValidateArgs(input.Args); err != nil {
				return nil, storeerr.InvalidRequest(err)
			}
			destination, err := resolveInteractionHandlerDestination(
				ctx,
				t.tx,
				t.input.ProjectID,
				t.input.AgentID,
				selected.HandlerKey,
				handler,
			)
			if err != nil {
				return nil, err
			}
			if destination == nil {
				return nil, storeerr.ErrUnauthorized
			}
			selected.IntegrationTargetID = destination.IntegrationTargetID
		}
		selected.AutoSelect = previous.AutoSelect
		if input.AutoSelect != nil {
			selected.AutoSelect = *input.AutoSelect
		}
		h, err := t.unit.Handle(t.input.ProjectID, t.input.AgentID)
		if err != nil {
			return nil, err
		}
		if _, err = h.SetInteractionTarget(ctx,
			selected.IntegrationTargetID,
			selected.HandlerKey,
			selected.AutoSelect); err != nil {
			return nil, err
		}
		result, err := completion(selected)
		if err != nil {
			return nil, err
		}
		if _, err := t.completeToolCall(ctx, result); err != nil {
			return nil, err
		}
		return selected, nil
	})
}

func interactionSelectionToolAuthorized(original, current agentconfig.RuntimeContract) bool {
	for _, before := range original.Tools {
		if before.Name != toolcatalog.ToolNameSetInteractionHandler || before.Type != toolcatalog.ToolTypeBuiltIn {
			continue
		}
		for _, after := range current.Tools {
			if after.Name == before.Name && after.Type == toolcatalog.ToolTypeBuiltIn {
				return after.Permission.Mode != toolpermission.ModeAlwaysDeny &&
					reflect.DeepEqual(before.Permission, after.Permission)
			}
		}
	}
	return false
}

func interactionSelectionFromRow(row dbsqlc.GetInteractionSelectionRow) InteractionSelection {
	return InteractionSelection{
		IntegrationTargetID: storeutil.IDFromPtr(row.InteractionTargetID),
		AutoSelect:          row.InteractionAutoSelect,
		HandlerKey:          row.HandlerKey,
	}
}

func loadInteractionContract(
	ctx context.Context,
	q *dbsqlc.Queries,
	projectID, agentID uuid.UUID,
) (InteractionSelection, agentconfig.RuntimeContract, error) {
	row, err := q.GetInteractionSelection(
		ctx,
		dbsqlc.GetInteractionSelectionParams{ProjectID: projectID, AgentID: agentID},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return InteractionSelection{}, agentconfig.RuntimeContract{}, storeerr.ErrNotFound
	}
	if err != nil {
		return InteractionSelection{}, agentconfig.RuntimeContract{}, err
	}
	contract, err := interactionContractForConfig(ctx, q, projectID, row.CurrentConfigID)
	return interactionSelectionFromRow(row), contract, err
}

func interactionContractForConfig(
	ctx context.Context,
	q *dbsqlc.Queries,
	projectID, configID uuid.UUID,
) (agentconfig.RuntimeContract, error) {
	config, err := loadAgentConfigTx(ctx, q, projectID, configID)
	if err != nil {
		return agentconfig.RuntimeContract{}, err
	}
	return launchableRuntimeContract(config)
}

type resolvedInteractionHandler struct {
	definition integrationdefinition.Definition
	prepared   agentconfig.PreparedIntegrationInteractionHandler
}

func loadInteractionHandlers(
	ctx context.Context,
	q *dbsqlc.Queries,
	projectID, agentID uuid.UUID,
) (InteractionSelection, map[string]resolvedInteractionHandler, error) {
	selection, contract, err := loadInteractionContract(ctx, q, projectID, agentID)
	if err != nil {
		return InteractionSelection{}, nil, err
	}
	handlers, err := prepareInteractionHandlers(ctx, q, projectID, contract.InteractionHandlers)
	return selection, handlers, err
}

func prepareInteractionHandlers(
	ctx context.Context,
	q *dbsqlc.Queries,
	projectID uuid.UUID,
	configured map[string]agentconfig.IntegrationCapabilityCompiled,
) (map[string]resolvedInteractionHandler, error) {
	result := map[string]resolvedInteractionHandler{}
	if len(configured) == 0 {
		return result, nil
	}
	ids := make([]uuid.UUID, 0, len(configured))
	for _, capability := range configured {
		ids = append(ids, capability.IntegrationID)
	}
	rows, err := q.ListIntegrationMetadataByIDs(ctx, dbsqlc.ListIntegrationMetadataByIDsParams{
		ProjectID: projectID, Ids: ids,
	})
	if err != nil {
		return nil, err
	}
	handlers := make(map[uuid.UUID]resolvedInteractionHandler, len(rows))
	for _, integration := range rows {
		if integration.DeletedAt != nil || integration.State != string(integrationstore.IntegrationStateActive) {
			continue
		}
		definition, ok := integrationdefinition.Lookup(
			integrationdefinition.Kind(integration.IntegrationKind),
		)
		if !ok || definition.InteractionHandler == nil {
			continue
		}
		prepared, err := definition.InteractionHandler.Prepare()
		if err != nil {
			continue
		}
		handlers[integration.ID] = resolvedInteractionHandler{
			definition: definition,
			prepared: agentconfig.PreparedIntegrationInteractionHandler{
				IntegrationID:              integration.ID,
				PreparedInteractionHandler: prepared,
			},
		}
	}
	for key, capability := range configured {
		if handler, ok := handlers[capability.IntegrationID]; ok {
			result[key] = handler
		}
	}
	return result, nil
}

func resolveInteractionHandlerDestination(
	ctx context.Context,
	tx dbsqlc.DBTX,
	projectID, agentID uuid.UUID,
	key string,
	handler resolvedInteractionHandler,
) (*InteractionDestination, error) {
	target, found, err := integrationstore.GetAgentIntegrationConversationTargetTx(
		ctx,
		tx,
		projectID,
		agentID,
		handler.prepared.IntegrationID,
	)
	if err != nil || !found {
		return nil, err
	}
	if _, err := integrationdefinition.ParseConversation(
		handler.definition.Provider, target.Address.Kind,
		target.Address.Ref,
	); err != nil {
		return nil, nil //nolint:nilerr,nilnil // An invalid assignment cannot authorize a handler.
	}
	return &InteractionDestination{
		HandlerKey:          key,
		IntegrationID:       handler.prepared.IntegrationID,
		IntegrationKind:     handler.definition.IntegrationKind,
		IntegrationTargetID: target.ID,
		Address:             target.Address,
	}, nil
}

func selectedInteractionDestination(
	ctx context.Context, tx dbsqlc.DBTX, projectID, agentID uuid.UUID,
	selection InteractionSelection, contract agentconfig.RuntimeContract,
) (*InteractionDestination, error) {
	capability, ok := contract.InteractionHandlers[selection.HandlerKey]
	if !ok || selection.IntegrationTargetID == uuid.Nil {
		return nil, nil //nolint:nilnil // Dashboard-only selection.
	}
	handlers, err := prepareInteractionHandlers(ctx, dbsqlc.New(tx), projectID,
		map[string]agentconfig.IntegrationCapabilityCompiled{selection.HandlerKey: capability})
	if err != nil {
		return nil, err
	}
	handler, ok := handlers[selection.HandlerKey]
	if !ok {
		return nil, nil //nolint:nilnil // Handler unavailable.
	}
	destination, err := resolveInteractionHandlerDestination(
		ctx,
		tx,
		projectID,
		agentID,
		selection.HandlerKey,
		handler,
	)
	if err != nil || destination == nil {
		return nil, err
	}
	if destination.IntegrationTargetID != selection.IntegrationTargetID {
		return nil, nil //nolint:nilnil // Selection no longer eligible.
	}
	return destination, nil
}

func loadSelectedInteractionDestinationTx(
	ctx context.Context,
	tx dbsqlc.DBTX,
	projectID, agentID uuid.UUID,
) (InteractionSelection, *InteractionDestination, error) {
	q := dbsqlc.New(tx)
	row, err := q.GetInteractionSelection(ctx, dbsqlc.GetInteractionSelectionParams{
		ProjectID: projectID, AgentID: agentID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return InteractionSelection{}, nil, storeerr.ErrNotFound
	}
	selection := interactionSelectionFromRow(row)
	if err != nil || selection.HandlerKey == "" {
		return selection, nil, err
	}
	contract, err := interactionContractForConfig(ctx, q, projectID, row.CurrentConfigID)
	if err != nil {
		return selection, nil, err
	}
	destination, err := selectedInteractionDestination(
		ctx,
		tx,
		projectID,
		agentID,
		selection,
		contract,
	)
	return selection, destination, err
}

// Taking an integration gate under the held agent lock would invert lock order;
// presentation and callbacks recheck live authority afterward.
func captureInteractionDestinationTx(
	ctx context.Context,
	tx dbsqlc.DBTX,
	projectID, agentID uuid.UUID,
) (json.RawMessage, error) {
	_, destination, err := loadSelectedInteractionDestinationTx(ctx, tx, projectID, agentID)
	if err != nil || destination == nil {
		return nil, err
	}
	raw, err := json.Marshal(destination)
	if err != nil {
		return nil, err
	}
	return raw, validateInteractionObject(raw, InteractionDestinationMaxBytes)
}

type ResolveAgentInteractionFromHandlerInput struct {
	ResolveAgentInteractionInput
	IntegrationID       uuid.UUID
	IntegrationKind     integrationdefinition.Kind
	Address             integrationstore.ConversationAddress
	SourceSetupRevision int64
}

func (s *Store) GetInteractionCallbackIntegrationID(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	// Cross-project routing hint only; callers must verify the callback against the owning integration.
	integrationID, err := s.q.GetInteractionCallbackIntegrationID(
		ctx,
		dbsqlc.GetInteractionCallbackIntegrationIDParams{
			ID: id,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, storeerr.ErrNotFound
	}
	return integrationID, err
}

func (s *Store) GetInteractionForHandlerCallback(
	ctx context.Context, projectID, integrationID, id uuid.UUID,
) (AgentInteractionRecord, error) {
	agentID, err := s.q.GetInteractionCallbackAgent(ctx, dbsqlc.GetInteractionCallbackAgentParams{
		ProjectID: projectID, InteractionID: id, IntegrationID: integrationID.String(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentInteractionRecord{}, storeerr.ErrNotFound
	}
	if err != nil {
		return AgentInteractionRecord{}, err
	}
	record, found, err := s.GetAgentInteraction(ctx, projectID, agentID, id)
	if err == nil && !found {
		err = storeerr.ErrNotFound
	}
	return record, err
}

func (s *Store) ResolveAgentInteractionFromHandler(
	ctx context.Context, input ResolveAgentInteractionFromHandlerInput,
) (AgentInteractionRecord, error) {
	return agentexecution.Retry(ctx,
		"resolve_agent_interaction_from_handler",
		func(ctx context.Context) (AgentInteractionRecord, error) {
			unit, err := s.cell.Begin(ctx)
			if err != nil {
				return AgentInteractionRecord{}, err
			}
			defer func() { _ = unit.Rollback(ctx) }()
			tx := unit.DB()
			_, destination, err := lockAuthorizedInteractionDestination(
				ctx,
				unit,
				input.ProjectID,
				input.AgentID,
				input.ID,
			)
			if err != nil {
				return AgentInteractionRecord{}, err
			}
			integration, err := s.integrations.GetIntegrationByIDTx(ctx, tx, destination.IntegrationID)
			if err != nil {
				return AgentInteractionRecord{}, err
			}
			if integration.ProjectID != input.ProjectID ||
				(input.SourceSetupRevision != 0 && integration.SetupRevision != input.SourceSetupRevision) {
				return AgentInteractionRecord{}, storeerr.ErrUnauthorized
			}
			if destination.IntegrationID != input.IntegrationID ||
				destination.IntegrationKind != input.IntegrationKind ||
				destination.Address != input.Address ||
				(input.IntegrationTargetID != uuid.Nil && input.IntegrationTargetID != destination.IntegrationTargetID) {
				return AgentInteractionRecord{}, storeerr.ErrUnauthorized
			}
			if err := validateIntegrationInputActor(integration, input.Actor); err != nil {
				return AgentInteractionRecord{}, err
			}
			record, err := resolveExecutionInteraction(
				ctx,
				unit,
				input.ResolveAgentInteractionInput,
			)
			if err != nil {
				return AgentInteractionRecord{}, err
			}
			if err := unit.Commit(ctx, "resolve interaction from handler"); err != nil {
				if resolved, resolveErr := s.resolveInteractionCommit(ctx, record, err); resolved {
					return record, nil
				} else {
					return AgentInteractionRecord{}, resolveErr
				}
			}
			return record, nil
		})
}

func (s *Store) GetAgentInteractionForPresentation(
	ctx context.Context, projectID, agentID, id uuid.UUID,
) (AgentInteractionRecord, error) {
	return agentexecution.Retry(ctx,
		"get_agent_interaction_for_presentation",
		func(ctx context.Context) (AgentInteractionRecord, error) {
			unit, err := s.cell.Begin(ctx)
			if err != nil {
				return AgentInteractionRecord{}, err
			}
			defer func() { _ = unit.Rollback(ctx) }()
			record, _, err := lockAuthorizedInteractionDestination(ctx, unit, projectID, agentID, id)
			return record, err
		})
}

func lockAuthorizedInteractionDestination(
	ctx context.Context, unit *agentexecution.Unit, projectID, agentID, id uuid.UUID,
) (AgentInteractionRecord, *InteractionDestination, error) {
	tx := unit.DB()
	q := dbsqlc.New(tx)
	params := dbsqlc.GetAgentInteractionParams{ProjectID: projectID, AgentID: agentID, ID: id}
	row, err := q.GetAgentInteraction(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentInteractionRecord{}, nil, storeerr.ErrNotFound
	}
	if err != nil {
		return AgentInteractionRecord{}, nil, err
	}
	destination, err := agentInteractionRecordFromSQLC(row).CapturedDestination()
	if err != nil {
		return AgentInteractionRecord{}, nil, err
	}
	if destination == nil {
		return AgentInteractionRecord{}, nil, storeerr.ErrUnauthorized
	}
	project, err := loadProjectTx(ctx, q, projectID)
	if err != nil {
		return AgentInteractionRecord{}, nil, err
	}
	if err := lifecyclelock.EnterActiveProject(ctx, tx, project.OrgID, projectID); err != nil {
		return AgentInteractionRecord{}, nil, err
	}
	if err := q.LockIntegrationLifecycleShared(ctx, dbsqlc.LockIntegrationLifecycleSharedParams{
		IntegrationID: destination.IntegrationID,
	}); err != nil {
		return AgentInteractionRecord{}, nil, err
	}
	if err := integrationstore.LockIntegrationCredentialAccessTx(
		ctx, tx, projectID, destination.IntegrationID,
	); err != nil {
		return AgentInteractionRecord{}, nil, err
	}
	if _, err := lockExecution(ctx, unit, projectID, agentID, false, uuid.Nil); err != nil {
		return AgentInteractionRecord{}, nil, err
	}
	_, contract, err := loadInteractionContract(ctx, q, projectID, agentID)
	if err != nil {
		return AgentInteractionRecord{}, nil, err
	}
	selection := InteractionSelection{
		IntegrationTargetID: destination.IntegrationTargetID,
		HandlerKey:          destination.HandlerKey,
	}
	current, err := selectedInteractionDestination(ctx, tx, projectID, agentID, selection, contract)
	if err != nil {
		return AgentInteractionRecord{}, nil, err
	}
	if current == nil || *current != *destination {
		return AgentInteractionRecord{}, nil, storeerr.ErrUnauthorized
	}
	row, err = q.GetAgentInteraction(ctx, params)
	return agentInteractionRecordFromSQLC(row), destination, err
}

type RecordInteractionPresentationReceiptInput struct {
	ProjectID, AgentID, ID uuid.UUID
	Destination            InteractionDestination
	Receipt                json.RawMessage
}

func (s *Store) RecordInteractionPresentationReceipt(
	ctx context.Context, input RecordInteractionPresentationReceiptInput,
) (AgentInteractionRecord, error) {
	if err := input.Destination.validate(); err != nil {
		return AgentInteractionRecord{}, storeerr.InvalidRequest(err)
	}
	if err := validateInteractionObject(input.Receipt, InteractionReceiptMaxBytes); err != nil {
		return AgentInteractionRecord{}, storeerr.InvalidRequest(err)
	}
	return agentexecution.Retry(ctx,
		"record_interaction_presentation_receipt",
		func(ctx context.Context) (AgentInteractionRecord, error) {
			unit, err := s.cell.Begin(ctx)
			if err != nil {
				return AgentInteractionRecord{}, err
			}
			defer func() { _ = unit.Rollback(ctx) }()
			tx := unit.DB()
			q := dbsqlc.New(tx)
			if _, err := lockExecution(ctx, unit, input.ProjectID, input.AgentID, false, uuid.Nil); err != nil {
				return AgentInteractionRecord{}, err
			}
			params := dbsqlc.GetAgentInteractionParams{
				ProjectID: input.ProjectID,
				AgentID:   input.AgentID,
				ID:        input.ID,
			}
			row, err := q.GetAgentInteraction(ctx, params)
			if errors.Is(err, pgx.ErrNoRows) {
				return AgentInteractionRecord{}, storeerr.ErrNotFound
			}
			if err != nil {
				return AgentInteractionRecord{}, err
			}
			record := agentInteractionRecordFromSQLC(row)
			destination, err := record.CapturedDestination()
			if err != nil {
				return AgentInteractionRecord{}, err
			}
			if destination == nil || *destination != input.Destination {
				return AgentInteractionRecord{}, storeerr.ErrUnauthorized
			}
			if len(record.PresentationReceipt) != 0 {
				if !sameJSON(record.PresentationReceipt, input.Receipt) {
					return AgentInteractionRecord{}, storeerr.ErrIdempotencyConflict
				}
				return record, nil
			}
			h, err := unit.Handle(input.ProjectID, input.AgentID)
			if err != nil {
				return AgentInteractionRecord{}, err
			}
			if _, err = h.RecordPresentation(ctx, input.ID, record.Destination, input.Receipt); err != nil {
				return AgentInteractionRecord{}, err
			}
			row, err = q.GetAgentInteraction(ctx, params)
			if err != nil {
				return AgentInteractionRecord{}, err
			}
			if err := unit.Commit(ctx, "RecordInteractionPresentationReceipt"); err != nil {
				return AgentInteractionRecord{}, err
			}
			return agentInteractionRecordFromSQLC(row), nil
		})
}

func interactionSelectionForOrigin(
	ctx context.Context,
	tx dbsqlc.DBTX,
	projectID, agentID, configID, originTargetID uuid.UUID,
) (InteractionSelection, error) {
	q := dbsqlc.New(tx)
	selection := InteractionSelection{AutoSelect: true}
	if originTargetID == uuid.Nil {
		return selection, nil
	}
	contract, err := interactionContractForConfig(ctx, q, projectID, configID)
	if err != nil {
		return InteractionSelection{}, err
	}
	handlers, err := prepareInteractionHandlers(ctx, q, projectID, contract.InteractionHandlers)
	if err != nil {
		return InteractionSelection{}, err
	}
	if len(handlers) == 0 {
		return selection, nil
	}
	target, err := q.GetInteractionDestinationTarget(
		ctx,
		dbsqlc.GetInteractionDestinationTargetParams{
			ProjectID: projectID,
			AgentID:   agentID,
			TargetID:  originTargetID,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return selection, nil
	}
	if err != nil {
		return InteractionSelection{}, err
	}
	matches := 0
	for key, handler := range handlers {
		if target.IntegrationState != string(integrationstore.IntegrationStateActive) ||
			handler.prepared.IntegrationID != target.IntegrationID {
			continue
		}
		destination, err := resolveInteractionHandlerDestination(ctx, tx, projectID, agentID, key, handler)
		if err != nil {
			return InteractionSelection{}, err
		}
		if destination == nil || destination.IntegrationTargetID != originTargetID {
			continue
		}

		matches++
		selection = InteractionSelection{
			AutoSelect:          true,
			IntegrationTargetID: originTargetID,
			HandlerKey:          key,
		}
	}
	if matches != 1 {
		selection = InteractionSelection{AutoSelect: true}
	}
	return selection, nil
}
