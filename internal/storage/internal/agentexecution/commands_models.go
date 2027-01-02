package agentexecution

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/modelprice"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type PreparedModel struct {
	NoCheckpoints bool
	NoToolResults bool
	Config        *dbsqlc.GetAgentConfigRow
	Record        *dbsqlc.GetModelCallContextRow
	Context       ModelContext
	ConfigID      uuid.UUID
	RevisionID    uuid.UUID
	RuntimeLockID uuid.UUID
	Created       bool
	Claimed       bool
}

type PrepareModelInput struct {
	RuntimeLockID uuid.UUID
	Selected      ModelDecision
}

func (h *Handle) lockRuntimeAuthority(ctx context.Context, id uuid.UUID) error {
	if id == uuid.Nil {
		return storeerr.ErrRuntimeLockInactive
	}
	return h.unit.LockAgentRefs(ctx,
		[]lifecyclelock.AgentRef{{ProjectID: h.route.ProjectID,
			AgentID: h.route.AgentID}},
		&RuntimeAuthority{AgentID: h.route.AgentID, RuntimeLockID: id})
}

func (h *Handle) fenceModelPreparation(
	ctx context.Context, id uuid.UUID,
) (executiondb.FenceModelPreparationRow, error) {
	if err := h.lockRuntimeAuthority(ctx, id); err != nil {
		return executiondb.FenceModelPreparationRow{}, err
	}
	p := newPipeline(h.unit.DB())
	boundary := h.queueModelFence(ctx, p, id)
	if err := p.send(ctx); err != nil {
		return executiondb.FenceModelPreparationRow{}, err
	}
	return *boundary, nil
}

func (h *Handle) queueModelFence(ctx context.Context, p *pipeline, id uuid.UUID) *executiondb.FenceModelPreparationRow {
	rows := executiondb.New().FenceModelPreparation(ctx, p, []executiondb.FenceModelPreparationParams{{
		ProjectID: h.route.ProjectID, AgentID: h.route.AgentID, RuntimeID: id,
	}})
	var boundary executiondb.FenceModelPreparationRow
	queueRowsOr(p, rows, storeerr.ErrRuntimeLockInactive, func(_ int, row executiondb.FenceModelPreparationRow) error {
		boundary = row
		return nil
	})
	return &boundary
}

