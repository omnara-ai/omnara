package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
)

type toolAuthority interface {
	ensureActive(context.Context, Executor, Turn) error
	recordedToolCall(context.Context, Executor, Turn, model.ToolCall) (executionstore.ToolCallRecord, error)
	markReady(context.Context, Executor, Turn, uuid.UUID) (executionstore.ToolCallRecord, error)
	openPermission(
		context.Context, Executor, Turn, uuid.UUID, toolpermission.Request,
	) (executionstore.AgentInteractionRecord, error)
	execute(
		context.Context, Executor, Turn, uuid.UUID, executionstore.ToolCallPlan,
	) (executionstore.ExecuteToolCallResult, error)
	complete(
		context.Context, Executor, Turn, uuid.UUID, executionstore.ToolResultOutcome, json.RawMessage,
	) (executionstore.ToolCallRecord, error)
	completeRunning(
		context.Context, Executor, Turn, uuid.UUID, executionstore.ToolResultOutcome, json.RawMessage,
	) (executionstore.ToolCallRecord, error)
	requeue(context.Context, Executor, Turn, uuid.UUID) error
}

func (t Turn) programCall() bool {
	_, ok := t.authority.(programClaimAuthority)
	return ok
}

func (t Turn) toolAuthority() toolAuthority {
	if t.authority == nil {
		return runtimeLockAuthority{}
	}
	return t.authority
}

type runtimeLockAuthority struct{}

func (runtimeLockAuthority) ensureActive(ctx context.Context, e Executor, turn Turn) error {
	return e.Store.Execution().EnsureRuntimeLockActive(ctx, turn.ProjectID, turn.AgentID, turn.RuntimeLockID)
}

func (runtimeLockAuthority) recordedToolCall(
	ctx context.Context, e Executor, turn Turn, call model.ToolCall,
) (executionstore.ToolCallRecord, error) {
	return e.recordedToolCall(ctx, turn, call)
}

func (runtimeLockAuthority) markReady(
	ctx context.Context, e Executor, turn Turn, id uuid.UUID,
) (executionstore.ToolCallRecord, error) {
	return e.Store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
		ProjectID: turn.ProjectID, AgentID: turn.AgentID, ID: id, RuntimeLockID: turn.RuntimeLockID,
	})
}

func (runtimeLockAuthority) openPermission(
	ctx context.Context, e Executor, turn Turn, id uuid.UUID, request toolpermission.Request,
) (executionstore.AgentInteractionRecord, error) {
	return e.Store.Execution().CreatePermissionInteraction(ctx, executionstore.CreatePermissionInteractionInput{
		ProjectID: turn.ProjectID, AgentID: turn.AgentID, ToolCallID: id, RuntimeLockID: turn.RuntimeLockID,
		Request: request,
	})
}

func (runtimeLockAuthority) execute(
	ctx context.Context, e Executor, turn Turn, id uuid.UUID, plan executionstore.ToolCallPlan,
) (executionstore.ExecuteToolCallResult, error) {
	return e.Store.Execution().ExecuteToolCall(ctx, executionstore.ExecuteToolCallInput{
		ProjectID: turn.ProjectID, AgentID: turn.AgentID, ToolCallID: id, RuntimeLockID: turn.RuntimeLockID,
	}, plan)
}

func (runtimeLockAuthority) complete(
	ctx context.Context, e Executor, turn Turn, id uuid.UUID,
	outcome executionstore.ToolResultOutcome, parts json.RawMessage,
) (executionstore.ToolCallRecord, error) {
	return e.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID: turn.ProjectID, AgentID: turn.AgentID, ID: id, Outcome: outcome,
		RuntimeLockID: turn.RuntimeLockID, ResultContentParts: parts,
	})
}

func (runtimeLockAuthority) completeRunning(
	ctx context.Context, e Executor, turn Turn, id uuid.UUID,
	outcome executionstore.ToolResultOutcome, parts json.RawMessage,
) (executionstore.ToolCallRecord, error) {
	return e.Store.Execution().CompleteRuntimeToolCall(ctx, executionstore.CompleteRuntimeToolCallInput{
		ProjectID: turn.ProjectID, AgentID: turn.AgentID, ID: id, RuntimeLockID: turn.RuntimeLockID,
		Outcome: outcome, ResultContentParts: parts,
	})
}

