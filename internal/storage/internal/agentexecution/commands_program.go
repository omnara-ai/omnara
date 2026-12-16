package agentexecution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/dbsafe"
	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
)

type ProgramToolPhase uint8

const (
	ProgramToolAuthorize ProgramToolPhase = iota + 1
	ProgramToolExecute
)

const (
	MaxOpenProgramTools    = 128
	MaxProgramToolKeyBytes = 128
)

type ProgramTool struct {
	ID                 uuid.UUID
	ParentID           uuid.UUID
	ProcessID          uuid.UUID
	TurnID             uuid.UUID
	SourceEventID      uuid.UUID
	ModelCallContextID uuid.UUID
	ProviderCallID     string
	Name               string
	Type               string
	Input              json.RawMessage
	CreatedAt          time.Time
	State              string
	ClaimID            uuid.UUID
	ResultID           uuid.UUID
	Outcome            string
	CompletedAt        *time.Time
	// Content holds the result's content parts, as tool call reads present them, when this
	// command completed the call.
	Content json.RawMessage
	Created bool
	Applied bool
}

type ProgramToolRef struct {
	ID        uuid.UUID
	ProcessID uuid.UUID
	ClaimID   uuid.UUID
}

type CreateProgramToolInput struct {
	ProcessID uuid.UUID
	Key       string
	Name      string
	Type      string
	Input     json.RawMessage
}

func programToolRecord(row executiondb.ReadProgramToolRow) ProgramTool {
	return ProgramTool{ID: row.ID, ParentID: storeutil.ValueOrZero(row.ParentToolCallID), ProcessID: row.ProcessID,
		TurnID: row.TurnID, SourceEventID: row.SourceEventID, ModelCallContextID: row.ModelCallContextID,
		ProviderCallID: row.ProviderCallID, Name: row.Name, Type: row.Type, Input: row.Input, CreatedAt: row.CreatedAt,
		State: row.State, ClaimID: storeutil.ValueOrZero(row.ProgramClaimID), ResultID: storeutil.ValueOrZero(row.ResultID),
		Outcome: storeutil.ValueOrZero(row.Outcome), CompletedAt: row.CompletedAt}
}

// programCommand runs a program tool call command, which changes only the agent's tool
// calls, so FOR KEY SHARE on the agent suffices: each command locks the calls it changes.
func programCommand[T any](h *Handle, run func() (T, error)) (result T, err error) {
	if _, err = h.Route(); err != nil {
		return result, err
	}
	if h.identity == nil {
		return result, errors.New("program tool commands require a locked agent")
	}
	defer h.unit.abortOnCommandError(&err)
	return run()
}

// fenceProgram admits a new call only from a live process of an active agent, and holds the
// process until the unit ends. Existing calls outlive their process while the agent is active.
func (h *Handle) fenceProgram(ctx context.Context, processID uuid.UUID) (executiondb.LockProgramProcessRow, error) {
	row, err := executiondb.New().LockProgramProcess(ctx, h.unit.DB(),
		executiondb.LockProgramProcessParams{AgentID: h.route.AgentID, ID: processID})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, storeerr.ErrNotFound
	}
	if err != nil {
		return row, err
	}
	if !row.Live || h.identity.State != "active" {
		return row, storeerr.ErrProcessTerminal
	}
	return row, nil
}

func (h *Handle) programToolOpen() bool {
	return h.identity.State == "active"
}

func programToolAwaitingResult(row executiondb.ReadProgramToolRow) bool {
	return row.Type == toolcatalog.ToolTypeCustom && row.State == "ready"
}

func (h *Handle) programTool(ctx context.Context, id, processID uuid.UUID) (executiondb.ReadProgramToolRow, error) {
	row, err := executiondb.New().ReadProgramTool(ctx, h.unit.DB(),
		executiondb.ReadProgramToolParams{AgentID: h.route.AgentID, ID: id})
	if err == nil && processID != uuid.Nil && row.ProcessID != processID {
		err = pgx.ErrNoRows
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return row, storeerr.ErrNotFound
	}
	return row, err
}

func (h *Handle) programToolByKey(ctx context.Context, key string) (executiondb.ReadProgramToolByKeyRow, error) {
	return executiondb.New().ReadProgramToolByKey(ctx, h.unit.DB(), executiondb.ReadProgramToolByKeyParams{
		AgentID: h.route.AgentID, Key: key})
}

func (h *Handle) fencedProgramTool(ctx context.Context, ref ProgramToolRef) (executiondb.ReadProgramToolRow, error) {
	row, err := h.programTool(ctx, ref.ID, ref.ProcessID)
	if err != nil {
		return row, err
	}
	if !h.programToolOpen() {
		return row, storeerr.ErrProcessTerminal
	}
	return row, nil
}

