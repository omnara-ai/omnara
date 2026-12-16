package agentexecution

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
)

type executionMutation struct {
	orgID uuid.UUID
	// selection is the agent's interaction selection as last read or
	// written by the unit, or nil when unknown.
	selection        *InteractionSelection
	head             ExecutionHead
	insertHead       bool
	dirty            bool
	selectionChanged bool
	loaded           *ExecutionSnapshot
}

func (h *Handle) executionMutation(ctx context.Context) (*executionMutation, error) {
	if _, err := h.Route(); err != nil {
		return nil, err
	}
	if h.mutation != nil {
		return h.mutation, nil
	}
	base, err := executiondb.New().LoadExecutionBase(ctx, h.unit.DB(), executiondb.LoadExecutionBaseParams{
		ProjectID: h.route.ProjectID, AgentID: h.route.AgentID,
	})
	if err != nil {
		return nil, err
	}
	if !base.HeadExists {
		return nil, fmt.Errorf("load execution head: %w", pgx.ErrNoRows)
	}
	m := &executionMutation{head: executionHead(base), orgID: base.OrgID, selection: baseSelection(base)}
	h.mutation = m
	return m, nil
}

func (m *executionMutation) publicationParams(route AgentRoute) executiondb.PublishExecutionParams {
	h := m.head
	return executiondb.PublishExecutionParams{
		AgentID:                 route.AgentID,
		InsertHead:              m.insertHead,
		CurrentTurnID:           storeutil.IDFromNil(h.CurrentTurnID),
		StopSequence:            h.StopSequence,
		MaxNormalInputSequence:  h.MaxNormalInputSequence,
		MaxContextInputSequence: h.MaxContextInputSequence,
		NormalContextID:         storeutil.IDFromNil(h.NormalContextID),
		CompactionContextID:     storeutil.IDFromNil(h.CompactionContextID),
		PendingToolOutputID:     storeutil.IDFromNil(h.PendingToolOutputID),
		PendingOutputLimitID:    storeutil.IDFromNil(h.PendingOutputLimitID),
		PendingConfigInputID:    storeutil.IDFromNil(h.PendingConfigInputID),
		PendingCheckpointID:     storeutil.IDFromNil(h.PendingCheckpointID),
		IncompleteTools:         h.IncompleteTools,
		LogicalReadyAt:          h.LogicalReadyAt,
	}
}

// queuePublication queues the head publication of every changed handle,
// first reloading the facts of handles whose selection is stale.
func (u *Unit) queuePublication(ctx context.Context, writes *pipeline) error {
	var handles []*Handle
	loads := newPipeline(u.DB())
	var facts []*executionFacts
	var reloaded []*Handle
	for _, h := range u.orderedHandles() {
		if h.mutation == nil || !h.mutation.dirty {
			continue
		}
		handles = append(handles, h)
		if h.mutation.loaded == nil && h.mutation.selectionChanged {
			reloaded = append(reloaded, h)
			facts = append(facts, loads.queueFacts(ctx, h.route, h.mutation.head))
		}
	}
	if len(handles) == 0 {
		return nil
	}
	if err := loads.send(ctx); err != nil {
		return err
	}
	for i, h := range reloaded {
		snapshot, err := executionSnapshot(h.route, h.mutation.head, *facts[i])
		if err != nil {
			return err
		}
		h.mutation.head = snapshot.Head
	}
	params := make([]executiondb.PublishExecutionParams, len(handles))
	for i, h := range handles {
		params[i] = h.mutation.publicationParams(h.route)
	}
	queueRows(writes, executiondb.New().PublishExecution(ctx, writes, params), func(i int, agentID uuid.UUID) error {
		if agentID != handles[i].route.AgentID {
			return fmt.Errorf("%w: missing execution head", ErrInvalidState)
		}
		return nil
	})
	return nil
}

func (u *Unit) abortOnCommandError(err *error) {
	if *err != nil {
		u.aborted = true
	}
}

func executeCommand[T any](
	ctx context.Context,
	h *Handle,
	run func(*executionMutation) (T, error),
) (result T, err error) {
	m, err := h.executionMutation(ctx)
	if err != nil {
		return result, err
	}
	defer h.unit.abortOnCommandError(&err)
	return run(m)
}

func (m *executionMutation) changed() {
	m.dirty = true
	m.selectionChanged = true
	m.loaded = nil
}

func (m *executionMutation) selectLoaded() error {
	snapshot := m.loaded
	snapshot.View.StopSequence = m.head.StopSequence
	snapshot.View.MaxNormalInputSequence = m.head.MaxNormalInputSequence
	snapshot.View.MaxContextInputSequence = m.head.MaxContextInputSequence
	selected, err := SelectNext(snapshot.View, snapshot.databaseNow)
	if err != nil {
		return err
	}
	snapshot.Selection = selected
	m.head.IncompleteTools = snapshot.Selection.IncompleteTools
	m.head.LogicalReadyAt = copyPointer(snapshot.Selection.LogicalReadyAt)
	snapshot.Head = m.head
	m.selectionChanged = false
	return nil
}

func (m *executionMutation) updated(snapshot ExecutionSnapshot) error {
	m.dirty = true
	m.loaded = &snapshot
	return m.selectLoaded()
}

func baseSelection(base executiondb.LoadExecutionBaseRow) *InteractionSelection {
	return &InteractionSelection{
		ConfigID: base.CurrentConfigID, IntegrationTargetID: base.InteractionTargetID,
		HandlerKey: base.InteractionHandlerKey, AutoSelect: base.InteractionAutoSelect,
	}
}

// forgetSelection marks the agent's interaction selection unknown after the
// unit writes it.
func (h *Handle) forgetSelection() {
	if h.mutation != nil {
		h.mutation.selection = nil
	}
}