func (runtimeLockAuthority) requeue(ctx context.Context, e Executor, turn Turn, id uuid.UUID) error {
	return e.Store.Execution().RequeueRuntimeToolCall(ctx, executionstore.RequeueRuntimeToolCallInput{
		ProjectID: turn.ProjectID, AgentID: turn.AgentID, ToolCallID: id, RuntimeLockID: turn.RuntimeLockID,
	})
}

type programClaimAuthority struct {
	ref     executionstore.ProgramToolCallRef
	lease   time.Duration
	stopped <-chan struct{}
	started *atomic.Bool
	builtIn bool
	report  *ProgramPhaseReport
}

// Program phase results other than a completed call's outcome.
const (
	ProgramPhaseAwaitingApproval = "awaiting_approval"
	ProgramPhaseAwaitingResult   = "awaiting_result"
	ProgramPhaseRequeued         = "requeued"
	// ProgramPhaseOutcomeUnknown is a failure Omnara recorded because it could not learn
	// whether the tool's action took effect, such as a timeout or a lost MCP response.
	ProgramPhaseOutcomeUnknown = "outcome_unknown"
)

// ProgramPhaseReport is what a claimed program tool call phase committed. The executor fills
// it as the phase's transitions commit, including those an async handler commits after
// RunProgramToolCall returns, so read it once the phase's async execution scope is done. Only
// transitions this phase made are recorded, not ones it found another actor had made.
type ProgramPhaseReport struct {
	mu      sync.Mutex
	result  string
	lost    bool
	failure error
}

// Result is the phase's last committed transition: the call's outcome once completed, or what
// the call waits for next. ok is false when the phase committed none.
func (r *ProgramPhaseReport) Result() (result string, ok bool) {
	if r == nil {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.result, r.result != ""
}

// Lost reports that the phase found its claim, or the process that made the call, no longer
// its to act on, including when a caller went on without that error.
func (r *ProgramPhaseReport) Lost() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lost
}

// Failure is Omnara's own failure to save the phase's result or hand an interrupted call back
// for another run, after any retries. A caller may have joined it with the cancellation that
// interrupted the phase, or returned it from an async handler, so it is noted here at its
// source.
func (r *ProgramPhaseReport) Failure() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failure
}

func (r *ProgramPhaseReport) record(result string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.result = result
}

// markOutcomeUnknown classifies the failure the phase just committed as Omnara's own report
// that the tool's outcome is unknown. It leaves any other result as it is.
func (r *ProgramPhaseReport) markOutcomeUnknown() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.result == string(executionstore.ToolResultOutcomeFailed) {
		r.result = ProgramPhaseOutcomeUnknown
	}
}

func (r *ProgramPhaseReport) authorityError(err error) error {
	err = programAuthorityError(err)
	if r != nil && errors.Is(err, storeerr.ErrRuntimeLockInactive) {
		r.mu.Lock()
		r.lost = true
		r.mu.Unlock()
	}
	return err
}

// failed notes what err holds: Omnara's own failure, or a loss of authority, which it notes as
// lost instead. The cancellation that interrupted the phase is neither.
func (r *ProgramPhaseReport) failed(err error) {
	if r == nil || err == nil {
		return
	}
	failure, lost := programErrorParts(err)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lost = r.lost || lost
	if failure {
		r.failure = errors.Join(r.failure, err)
	}
}

// programErrorParts reports whether err holds a failure of Omnara's own, and whether it holds a
// loss of authority. It looks into each error that err joins, however deeply it is wrapped, since
// errors.Is would match a cancellation joined with a real failure, such as a commit whose
// outcome is unknown, and miss the failure.
func programErrorParts(err error) (failure, lost bool) {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if joined, ok := e.(interface{ Unwrap() []error }); ok {
			for _, part := range joined.Unwrap() {
				partFailure, partLost := programErrorParts(part)
				failure, lost = failure || partFailure, lost || partLost
			}
			return failure, lost
		}
	}
	switch {
	case err == nil, errors.Is(err, context.Canceled):
		return false, false
	case errors.Is(err, storeerr.ErrRuntimeLockInactive), errors.Is(err, storeerr.ErrProgramToolCallClaimLost),
		errors.Is(err, storeerr.ErrProcessTerminal):
		return false, true
	}
	return true, false
}