func (h *Handle) transitionProgramTool(
	ctx context.Context, row executiondb.ReadProgramToolRow, state string, claim uuid.UUID, lease time.Duration,
) error {
	n, err := h.transitionProgramToolRows(ctx, row, state, claim, lease, false)
	if err == nil && n != 1 {
		err = storeerr.ErrStateTransitionConflict
	}
	return err
}

func (h *Handle) transitionProgramToolRows(
	ctx context.Context, row executiondb.ReadProgramToolRow, state string, claim uuid.UUID, lease time.Duration,
	requireLiveClaim bool,
) (int64, error) {
	return executiondb.New().TransitionProgramTool(ctx, h.unit.DB(), executiondb.TransitionProgramToolParams{
		AgentID: h.route.AgentID, ID: row.ID, PreviousState: row.State, PreviousClaimID: row.ProgramClaimID,
		NextState: state, NextClaimID: storeutil.IDFromNil(claim), LeaseMicroseconds: lease.Microseconds(),
		RequireLiveClaim: requireLiveClaim})
}

// programToolClaimedBy reports whether claim holds the call.
func programToolClaimedBy(row executiondb.ReadProgramToolRow, claim uuid.UUID) bool {
	return row.ProgramClaimID != nil && *row.ProgramClaimID == claim
}

// programToolClaimable reports whether a server may claim the call now: it is waiting for
// authorization or for a server to run it, and no live claim holds it.
func programToolClaimable(row executiondb.ReadProgramToolRow) bool {
	if row.ProgramClaimID != nil && !row.ClaimExpired {
		return false
	}
	return row.State == "awaiting_authorization" || (row.State == "ready" && row.Type != toolcatalog.ToolTypeCustom)
}

func (h *Handle) programToolNotification(
	row executiondb.ReadProgramToolRow, state string, interaction *notifications.AgentInteractionUpdate,
) {
	h.unit.Notifications().AddProgramToolCallUpdate(h.route.AgentID, row.ID,
		storeutil.ValueOrZero(row.ParentToolCallID), state, interaction)
}

func (h *Handle) readyProgramToolNotification(
	row executiondb.ReadProgramToolRow, interaction *notifications.AgentInteractionUpdate,
) {
	if row.Type != toolcatalog.ToolTypeCustom {
		h.programToolNotification(row, "ready", interaction)
		return
	}
	h.unit.Notifications().AddReadyCustomToolCallUpdate(h.route.AgentID, row.ID,
		storeutil.ValueOrZero(row.ParentToolCallID), row.Name, row.Input, interaction)
}

func validProgramToolKey(key string) bool {
	return key != "" && len(key) <= MaxProgramToolKeyBytes && dbsafe.Text(key) == nil
}

func (h *Handle) resumeProgramTool(
	ctx context.Context, input CreateProgramToolInput, callInput json.RawMessage,
) (ProgramTool, bool, error) {
	processID, name, toolType := input.ProcessID, input.Name, input.Type
	found, err := h.programToolByKey(ctx, input.Key)
	if errors.Is(err, pgx.ErrNoRows) {
		return ProgramTool{}, false, nil
	}
	if err != nil {
		return ProgramTool{}, false, err
	}
	row := executiondb.ReadProgramToolRow(found)
	if row.Name != name || (toolType != "" && row.Type != toolType) || !equalJSON(row.Input, callInput) {
		return ProgramTool{}, false, storeerr.ErrIdempotencyConflict
	}
	if row.State != "completed" && row.ProcessID != processID {
		reaped, err := h.reapProgramTool(ctx, row)
		if err != nil {
			return ProgramTool{}, false, err
		}
		if reaped {
			if row, err = h.programTool(ctx, row.ID, uuid.Nil); err != nil {
				return ProgramTool{}, false, err
			}
		}
	}
	return programToolRecord(row), true, nil
}

func programToolInput(input CreateProgramToolInput) (json.RawMessage, error) {
	if !validProgramToolKey(input.Key) || input.Name == "" || dbsafe.Text(input.Name) != nil {
		return nil, storeerr.ErrInvalidRequest
	}
	callInput, err := objectJSON(input.Input)
	if err != nil || dbsafe.JSONStrings(callInput) != nil {
		return nil, storeerr.ErrInvalidRequest
	}
	return callInput, nil
}

