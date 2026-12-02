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
// RunProgramToolCall returns, so read it once the phase's async execution scope is done.
type ProgramPhaseReport struct {
	mu             sync.Mutex
	result         string
	outcomeUnknown bool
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

func (r *ProgramPhaseReport) record(result string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.result = result
}

func (r *ProgramPhaseReport) completed(outcome executionstore.ToolResultOutcome) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.result = string(outcome)
	if outcome == executionstore.ToolResultOutcomeFailed && r.outcomeUnknown {
		r.result = ProgramPhaseOutcomeUnknown
	}
}

func (r *ProgramPhaseReport) markOutcomeUnknown() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.outcomeUnknown = true
}

// markOutcomeUnknown notes that the failure about to be recorded is Omnara's own report that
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
	return programAuthorityError(e.Store.Execution().RenewProgramToolCallClaim(ctx, a.ref, a.lease))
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
	if err == nil && record.Type == toolcatalog.ToolTypeCustom {
		a.report.record(ProgramPhaseAwaitingResult)
	}
	return record.ToolCallRecord, programAuthorityError(err)
}

func (a programClaimAuthority) openPermission(
	ctx context.Context, e Executor, _ Turn, id uuid.UUID, request toolpermission.Request,
) (executionstore.AgentInteractionRecord, error) {
	ref, err := a.refFor(id)
	if err != nil {
		return executionstore.AgentInteractionRecord{}, err
	}
	interaction, err := e.Store.Execution().OpenProgramPermissionInteraction(ctx, ref, request)
	if err == nil {
		a.report.record(ProgramPhaseAwaitingApproval)
	}
	return interaction, programAuthorityError(err)
}

func (a programClaimAuthority) execute(
	ctx context.Context, e Executor, _ Turn, id uuid.UUID, plan executionstore.ToolCallPlan,
) (executionstore.ExecuteToolCallResult, error) {
	ref, err := a.refFor(id)
	if err != nil {
		return executionstore.ExecuteToolCallResult{}, err
	}
	result, err := e.Store.Execution().ExecuteProgramToolCall(ctx, ref, plan)
	return result, programAuthorityError(err)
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
	if err == nil {
		a.report.completed(record.Outcome)
	}
	return record.ToolCallRecord, programAuthorityError(err)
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
		return programAuthorityError(err)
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