// onlyRuntimeLockInactive reports whether err is a lost runtime lock, with no failure of
// Omnara's own joined to it.
func onlyRuntimeLockInactive(err error) bool {
	failure, _ := programErrorParts(err)
	return !failure && errors.Is(err, storeerr.ErrRuntimeLockInactive)
}

// noteAsyncFailure notes what an async handler's run of a program tool call failed to do once
// its retries were spent.
func (t Turn) noteAsyncFailure(err error) {
	if a, ok := t.authority.(programClaimAuthority); ok {
		a.report.failed(err)
	}
}

// markOutcomeUnknown notes that the failure the phase just saved is Omnara's own report that
// the tool's outcome is unknown, not a result the tool returned.
func (t Turn) markOutcomeUnknown() {
	if a, ok := t.authority.(programClaimAuthority); ok {
		a.report.markOutcomeUnknown()
	}
}

func (a programClaimAuthority) interrupted() bool {
	select {
	case <-a.stopped:
		return a.started == nil || !a.started.Load()
	default:
		return false
	}
}

func (t Turn) markStarted() {
	if a, ok := t.authority.(programClaimAuthority); ok && a.started != nil {
		a.started.Store(true)
	}
}

func (t Turn) markHandlerStarted() {
	if a, ok := t.authority.(programClaimAuthority); ok && a.builtIn {
		t.markStarted()
	}
}

func (a programClaimAuthority) refFor(id uuid.UUID) (executionstore.ProgramToolCallRef, error) {
	if id != a.ref.ToolCallID {
		return executionstore.ProgramToolCallRef{}, fmt.Errorf(
			"program tool claim does not cover tool call %s: %w", id, storeerr.ErrStateTransitionConflict)
	}
	return a.ref, nil
}

func (a programClaimAuthority) ensureActive(ctx context.Context, e Executor, _ Turn) error {
	return a.report.authorityError(e.Store.Execution().RenewProgramToolCallClaim(ctx, a.ref, a.lease))
}

func (a programClaimAuthority) recordedToolCall(
	ctx context.Context, e Executor, turn Turn, call model.ToolCall,
) (executionstore.ToolCallRecord, error) {
	record, err := e.Store.Execution().GetToolCall(ctx, turn.ProjectID, turn.AgentID, a.ref.ToolCallID)
	if err != nil {
		return executionstore.ToolCallRecord{}, err
	}
	if record.ProviderCallID != call.ID || !toolCallMatches(record, call) {
		return executionstore.ToolCallRecord{}, storeerr.ErrIdempotencyConflict
	}
	return record, nil
}

func (a programClaimAuthority) markReady(
	ctx context.Context, e Executor, _ Turn, id uuid.UUID,
) (executionstore.ToolCallRecord, error) {
	ref, err := a.refFor(id)
	if err != nil {
		return executionstore.ToolCallRecord{}, err
	}
	record, err := e.Store.Execution().AuthorizeProgramToolCall(ctx, ref, a.lease)
	if err == nil && record.Applied && record.Type == toolcatalog.ToolTypeCustom {
		a.report.record(ProgramPhaseAwaitingResult)
	}
	return record.ToolCallRecord, a.report.authorityError(err)
}

func (a programClaimAuthority) openPermission(
	ctx context.Context, e Executor, _ Turn, id uuid.UUID, request toolpermission.Request,
) (executionstore.AgentInteractionRecord, error) {
	ref, err := a.refFor(id)
	if err != nil {
		return executionstore.AgentInteractionRecord{}, err
	}
	interaction, err := e.Store.Execution().OpenProgramPermissionInteraction(ctx, ref, request)
	if err == nil && interaction.Created {
		a.report.record(ProgramPhaseAwaitingApproval)
	}
	return interaction.AgentInteractionRecord, a.report.authorityError(err)
}