func (h *Handle) ResumeProgramTool(ctx context.Context, input CreateProgramToolInput) (ProgramTool, bool, error) {
	type resumed struct {
		tool  ProgramTool
		found bool
	}
	result, err := programCommand(h, func() (resumed, error) {
		callInput, err := programToolInput(input)
		if err != nil {
			return resumed{}, err
		}
		if _, err := h.fenceProgram(ctx, input.ProcessID); err != nil {
			return resumed{}, err
		}
		input.Type = ""
		tool, found, err := h.resumeProgramTool(ctx, input, callInput)
		return resumed{tool: tool, found: found}, err
	})
	return result.tool, result.found, err
}

func (h *Handle) CreateProgramTool(ctx context.Context, input CreateProgramToolInput) (ProgramTool, error) {
	return programCommand(h, func() (ProgramTool, error) {
		// The agent's mutation lock serializes creators, so the open call limit holds.
		if err := h.requireMutationLock(); err != nil {
			return ProgramTool{}, err
		}
		if !toolcatalog.Type(input.Type).Valid() {
			return ProgramTool{}, storeerr.ErrInvalidRequest
		}
		callInput, err := programToolInput(input)
		if err != nil {
			return ProgramTool{}, err
		}
		process, err := h.fenceProgram(ctx, input.ProcessID)
		if err != nil {
			return ProgramTool{}, err
		}
		q := executiondb.New()
		existing := func() (ProgramTool, bool, error) {
			return h.resumeProgramTool(ctx, input, callInput)
		}
		if record, found, err := existing(); err != nil || found {
			return record, err
		}
		open, err := q.CountOpenProgramTools(ctx, h.unit.DB(), executiondb.CountOpenProgramToolsParams{
			AgentID: h.route.AgentID})
		if err != nil {
			return ProgramTool{}, err
		}
		if open >= MaxOpenProgramTools {
			return ProgramTool{}, storeerr.ErrProgramToolCallLimitReached
		}
		id, err := uuid.NewV7()
		if err != nil {
			return ProgramTool{}, err
		}
		if _, err = q.InsertProgramTool(ctx, h.unit.DB(), executiondb.InsertProgramToolParams{
			ID: id, AgentID: h.route.AgentID, ParentID: process.ToolCallID, Key: input.Key,
			Name: input.Name, Type: input.Type, Input: callInput,
		}); errors.Is(err, pgx.ErrNoRows) {
			record, found, err := existing()
			if err == nil && !found {
				err = storeerr.ErrStateTransitionConflict
			}
			return record, err
		} else if err != nil {
			return ProgramTool{}, err
		}
		h.unit.Notifications().AddProgramToolCallUpdate(h.route.AgentID, id, process.ToolCallID,
			"awaiting_authorization", nil)
		return ProgramTool{ID: id, ParentID: process.ToolCallID, ProcessID: input.ProcessID,
			State: "awaiting_authorization", Created: true}, nil
	})
}

func (h *Handle) authorizingProgramTool(
	ctx context.Context, ref ProgramToolRef,
) (executiondb.ReadProgramToolRow, error) {
	row, err := h.fencedProgramTool(ctx, ref)
	if err != nil {
		return row, err
	}
	if row.State == "awaiting_authorization" && storeutil.ValueOrZero(row.ProgramClaimID) != ref.ClaimID {
		return row, storeerr.ErrProgramToolCallClaimLost
	}
	return row, nil
}

func (h *Handle) AuthorizeProgramTool(
	ctx context.Context, ref ProgramToolRef, lease time.Duration,
) (ProgramTool, error) {
	return programCommand(h, func() (ProgramTool, error) {
		row, err := h.authorizingProgramTool(ctx, ref)
		if err != nil {
			return ProgramTool{}, err
		}
		switch {
		case row.State == "ready" && programToolClaimedBy(row, ref.ClaimID), programToolAwaitingResult(row):
			return programToolRecord(row), nil
		case row.State != "awaiting_authorization":
			return ProgramTool{}, storeerr.ErrStateTransitionConflict
		}
		if err = h.authorizeProgramTool(ctx, &row, ref.ClaimID, lease); err != nil {
			return ProgramTool{}, err
		}
		tool := programToolRecord(row)
		tool.Applied = true
		return tool, nil
	})
}

// authorizeProgramTool moves a call awaiting authorization to ready and updates row to match.
// A custom call waits for its result with no server holding it. Any other call stays claimed
// by the authorizing server, which runs it next.
func (h *Handle) authorizeProgramTool(
	ctx context.Context, row *executiondb.ReadProgramToolRow, claim uuid.UUID, lease time.Duration,
) error {
	if row.Type == toolcatalog.ToolTypeCustom {
		claim, lease = uuid.Nil, 0
	}
	if err := h.transitionProgramTool(ctx, *row, "ready", claim, lease); err != nil {
		return err
	}
	h.readyProgramToolNotification(*row, nil)
	row.State, row.ProgramClaimID, row.ClaimExpired = "ready", storeutil.IDFromNil(claim), false
	return nil
}