func (h *Handle) FenceRuntime(ctx context.Context, id uuid.UUID) error {
	if err := h.lockRuntimeAuthority(ctx, id); err != nil {
		return err
	}
	_, err := executiondb.New().FenceExecutionRuntime(ctx, h.unit.DB(), executiondb.FenceExecutionRuntimeParams{
		ProjectID: h.route.ProjectID, AgentID: h.route.AgentID, RuntimeID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return storeerr.ErrRuntimeLockInactive
	}

	return err
}

func attemptRecord(row executiondb.ReadExecutionAttemptRow) PreparedModel {
	return PreparedModel{Context: ModelContext{ID: row.ID, AgentID: row.AgentID, TurnID: row.TurnID,
		Operation:              Operation(row.OperationKind),
		Attempt:                row.AttemptNumber,
		InputEventSequence:     row.InputEventSequence,
		SourceEventSequenceEnd: storeutil.ValueOrZero(row.SourceEventSequenceEnd), State: ContextState(row.State),
		Recovery: RecoveryKind(storeutil.ValueOrZero(row.RecoveryKind)), RetryAt: row.RetryAt,
		Opening: Opening{InputIDs: row.OpeningInputIds, EventSequence: row.OpeningEventSequence}},
		ConfigID: row.AgentConfigID, RevisionID: row.ConfiguredModelRevisionID, RuntimeLockID: row.RuntimeLockID}
}

func sameDecision(a, b ModelDecision) bool {
	return a.Kind == b.Kind &&
		a.Origin == b.Origin &&
		a.TurnID == b.TurnID &&
		a.SourceContextID == b.SourceContextID &&
		a.SourceOutputID == b.SourceOutputID &&
		a.SourceInputID == b.SourceInputID &&
		a.SourceCheckpointID == b.SourceCheckpointID &&
		a.Opening.EventSequence == b.Opening.EventSequence && slices.Equal(a.Opening.InputIDs, b.Opening.InputIDs)
}

func (h *Handle) PrepareModel(ctx context.Context, input PrepareModelInput) (PreparedModel, error) {
	return executeCommand(ctx, h, func(m *executionMutation) (PreparedModel, error) {
		boundary, err := h.fenceModelPreparation(ctx, input.RuntimeLockID)
		if err != nil {
			return PreparedModel{}, err
		}
		return h.prepareFencedModel(ctx, m, boundary, input)
	})
}

func (h *Handle) prepareFencedModel(ctx context.Context, m *executionMutation,
	boundary executiondb.FenceModelPreparationRow, input PrepareModelInput) (PreparedModel, error) {
	q := executiondb.New()
	desired := PreparedModel{ConfigID: boundary.CurrentConfigID, RuntimeLockID: input.RuntimeLockID,
		Context: ModelContext{
			ID:                 uuid.New(),
			AgentID:            h.route.AgentID,
			TurnID:             input.Selected.TurnID,
			Operation:          OperationNormal,
			Attempt:            1,
			InputEventSequence: boundary.Watermark,
			State:              ContextStarted,
			Opening:            input.Selected.Opening,
		}}
	if input.Selected.Kind == ModelResume {
		source, err := q.ReadExecutionAttempt(
			ctx,
			h.unit.DB(),
			executiondb.ReadExecutionAttemptParams{AgentID: h.route.AgentID, ID: input.Selected.SourceContextID},
		)
		if err != nil {
			return PreparedModel{}, err
		}
		desired = attemptRecord(source)
		desired.Context.ID = uuid.New()
		desired.Context.Attempt++
		desired.Context.State = ContextStarted
		desired.Context.Recovery = RecoveryNone
		desired.Context.RetryAt = nil
		desired.RuntimeLockID = input.RuntimeLockID
	}
	if desired.Context.InputEventSequence <= m.head.MaxContextInputSequence {
		id, err := q.LatestExecutionAttempt(
			ctx,
			h.unit.DB(),
			executiondb.LatestExecutionAttemptParams{AgentID: h.route.AgentID,
				Operation: string(desired.Context.Operation),
				Watermark: desired.Context.InputEventSequence,
				SourceEnd: optionalSequence(desired.Context.SourceEventSequenceEnd)},
		)
		if err == nil {
			existing, err := q.ReadExecutionAttempt(
				ctx,
				h.unit.DB(),
				executiondb.ReadExecutionAttemptParams{AgentID: h.route.AgentID, ID: id},
			)
			if err != nil {
				return PreparedModel{}, err
			}
			record := attemptRecord(existing)
			if record.Context.Attempt >= desired.Context.Attempt {
				if record.Context.TurnID != input.Selected.TurnID || record.ConfigID != desired.ConfigID ||
					!slices.Equal(record.Context.Opening.InputIDs, input.Selected.Opening.InputIDs) ||
					record.Context.Opening.EventSequence != input.Selected.Opening.EventSequence {
					return PreparedModel{}, storeerr.ErrIdempotencyConflict
				}
				return record, nil
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return PreparedModel{}, err
		}
	}
	snapshot, err := h.LoadExecution(ctx)
	if err != nil {
		return PreparedModel{}, err
	}
	candidate := snapshot.Selection.Model
	if candidate == nil || !sameDecision(*candidate, input.Selected) || boundary.Started ||
		(input.Selected.Kind == ModelResume && candidate.ReadyAt.After(boundary.DatabaseNow)) {
		return PreparedModel{}, storeerr.ErrAgentNotAdvanceable
	}
	// Check coverage before dispatch, including when a retry reuses an
	// earlier watermark. Completed model tool results are immutable, and
	// only one attempt can be started on an agent at a time.
	if err := snapshot.View.ToolBatch.checkCoverage(desired.Context.InputEventSequence); err != nil {
		return PreparedModel{}, err
	}
	desired.NoCheckpoints = boundary.NoCheckpoints
	desired.NoToolResults = boundary.NoToolResults
	return h.createAttempt(ctx, m, desired, snapshot)
}

func (h *Handle) createAttempt(
	ctx context.Context,
	m *executionMutation,
	desired PreparedModel,
	snapshot ExecutionSnapshot,
) (PreparedModel, error) {
	q := executiondb.New()
	c := cloneModel(desired.Context)
	revision, err := q.CreateExecutionAttempt(
		ctx,
		h.unit.DB(),
		executiondb.CreateExecutionAttemptParams{ID: c.ID, AgentID: h.route.AgentID,
			ProjectID:       h.route.ProjectID,
			TurnID:          c.TurnID,
			Operation:       string(c.Operation),
			Attempt:         c.Attempt,
			ConfigID:        desired.ConfigID,
			RootAgentID:     h.route.RootAgentID,
			Watermark:       c.InputEventSequence,
			SourceEnd:       optionalSequence(c.SourceEventSequenceEnd),
			RuntimeID:       desired.RuntimeLockID,
			OpeningIds:      c.Opening.InputIDs,
			OpeningSequence: c.Opening.EventSequence},
	)
	if err != nil {
		return PreparedModel{}, err
	}
	if revision.AttemptCreatedAt == nil {
		return PreparedModel{}, storeerr.ErrRuntimeLockInactive
	}
	m.head.MaxContextInputSequence = max(m.head.MaxContextInputSequence, c.InputEventSequence)
	if c.Operation == OperationNormal {
		m.head.MaxNormalInputSequence = max(m.head.MaxNormalInputSequence, c.InputEventSequence)
		m.head.NormalContextID = c.ID
		m.head.CompactionContextID = uuid.Nil
		if snapshot.View.Config != nil && snapshot.View.Config.Event.Sequence <= c.InputEventSequence {
			m.head.PendingConfigInputID = uuid.Nil
		}
		if snapshot.View.Checkpoint != nil && snapshot.View.Checkpoint.Event.Sequence <= c.InputEventSequence {
			m.head.PendingCheckpointID = uuid.Nil
		}
		if snapshot.View.OutputLimit != nil && snapshot.View.OutputLimit.Event.Sequence <= c.InputEventSequence {
			m.head.PendingOutputLimitID = uuid.Nil
		}
	} else {
		m.head.CompactionContextID = c.ID
	}
	if c.Operation == OperationNormal {
		snapshot.View.NormalContext = &c
		snapshot.View.CompactionContext = nil
		if m.head.PendingConfigInputID == uuid.Nil {
			snapshot.View.Config = nil
		}
		if m.head.PendingCheckpointID == uuid.Nil {
			snapshot.View.Checkpoint = nil
		}
		if m.head.PendingOutputLimitID == uuid.Nil {
			snapshot.View.OutputLimit = nil
		}
	} else {
		snapshot.View.CompactionContext = &c
	}
	if snapshot.View.Turn != nil && m.head.MaxContextInputSequence >= snapshot.View.Turn.FirstOpeningSequence {
		snapshot.View.Turn.InitialOpening = Opening{}
		snapshot.View.Turn.InitialReadyAt = time.Time{}
	}
	if err := m.updated(snapshot); err != nil {
		return PreparedModel{}, err
	}
	desired.Config = &dbsqlc.GetAgentConfigRow{
		ID: revision.AgentConfigID, OrgID: revision.OrgID, ProjectID: revision.ProjectID,
		ConfiguredModelID: revision.ConfiguredModelID, Source: revision.Source,
		SourceFormat: revision.SourceFormat, SourceHash: revision.SourceHash, CreatedAt: revision.ConfigCreatedAt,
		CompiledDefinition: revision.CompiledDefinition, EffectiveDefinitionHash: revision.EffectiveDefinitionHash,
	}
	desired.RevisionID = revision.CurrentRevisionID
	desired.Created = true
	code, message, err := h.admissionDenial(ctx, q, revision)
	if err != nil {
		return PreparedModel{}, err
	}
	desired.Claimed = code == ""
	if !desired.Claimed {
		_, err := h.terminalFailure(ctx, m, ModelFailure{ContextID: c.ID, RuntimeLockID: desired.RuntimeLockID,
			ErrorKind:    "runtime",
			ErrorCode:    code,
			ErrorMessage: message})
		if err != nil {
			return PreparedModel{}, err
		}
		desired.Context.State = ContextFailed
	} else if c.Operation == OperationNormal {
		// Compaction claims load the canonical record, including any prior
		// excerpt reductions. Only fresh normal attempts have no such history.
		desired.Record = &dbsqlc.GetModelCallContextRow{
			ID: c.ID, OrgID: revision.OrgID, ProjectID: revision.ProjectID, AgentID: h.route.AgentID,
			OperationKind: string(c.Operation), AttemptNumber: c.Attempt, AgentConfigID: desired.ConfigID,
			ConfiguredModelRevisionID: revision.CurrentRevisionID, InputEventSequence: c.InputEventSequence,
			SourceEventSequenceEnd: optionalSequence(c.SourceEventSequenceEnd), RuntimeLockID: desired.RuntimeLockID,
			State: "started", CreatedAt: *revision.AttemptCreatedAt, ErrorDetails: json.RawMessage(`{}`),
		}
	}
	return desired, nil
}

func (h *Handle) admissionDenial(
	ctx context.Context,
	q *executiondb.Queries,
	revision executiondb.CreateExecutionAttemptRow,
) (string, string, error) {
	if !revision.Allowed {
		return storeerr.ManagedWorkAdmissionDeniedCode, storeerr.InsufficientOmnaraCreditsMessage, nil
	}
	if !revision.Budgeted || (revision.Pricing != nil && revision.Pricing.Free()) {
		return "", "", nil
	}
	if !modelprice.CanPrice(h.unit.cell.costEstimator, revision.Pricing, modelprice.Input{
		BaseURL:         revision.BaseUrl,
		APIVariant:      modelprotocol.APIVariant(revision.ApiVariant),
		ConfiguredModel: revision.ProviderModelSlug,
	}) {
		return storeerr.BudgetModelUnpricedCode, storeerr.BudgetModelUnpricedMessage, nil
	}
	reached, err := q.ExecutionBudgetReached(ctx, h.unit.DB(), executiondb.ExecutionBudgetReachedParams{
		OrgID: revision.OrgID, ProjectID: h.route.ProjectID,
		AgentProfileID: revision.RootAgentProfileID, RootAgentID: h.route.RootAgentID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return storeerr.BudgetReachedCode, storeerr.BudgetReachedMessage(reached.Scope, reached.Interval), nil
}

type PrepareNormalInput struct {
	RuntimeLockID   uuid.UUID
	OpeningInputIDs []uuid.UUID
	SourceContextID uuid.UUID
	SourceOutputID  uuid.UUID
}

func (h *Handle) PrepareNormal(ctx context.Context, input PrepareNormalInput) (PreparedModel, error) {
	return executeCommand(ctx, h, func(m *executionMutation) (PreparedModel, error) {
		boundary, err := h.fenceModelPreparation(ctx, input.RuntimeLockID)
		if err != nil {
			return PreparedModel{}, err
		}
		snapshot, err := h.LoadExecution(ctx)
		if err != nil {
			return PreparedModel{}, err
		}
		selected := snapshot.Selection.Model
		if selected == nil {
			governing := snapshot.View.NormalContext
			if governing == nil {
				return PreparedModel{}, storeerr.ErrAgentNotAdvanceable
			}
			selected = &ModelDecision{
				Kind:    ModelStart,
				Origin:  OriginInitial,
				TurnID:  governing.TurnID,
				Opening: governing.Opening,
			}
		}
		if !slices.Equal(selected.Opening.InputIDs, input.OpeningInputIDs) ||
			selected.Kind == ModelResume ||
			(selected.Kind == ModelContinue &&
				(selected.SourceContextID != input.SourceContextID ||
					selected.SourceOutputID != input.SourceOutputID)) ||
			(selected.Kind != ModelContinue &&
				(input.SourceContextID != uuid.Nil ||
					input.SourceOutputID != uuid.Nil)) {
			return PreparedModel{}, storeerr.ErrAgentNotAdvanceable
		}
		prepared, err := h.prepareFencedModel(
			ctx, m, boundary,
			PrepareModelInput{RuntimeLockID: input.RuntimeLockID, Selected: *selected},
		)
		if err != nil {
			return PreparedModel{}, err
		}
		return prepared, nil
	})
}

func (h *Handle) ResumeModel(ctx context.Context, runtimeID, predecessorID uuid.UUID) (PreparedModel, error) {
	return executeCommand(ctx, h, func(m *executionMutation) (PreparedModel, error) {
		boundary, err := h.fenceModelPreparation(ctx, runtimeID)
		if err != nil {
			return PreparedModel{}, err
		}
		q := executiondb.New()
		predecessor, err := q.ReadExecutionAttempt(ctx, h.unit.DB(), executiondb.ReadExecutionAttemptParams{
			AgentID: h.route.AgentID, ID: predecessorID,
		})
		if err != nil {
			return PreparedModel{}, err
		}
		id, err := q.LatestExecutionFrontierContext(ctx, h.unit.DB(), executiondb.LatestExecutionFrontierContextParams{
			AgentID: h.route.AgentID, Operation: predecessor.OperationKind,
			Watermark: predecessor.InputEventSequence,
		})
		if err != nil {
			return PreparedModel{}, err
		}
		latest := predecessor
		if id != predecessor.ID {
			latest, err = q.ReadExecutionAttempt(ctx, h.unit.DB(), executiondb.ReadExecutionAttemptParams{
				AgentID: h.route.AgentID, ID: id,
			})
			if err != nil {
				return PreparedModel{}, err
			}
		}
		snapshot, err := h.LoadExecution(ctx)
		if err != nil {
			return PreparedModel{}, err
		}
		selected := snapshot.Selection.Model
		if selected == nil || selected.Kind != ModelResume || selected.SourceContextID != predecessor.ID {
			return attemptRecord(latest), nil
		}
		if boundary.Started ||
			selected.ReadyAt.After(boundary.DatabaseNow) {
			return attemptRecord(latest), nil
		}
		return h.prepareFencedModel(ctx, m, boundary, PrepareModelInput{RuntimeLockID: runtimeID, Selected: *selected})
	})
}