func (a programClaimAuthority) execute(
	ctx context.Context, e Executor, _ Turn, id uuid.UUID, plan executionstore.ToolCallPlan,
) (executionstore.ExecuteToolCallResult, error) {
	ref, err := a.refFor(id)
	if err != nil {
		return executionstore.ExecuteToolCallResult{}, err
	}
	result, err := e.Store.Execution().ExecuteProgramToolCall(ctx, ref, plan)
	return result, a.report.authorityError(err)
}

func (a programClaimAuthority) complete(
	ctx context.Context, e Executor, _ Turn, id uuid.UUID,
	outcome executionstore.ToolResultOutcome, parts json.RawMessage,
) (executionstore.ToolCallRecord, error) {
	ref, err := a.refFor(id)
	if err != nil {
		return executionstore.ToolCallRecord{}, err
	}
	outcome, parts, err = programToolResult(outcome, parts)
	if err != nil {
		return executionstore.ToolCallRecord{}, err
	}
	record, err := e.Store.Execution().CompleteProgramToolCall(ctx, executionstore.CompleteProgramToolCallInput{
		ProgramToolCallRef: ref, Outcome: outcome, ResultContentParts: parts,
	})
	if err == nil && record.Applied {
		a.report.record(string(record.Outcome))
	}
	return record.ToolCallRecord, a.report.authorityError(err)
}

func (a programClaimAuthority) completeRunning(
	ctx context.Context, e Executor, turn Turn, id uuid.UUID,
	outcome executionstore.ToolResultOutcome, parts json.RawMessage,
) (executionstore.ToolCallRecord, error) {
	if outcome != executionstore.ToolResultOutcomeSucceeded && a.interrupted() {
		if err := a.requeue(ctx, e, turn, id); err != nil {
			return executionstore.ToolCallRecord{}, err
		}
		return e.Store.Execution().GetToolCall(ctx, turn.ProjectID, turn.AgentID, id)
	}
	return a.complete(ctx, e, turn, id, outcome, parts)
}

func (a programClaimAuthority) requeue(ctx context.Context, e Executor, _ Turn, id uuid.UUID) error {
	ref, err := a.refFor(id)
	if err != nil {
		return err
	}
	if err := e.Store.Execution().ReleaseProgramToolCallClaim(ctx, ref); err != nil {
		return a.report.authorityError(err)
	}
	a.report.record(ProgramPhaseRequeued)
	return nil
}

func programAuthorityError(err error) error {
	if errors.Is(err, storeerr.ErrProgramToolCallClaimLost) || errors.Is(err, storeerr.ErrProcessTerminal) {
		return fmt.Errorf("%w: %w", storeerr.ErrRuntimeLockInactive, err)
	}
	return err
}

func programToolResult(
	outcome executionstore.ToolResultOutcome, parts json.RawMessage,
) (executionstore.ToolResultOutcome, json.RawMessage, error) {
	var decoded []json.RawMessage
	if err := json.Unmarshal(parts, &decoded); err != nil {
		return "", nil, fmt.Errorf("decode program tool result: %w", err)
	}
	visible := make([]json.RawMessage, 0, len(decoded))
	for _, part := range decoded {
		var flags struct {
			Exclude bool `json:"exclude_from_model_context"`
		}
		if err := json.Unmarshal(part, &flags); err != nil {
			return "", nil, fmt.Errorf("decode program tool result part: %w", err)
		}
		if !flags.Exclude {
			visible = append(visible, part)
		}
	}
	filtered := parts
	if len(visible) != len(decoded) {
		var err error
		if filtered, err = json.Marshal(visible); err != nil {
			return "", nil, err
		}
	}
	return outcome, filtered, nil
}

func structuredParts(value any) (json.RawMessage, error) {
	content, err := structuredToolResultContent(value)
	if err != nil {
		return nil, err
	}
	return content.contentParts()
}