func (h *Handle) OpenProgramPermission(
	ctx context.Context, ref ProgramToolRef, permission toolpermission.Request, destination json.RawMessage,
) (Interaction, error) {
	return programCommand(h, func() (Interaction, error) {
		if err := permission.Validate(); err != nil {
			return Interaction{}, err
		}
		request, err := json.Marshal(permission)
		if err != nil {
			return Interaction{}, err
		}
		row, err := h.authorizingProgramTool(ctx, ref)
		if err != nil {
			return Interaction{}, err
		}
		q := executiondb.New()
		kind := "permission"
		existing, err := q.ReadExecutionInteraction(ctx, h.unit.DB(),
			executiondb.ReadExecutionInteractionParams{AgentID: h.route.AgentID, ToolID: &row.ID, Kind: &kind})
		if err == nil {
			if !equalJSON(existing.Request, request) {
				return Interaction{}, storeerr.ErrIdempotencyConflict
			}
			return interactionRecord(existing), nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return Interaction{}, err
		}
		if row.State != "awaiting_authorization" {
			return Interaction{}, storeerr.ErrStateTransitionConflict
		}
		var target *json.RawMessage
		if len(destination) > 0 {
			if !json.Valid(destination) {
				return Interaction{}, errors.New("invalid interaction destination")
			}
			target = &destination
		}
		id, err := q.InsertExecutionInteraction(ctx, h.unit.DB(), executiondb.InsertExecutionInteractionParams{
			ProjectID: h.route.ProjectID, AgentID: h.route.AgentID, ToolID: row.ID, Kind: kind, Request: request,
			Destination: target})
		if err != nil {
			return Interaction{}, err
		}
		if err = h.transitionProgramTool(ctx, row, "awaiting_permission", uuid.Nil, 0); err != nil {
			return Interaction{}, err
		}
		result := Interaction{ID: id, ToolID: row.ID, Kind: kind, State: "open", Request: request,
			Resolution: json.RawMessage(`{}`), Created: true}
		h.programToolNotification(row, "awaiting_permission", result.notification())
		return result, nil
	})
}

func (h *Handle) ClaimProgramTool(
	ctx context.Context, ref ProgramToolRef, lease time.Duration,
) (ProgramTool, ProgramToolPhase, bool, error) {
	type claimed struct {
		tool  ProgramTool
		phase ProgramToolPhase
		found bool
	}
	result, err := programCommand(h, func() (claimed, error) {
		if ref.ClaimID == uuid.Nil || lease <= 0 {
			return claimed{}, errors.New("program tool claim and lease are required")
		}
		row, err := h.fencedProgramTool(ctx, ref)
		if errors.Is(err, storeerr.ErrProcessTerminal) || errors.Is(err, storeerr.ErrNotFound) {
			return claimed{}, nil
		}
		if err != nil {
			return claimed{}, err
		}
		if !programToolClaimable(row) {
			return claimed{}, nil
		}
		phase := ProgramToolExecute
		if row.State == "awaiting_authorization" {
			phase = ProgramToolAuthorize
		}
		// Claiming leaves the state alone: the call stays ready until its claimant starts
		// running it, so if the claimant stops first, recovery claims the call again once
		// the claim expires instead of failing a call that never ran.
		if err = h.transitionProgramTool(ctx, row, row.State, ref.ClaimID, lease); err != nil {
			return claimed{}, err
		}
		tool := programToolRecord(row)
		tool.ClaimID = ref.ClaimID
		return claimed{tool: tool, phase: phase, found: true}, nil
	})
	if err != nil || !result.found {
		return ProgramTool{}, 0, false, err
	}
	return result.tool, result.phase, true, nil
}

// dispatchProgramTool reads the call a server runs under ref's claim. Given a lease, it first
// authorizes a non-custom call that the claim holds while it awaits authorization, so a call
// the server allows needs no transaction of its own to authorize it.
func (h *Handle) dispatchProgramTool(
	ctx context.Context, ref ProgramToolRef, authorize time.Duration,
) (executiondb.ReadProgramToolRow, ToolDispatch, error) {
	row, err := h.fencedProgramTool(ctx, ref)
	if err != nil {
		return row, 0, err
	}
	if authorize > 0 && row.State == "awaiting_authorization" && row.Type != toolcatalog.ToolTypeCustom {
		if !programToolClaimedBy(row, ref.ClaimID) {
			return row, 0, storeerr.ErrProgramToolCallClaimLost
		}
		if err = h.authorizeProgramTool(ctx, &row, ref.ClaimID, authorize); err != nil {
			return row, 0, err
		}
	}
	switch {
	case row.State == "completed":
		return row, ToolDispatchCompleted, nil
	case row.State != "ready" || row.Type == toolcatalog.ToolTypeCustom:
		return row, 0, storeerr.ErrStateTransitionConflict
	case !programToolClaimedBy(row, ref.ClaimID) || row.ClaimExpired:
		return row, 0, storeerr.ErrProgramToolCallClaimLost
	}
	return row, ToolDispatchReady, nil
}

// DispatchProgramTool reports whether the server holding ref's claim may run the call. A
// positive authorize lease authorizes the call first, as dispatchProgramTool describes.
func (h *Handle) DispatchProgramTool(
	ctx context.Context, ref ProgramToolRef, authorize time.Duration,
) (ToolDispatch, error) {
	return programCommand(h, func() (ToolDispatch, error) {
		_, dispatch, err := h.dispatchProgramTool(ctx, ref, authorize)
		return dispatch, err
	})
}

// StartProgramTool starts running the call under ref's live claim, reading it once. A
// positive authorize lease authorizes the call first, as dispatchProgramTool describes.
func (h *Handle) StartProgramTool(ctx context.Context, ref ProgramToolRef, authorize time.Duration) error {
	_, err := programCommand(h, func() (struct{}, error) {
		row, dispatch, err := h.dispatchProgramTool(ctx, ref, authorize)
		if err != nil {
			return struct{}{}, err
		}
		if dispatch == ToolDispatchCompleted {
			return struct{}{}, storeerr.ErrIdempotencyConflict
		}
		n, err := h.transitionProgramToolRows(ctx, row, "running", ref.ClaimID, 0, true)
		if err != nil {
			return struct{}{}, err
		}
		if n != 1 {
			return struct{}{}, storeerr.ErrProgramToolCallClaimLost
		}
		h.programToolNotification(row, "running", nil)
		return struct{}{}, nil
	})
	return err
}

// FinishProgramTool completes the call its server ran under ref's claim, reading it once. A
// call already completed is returned unapplied. A positive authorize lease authorizes the call
// first, as dispatchProgramTool describes.
func (h *Handle) FinishProgramTool(
	ctx context.Context, ref ProgramToolRef, authorize time.Duration, outcome string, content []Content,
) (ProgramTool, error) {
	return programCommand(h, func() (ProgramTool, error) {
		row, dispatch, err := h.dispatchProgramTool(ctx, ref, authorize)
		if err != nil {
			return ProgramTool{}, err
		}
		if dispatch == ToolDispatchCompleted {
			return programToolRecord(row), nil
		}
		return h.completeProgramTool(ctx, row, outcome, content, nil)
	})
}

func (h *Handle) ReleaseProgramTool(ctx context.Context, ref ProgramToolRef) error {
	_, err := programCommand(h, func() (struct{}, error) {
		row, err := h.fencedProgramTool(ctx, ref)
		if err != nil {
			return struct{}{}, err
		}
		if !programToolClaimedBy(row, ref.ClaimID) {
			return struct{}{}, storeerr.ErrProgramToolCallClaimLost
		}
		next := "ready"
		switch row.State {
		case "ready", "running":
		case "awaiting_authorization":
			next = row.State
		default:
			return struct{}{}, storeerr.ErrProgramToolCallClaimLost
		}
		if err = h.transitionProgramTool(ctx, row, next, uuid.Nil, 0); err != nil {
			return struct{}{}, err
		}
		if row.State == "running" {
			h.readyProgramToolNotification(row, nil)
		}
		return struct{}{}, nil
	})
	return err
}

func (h *Handle) CompleteProgramTool(
	ctx context.Context, ref ProgramToolRef, outcome string, content []Content,
) (ProgramTool, error) {
	return programCommand(h, func() (ProgramTool, error) {
		row, err := h.fencedProgramTool(ctx, ref)
		if err != nil {
			return ProgramTool{}, err
		}
		claimed := storeutil.ValueOrZero(row.ProgramClaimID) == ref.ClaimID
		switch row.State {
		case "completed":
		case "running", "awaiting_authorization", "awaiting_permission", "ready":
			if !claimed {
				return ProgramTool{}, storeerr.ErrProgramToolCallClaimLost
			}
			// A claimed ready call may finish without a separate start, as a model call can.
			executing := row.State == "running" || (row.State == "ready" && row.ProgramClaimID != nil)
			if !executing && outcome == "succeeded" {
				return ProgramTool{}, storeerr.ErrStateTransitionConflict
			}
		default:
			return ProgramTool{}, storeerr.ErrStateTransitionConflict
		}
		return h.completeProgramTool(ctx, row, outcome, content, nil)
	})
}

func (h *Handle) CompleteProgramCustomTool(
	ctx context.Context, id uuid.UUID, outcome string, content []Content,
) (ProgramTool, error) {
	return programCommand(h, func() (ProgramTool, error) {
		row, err := h.programTool(ctx, id, uuid.Nil)
		if err != nil {
			return ProgramTool{}, err
		}
		if row.Type == toolcatalog.ToolTypeCustom && row.State == "completed" {
			return ProgramTool{}, storeerr.ErrToolCallCompleted
		}
		if !programToolAwaitingResult(row) || (outcome != "succeeded" && outcome != "failed") {
			return ProgramTool{}, storeerr.ErrStateTransitionConflict
		}
		return h.completeProgramTool(ctx, row, outcome, content, nil)
	})
}

// closeProgramToolsOfArchivedAgent ends every call commands left open. Canceling the agent
// leaves them alone: a call can outlive the command and the turn that started it.
func (h *Handle) closeProgramToolsOfArchivedAgent(ctx context.Context) error {
	ids, err := executiondb.New().ListOpenProgramTools(ctx, h.unit.DB(),
		executiondb.ListOpenProgramToolsParams{AgentID: h.route.AgentID})
	if err != nil {
		return err
	}
	for _, id := range ids {
		row, err := h.programTool(ctx, id, uuid.Nil)
		if err != nil {
			return err
		}
		if row.State == "completed" {
			continue
		}
		outcome, body, err := programToolStopped(row, "agent_archived",
			"The agent was archived before this call completed.")
		if err != nil {
			return err
		}
		if _, err = h.completeProgramTool(ctx, row, outcome,
			[]Content{{Kind: "structured_data", Data: body}}, nil); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handle) completeProgramTool(
	ctx context.Context,
	row executiondb.ReadProgramToolRow,
	outcome string,
	content []Content,
	interaction *notifications.AgentInteractionUpdate,
) (ProgramTool, error) {
	switch outcome {
	case "succeeded", "failed", "denied", "canceled":
	default:
		return ProgramTool{}, errors.New("invalid tool outcome")
	}
	if row.State == "completed" {
		if storeutil.ValueOrZero(row.Outcome) != outcome {
			return ProgramTool{}, storeerr.ErrIdempotencyConflict
		}
		return programToolRecord(row), nil
	}
	blocks, err := programToolContent(content)
	if err != nil {
		return ProgramTool{}, err
	}
	q := executiondb.New()
	written, err := q.CompleteProgramToolWrite(ctx, h.unit.DB(), executiondb.CompleteProgramToolWriteParams{
		AgentID: h.route.AgentID, ID: row.ID, PreviousState: row.State, PreviousClaimID: row.ProgramClaimID,
		Outcome: outcome, ContentBlocks: blocks})
	if errors.Is(err, pgx.ErrNoRows) {
		return ProgramTool{}, storeerr.ErrStateTransitionConflict
	}
	if err != nil {
		return ProgramTool{}, err
	}
	// Only a call awaiting permission has an open interaction: the transition into that
	// state opens it, and every transition out of it resolves it.
	if row.State == "awaiting_permission" {
		closed, err := q.CloseExecutionToolInteractions(ctx, h.unit.DB(),
			executiondb.CloseExecutionToolInteractionsParams{AgentID: h.route.AgentID, ToolID: row.ID})
		if err != nil {
			return ProgramTool{}, err
		}
		for _, i := range closed {
			interaction = &notifications.AgentInteractionUpdate{ID: i.ID, InteractionKind: i.InteractionKind,
				State: i.State}
		}
	}
	h.programToolNotification(row, "completed", interaction)
	record := programToolRecord(row)
	record.State, record.ClaimID, record.ResultID = "completed", uuid.Nil, written.ID
	record.Outcome, record.CompletedAt, record.Content = outcome, &written.CompletedAt, written.ContentParts
	record.Applied = true
	return record, nil
}

// programToolBlock is a content block as CompleteProgramToolWrite reads it. Structured data
// travels as text so a JSON null value stays a value rather than becoming SQL NULL.
type programToolBlock struct {
	Ordinal        int32           `json:"ordinal"`
	Kind           string          `json:"block_kind"`
	Text           *string         `json:"text_content,omitempty"`
	StructuredData *string         `json:"structured_data,omitempty"`
	ArtifactID     *uuid.UUID      `json:"artifact_id,omitempty"`
	Exclude        bool            `json:"exclude_from_model_context"`
	Metadata       json.RawMessage `json:"metadata"`
}

// programToolContent validates a program call's result content as writeContent does and
// encodes it for CompleteProgramToolWrite. The content never enters the model's context.
func programToolContent(content []Content) (json.RawMessage, error) {
	blocks := make([]programToolBlock, len(content))
	for i, part := range content {
		if (part.Kind != "text" && part.Kind != "structured_data" && part.Kind != "artifact") ||
			part.ToolID != uuid.Nil {
			return nil, errors.New("invalid tool result content")
		}
		if err := dbsafe.Text(part.Text); err != nil {
			return nil, err
		}
		metadata, err := objectJSON(part.Metadata)
		if err != nil {
			return nil, err
		}
		if err := dbsafe.JSONStrings(metadata); err != nil {
			return nil, err
		}
		block := programToolBlock{Ordinal: int32(i), Kind: part.Kind,
			ArtifactID: storeutil.IDFromNil(part.ArtifactID), Exclude: true, Metadata: metadata}
		if part.Kind == "text" {
			block.Text = &part.Text
		}
		if len(part.Data) > 0 {
			if !json.Valid(part.Data) {
				return nil, errors.New("invalid structured content")
			}
			if err := dbsafe.JSONStrings(part.Data); err != nil {
				return nil, err
			}
			data := string(part.Data)
			block.StructuredData = &data
		}
		blocks[i] = block
	}
	return json.Marshal(blocks)
}

func programToolStopped(row executiondb.ReadProgramToolRow, code, message string) (string, json.RawMessage, error) {
	outcome := "canceled"
	if row.State == "running" || programToolAwaitingResult(row) {
		outcome, code = "failed", "outcome_unknown"
		message += " The call had started, so it may or may not have taken effect."
	}
	body, err := json.Marshal(map[string]string{"error_code": code, "message": message})
	return outcome, body, err
}

func (h *Handle) reapProgramTool(ctx context.Context, row executiondb.ReadProgramToolRow) (bool, error) {
	var code, message string
	switch {
	case h.identity.State != "active":
		code, message = "agent_inactive", "The agent is no longer active."
	case row.State == "running" && row.ClaimExpired:
		code, message = "server_lost", "The server running this call stopped before it completed."
	default:
		return false, nil
	}
	outcome, body, err := programToolStopped(row, code, message)
	if err != nil {
		return false, err
	}
	_, err = h.completeProgramTool(ctx, row, outcome, []Content{{Kind: "structured_data", Data: body}}, nil)
	return err == nil, err
}

func (h *Handle) ReapProgramTool(ctx context.Context, id uuid.UUID) (bool, error) {
	return programCommand(h, func() (bool, error) {
		row, err := h.programTool(ctx, id, uuid.Nil)
		if err != nil || row.State == "completed" {
			return false, err
		}
		return h.reapProgramTool(ctx, row)
	})
}

func (h *Handle) resolveProgramInteraction(
	ctx context.Context, row executiondb.ReadExecutionInteractionRow, input ResolveInteractionInput,
) (Interaction, error) {
	return programCommand(h, func() (Interaction, error) {
		var call executiondb.ReadProgramToolRow
		result, recorded, err := h.recordInteractionAnswer(ctx, row, input, func() (err error) {
			if row.InteractionKind != "permission" {
				return storeerr.ErrStateTransitionConflict
			}
			if call, err = h.programTool(ctx, row.ToolCallID, uuid.Nil); err != nil {
				return err
			}
			if !h.programToolOpen() {
				return storeerr.ErrProcessTerminal
			}
			if call.State != "awaiting_permission" {
				return storeerr.ErrStateTransitionConflict
			}
			return nil
		})
		if err != nil || !recorded {
			return result, err
		}
		request, err := toolpermission.ParseRequest(row.Request)
		if err != nil {
			return Interaction{}, err
		}
		answers, err := interactionform.ParseResolution(request.Form, result.Resolution)
		if err != nil {
			return Interaction{}, err
		}
		decision, err := toolpermission.Resolve(request, answers)
		if err != nil {
			return Interaction{}, err
		}
		if decision.Decision == toolpermission.DecisionAllow {
			if call.Type == toolcatalog.ToolTypeCustom {
				outcome, body, allowed, err := h.programCustomToolApprovalHolds(ctx, call, request)
				if err != nil {
					return Interaction{}, err
				}
				if !allowed {
					_, err = h.completeProgramTool(ctx, call, outcome,
						[]Content{{Kind: "structured_data", Data: body}}, result.notification())
					return result, err
				}
			}
			if err = h.transitionProgramTool(ctx, call, "ready", uuid.Nil, 0); err != nil {
				return Interaction{}, err
			}
			h.readyProgramToolNotification(call, result.notification())
			return result, nil
		}
		body, err := json.Marshal(map[string]string{"reason": decision.Reason})
		if err != nil {
			return Interaction{}, err
		}
		_, err = h.completeProgramTool(ctx, call, "denied", []Content{{Kind: "structured_data", Data: body}},
			result.notification())
		return result, err
	})
}

func (h *Handle) programCustomToolApprovalHolds(
	ctx context.Context, call executiondb.ReadProgramToolRow, request toolpermission.Request,
) (string, json.RawMessage, bool, error) {
	cfg, err := executiondb.New().ReadCurrentAgentCompiledConfig(ctx, h.unit.DB(),
		executiondb.ReadCurrentAgentCompiledConfigParams{ProjectID: h.route.ProjectID, AgentID: h.route.AgentID})
	if err != nil {
		return "", nil, false, err
	}
	contract, err := agentconfig.RuntimeContractFromCompiled(cfg.CompiledDefinition, cfg.EffectiveDefinitionHash)
	if err != nil {
		return "", nil, false, err
	}
	var matched *agentconfig.RuntimeTool
	for i := range contract.Tools {
		if contract.Tools[i].Name == call.Name && contract.Tools[i].Type == toolcatalog.ToolTypeCustom {
			matched = &contract.Tools[i]
			break
		}
	}
	if matched == nil || !matched.CodeMode {
		body, err := json.Marshal(map[string]any{
			"error_code": "unsupported",
			"error":      fmt.Sprintf("tool %q is not enabled for this agent config", call.Name),
		})
		return "failed", body, false, err
	}
	selection, err := toolpermission.NormalizeSelection(matched.Permission)
	if err != nil {
		return "", nil, false, fmt.Errorf("tool %q runtime permission: %w", call.Name, err)
	}
	if selection.Mode == toolpermission.ModeAlwaysAllow {
		return "", nil, true, nil
	}
	if selection.Mode != toolpermission.ModeAlwaysDeny &&
		request.Authorization.ToolName == call.Name &&
		request.Permission.Mode == selection.Mode &&
		equalJSON(request.Permission.Parameters, selection.Parameters) {
		return "", nil, true, nil
	}
	body, err := json.Marshal(map[string]string{
		"reason": "The tool's permission changed after this call was approved. Make the call again.",
	})
	return "denied", body, false, err
}

func (c *AgentCell) RenewProgramTool(
	ctx context.Context, agentID uuid.UUID, ref ProgramToolRef, lease time.Duration,
) error {
	if agentID == uuid.Nil || ref.ID == uuid.Nil || ref.ProcessID == uuid.Nil || ref.ClaimID == uuid.Nil || lease <= 0 {
		return errors.New("agent, program tool, process, claim, and lease are required")
	}
	_, err := executiondb.New().RenewProgramToolClaim(ctx, statementDB{c.pool}, executiondb.RenewProgramToolClaimParams{
		AgentID: agentID, ID: ref.ID, ClaimID: &ref.ClaimID, LeaseMicroseconds: lease.Microseconds()})
	if errors.Is(err, pgx.ErrNoRows) {
		return storeerr.ErrProgramToolCallClaimLost
	}
	return err
}

type ReapableProgramTool struct {
	ID             uuid.UUID
	ProjectID      uuid.UUID
	AgentID        uuid.UUID
	ClaimExpiresAt time.Time
}

func (c *AgentCell) ListProgramToolReapable(
	ctx context.Context, after ReapableProgramTool, limit int32,
) ([]ReapableProgramTool, error) {
	rows, err := executiondb.New().ListProgramToolReapable(ctx, statementDB{c.pool},
		executiondb.ListProgramToolReapableParams{
			AfterExpiresAt: after.ClaimExpiresAt, AfterID: after.ID, LimitCount: limit})
	if err != nil {
		return nil, err
	}
	result := make([]ReapableProgramTool, len(rows))
	for i, row := range rows {
		result[i] = ReapableProgramTool{ID: row.ID, ProjectID: row.ProjectID, AgentID: row.AgentID,
			ClaimExpiresAt: row.ClaimExpiresAt}
	}
	return result, nil
}

type RunnableProgramTool struct {
	ID        uuid.UUID
	ProjectID uuid.UUID
	AgentID   uuid.UUID
	ProcessID uuid.UUID
}

func (c *AgentCell) ListProgramToolRunnable(ctx context.Context, limit int32) ([]RunnableProgramTool, error) {
	rows, err := executiondb.New().ListProgramToolRunnable(ctx, statementDB{c.pool},
		executiondb.ListProgramToolRunnableParams{LimitCount: limit})
	if err != nil {
		return nil, err
	}
	result := make([]RunnableProgramTool, len(rows))
	for i, row := range rows {
		result[i] = RunnableProgramTool{ID: row.ID, ProjectID: row.ProjectID, AgentID: row.AgentID,
			ProcessID: row.ProcessID}
	}
	return result, nil
}
