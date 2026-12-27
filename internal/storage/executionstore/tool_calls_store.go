package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

type CompleteToolCallInput struct {
	prepared           *preparedToolResult
	requireRuntime     bool
	Authorize          bool
	ProjectID          uuid.UUID
	AgentID            uuid.UUID
	ID                 uuid.UUID
	Outcome            ToolResultOutcome
	RuntimeLockID      uuid.UUID
	ResultContentParts json.RawMessage
}

type ToolCallCompletionInput struct {
	Outcome            ToolResultOutcome
	ResultContentParts json.RawMessage
}

type CompleteRuntimeToolCallInput struct {
	ProjectID          uuid.UUID
	AgentID            uuid.UUID
	ID                 uuid.UUID
	RuntimeLockID      uuid.UUID
	Outcome            ToolResultOutcome
	ResultContentParts json.RawMessage
}

type CompleteCustomToolCallInput struct {
	ProjectID     uuid.UUID
	AgentID       uuid.UUID
	ID            uuid.UUID
	Caller        string
	Outcome       ToolResultOutcome
	ContentBlocks json.RawMessage
}

type CompleteCustomToolCallResult struct {
	Applied       bool
	ToolCall      ToolCallRecord
	Event         TypedAgentEventRecord
	ContentBlocks json.RawMessage
}

type MarkToolCallReadyInput struct {
	ProjectID     uuid.UUID
	AgentID       uuid.UUID
	ID            uuid.UUID
	RuntimeLockID uuid.UUID
}

type RequeueRuntimeToolCallInput struct {
	ProjectID     uuid.UUID
	AgentID       uuid.UUID
	ToolCallID    uuid.UUID
	RuntimeLockID uuid.UUID
}

type ListToolCallsInput struct {
	ProjectID        uuid.UUID
	AgentIDs         []uuid.UUID
	State            ToolCallState
	Type             toolcatalog.Type
	ParentToolCallID uuid.UUID
	Limit            int
	After            listing.KeysetCursor
}

type ListUnfinishedProjectToolCallsInput struct {
	ProjectID      uuid.UUID
	AgentProfileID *uuid.UUID
	State          ToolCallState
	Type           toolcatalog.Type
	Names          []string
	Limit          int
	After          listing.KeysetCursor
}

type CustomToolCallInput struct {
	Name  string
	Input json.RawMessage
}

type ListToolCallsResult struct {
	ToolCalls []ToolCallSummary
	HasMore   bool
}

type ToolCallSummary struct {
	ID               uuid.UUID
	AgentID          uuid.UUID
	TurnID           uuid.UUID
	ProviderCallID   string
	Name             string
	Input            json.RawMessage
	Type             toolcatalog.Type
	State            ToolCallState
	Outcome          ToolResultOutcome
	CreatedAt        time.Time
	CompletedAt      *time.Time
	Caller           string
	ParentToolCallID uuid.UUID
	TimeoutSeconds   *int32
	ExpiresIn        *time.Duration
}

func toolCallExpiresIn(state ToolCallState, expiresAt *time.Time, readAt time.Time) *time.Duration {
	if state != ToolCallStateReady || expiresAt == nil {
		return nil
	}
	left := max(expiresAt.Sub(readAt), 0)
	return &left
}

type ToolCallStatus struct {
	Type   toolcatalog.Type
	State  ToolCallState
	Caller string
}

type ToolCallState string

const (
	ToolCallStateAwaitingAuthorization ToolCallState = "awaiting_authorization"
	ToolCallStateAwaitingPermission    ToolCallState = "awaiting_permission"
	ToolCallStateReady                 ToolCallState = "ready"
	ToolCallStateRunning               ToolCallState = "running"
	ToolCallStateWaiting               ToolCallState = "waiting"
	ToolCallStateCompleted             ToolCallState = "completed"
)

func (state ToolCallState) Valid() bool {
	switch state {
	case ToolCallStateAwaitingAuthorization, ToolCallStateAwaitingPermission,
		ToolCallStateReady, ToolCallStateRunning, ToolCallStateWaiting, ToolCallStateCompleted:
		return true
	default:
		return false
	}
}

type ToolResultOutcome string

const (
	ToolResultOutcomeSucceeded ToolResultOutcome = "succeeded"
	ToolResultOutcomeFailed    ToolResultOutcome = "failed"
	ToolResultOutcomeDenied    ToolResultOutcome = "denied"
	ToolResultOutcomeCanceled  ToolResultOutcome = "canceled"
)

func (outcome ToolResultOutcome) IsTerminal() bool {
	switch outcome {
	case ToolResultOutcomeSucceeded,
		ToolResultOutcomeFailed,
		ToolResultOutcomeDenied,
		ToolResultOutcomeCanceled:
		return true
	default:
		return false
	}
}

type ToolCallRecord struct {
	ID                 uuid.UUID       `json:"id"`
	ProjectID          uuid.UUID       `json:"project_id"`
	AgentID            uuid.UUID       `json:"agent_id"`
	TurnID             uuid.UUID       `json:"turn_id"`
	SourceEventID      uuid.UUID       `json:"source_event_id"`
	ModelCallContextID uuid.UUID       `json:"model_call_context_id"`
	ProviderCallID     string          `json:"provider_call_id"`
	Name               string          `json:"name"`
	Input              json.RawMessage `json:"input"`
	Type               string          `json:"type"`
	CreatedAt          time.Time       `json:"created_at"`

	State          ToolCallState     `json:"state"`
	Outcome        ToolResultOutcome `json:"outcome,omitempty"`
	RuntimeLockID  uuid.UUID         `json:"-"`
	CompletedAt    *time.Time        `json:"completed_at,omitempty"`
	TimeoutSeconds *int32            `json:"-"`

	ToolCallResultID        uuid.UUID       `json:"tool_call_result_id,omitempty"`
	ToolResultEventID       uuid.UUID       `json:"tool_result_event_id,omitempty"`
	SourceEventSequence     int64           `json:"source_event_sequence,omitempty"`
	ToolResultEventSequence int64           `json:"tool_result_event_sequence,omitempty"`
	ResultContentParts      json.RawMessage `json:"result_content_parts"`

	Caller           string    `json:"caller"`
	ParentToolCallID uuid.UUID `json:"parent_tool_call_id,omitempty"`
}

func (r ToolCallRecord) Summary() ToolCallSummary {
	return ToolCallSummary{
		ID: r.ID, AgentID: r.AgentID, TurnID: r.TurnID, ProviderCallID: r.ProviderCallID,
		Name: r.Name, Input: r.Input, Type: toolcatalog.Type(r.Type), State: r.State, Outcome: r.Outcome,
		CreatedAt: r.CreatedAt, CompletedAt: r.CompletedAt, TimeoutSeconds: r.TimeoutSeconds,
		Caller: r.Caller, ParentToolCallID: r.ParentToolCallID,
	}
}

func (s *Store) CompleteToolCall(
	ctx context.Context,
	input CompleteToolCallInput,
) (ToolCallRecord, error) {
	parts, err := s.prepareToolResult(ctx, input.ProjectID, input.AgentID, input.ID, input.ResultContentParts)
	if err != nil {
		return ToolCallRecord{}, err
	}
	input.ResultContentParts = parts
	input.prepared, err = prepareToolCompletion(parts)
	if err != nil {
		return ToolCallRecord{}, err
	}
	return agentexecution.Retry(ctx,
		"complete_tool_call",
		func(ctx context.Context) (ToolCallRecord, error) {
			unit, err := s.cell.Begin(ctx)
			if err != nil {
				return ToolCallRecord{}, err
			}
			defer func() { _ = unit.Rollback(ctx) }()

			record, completed, err := completeExecutionTool(ctx, unit, input)
			if err != nil {
				return ToolCallRecord{}, err
			}
			if !completed.Changed {
				return record, nil
			}
			if err := unit.Commit(ctx, "complete tool call"); err != nil {
				if resolved, resolveErr := s.resolveToolCompletionCommit(ctx, record, completed.ResultID, err); resolved {
					return record, nil
				} else {
					return ToolCallRecord{}, resolveErr
				}
			}
			return record, nil
		})
}

func (s *Store) MarkToolCallReady(ctx context.Context, input MarkToolCallReadyInput) (ToolCallRecord, error) {
	return agentexecution.Retry(ctx,
		"mark_tool_call_ready",
		func(ctx context.Context) (ToolCallRecord, error) {
			unit, h, err := beginExecution(ctx, s, input.ProjectID, input.AgentID, false, input.RuntimeLockID)
			if err != nil {
				return ToolCallRecord{}, err
			}
			defer func() { _ = unit.Rollback(ctx) }()
			if _, err = h.AuthorizeTool(ctx,
				agentexecution.ToolRef{ID: input.ID,
					RuntimeLockID: input.RuntimeLockID}); err != nil {
				return ToolCallRecord{}, err
			}
			record, err := getToolCallTx(ctx, unit.DB(), input.ProjectID, input.AgentID, input.ID)
			if err != nil {
				return ToolCallRecord{}, err
			}
			if err = unit.Commit(ctx, "authorize tool"); err != nil {
				return ToolCallRecord{}, err
			}
			return record, nil
		})
}

func (s *Store) RequeueRuntimeToolCall(ctx context.Context, input RequeueRuntimeToolCallInput) error {
	_, err := agentexecution.Retry(ctx,
		"requeue_runtime_tool_call",
		func(ctx context.Context) (struct{}, error) {
			unit, h, err := beginExecution(ctx, s, input.ProjectID, input.AgentID, false, input.RuntimeLockID)
			if err != nil {
				return struct{}{}, err
			}
			defer func() { _ = unit.Rollback(ctx) }()
			if _, err = h.RequeueTool(ctx,
				agentexecution.ToolRef{ID: input.ToolCallID,
					RuntimeLockID: input.RuntimeLockID}); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, unit.Commit(ctx, "requeue tool")
		})
	return err
}

type preparedToolResult struct {
	parts     []agentexecution.Content
	content   agentexecution.PreparedContent
	canonical json.RawMessage
}

func prepareToolCompletion(raw json.RawMessage) (*preparedToolResult, error) {
	blocks, err := parseToolResultContentBlocks(raw)
	if err != nil {
		return nil, err
	}
	parts, err := executionContent(blocks)
	if err != nil {
		return nil, err
	}
	content, err := agentexecution.PrepareContent("tool_call_result", parts)
	if err != nil {
		return nil, err
	}
	canonical, err := marshalToolResultContentBlocks(blocks)
	if err != nil {
		return nil, err
	}
	return &preparedToolResult{parts: parts, content: content, canonical: canonical}, nil
}

func completeExecutionTool(
	ctx context.Context,
	unit *agentexecution.Unit,
	input CompleteToolCallInput,
) (ToolCallRecord, agentexecution.CompletedTool, error) {
	h, err := lockExecution(ctx, unit, input.ProjectID, input.AgentID, false, input.RuntimeLockID)
	if err != nil {
		return ToolCallRecord{}, agentexecution.CompletedTool{}, err
	}
	if input.requireRuntime {
		record, readErr := getToolCallTx(ctx, unit.DB(), input.ProjectID, input.AgentID, input.ID)
		if readErr != nil {
			return ToolCallRecord{}, agentexecution.CompletedTool{}, readErr
		}
		if record.State != ToolCallStateCompleted || record.Outcome != input.Outcome {
			if err := h.FenceRuntime(ctx, input.RuntimeLockID); err != nil {
				return ToolCallRecord{}, agentexecution.CompletedTool{}, err
			}
		}
	}
	prepared := input.prepared
	if prepared == nil {
		prepared, err = prepareToolCompletion(input.ResultContentParts)
		if err != nil {
			return ToolCallRecord{}, agentexecution.CompletedTool{}, err
		}
	}
	completed, err := h.CompleteTool(ctx, agentexecution.ToolCompletion{
		Authorize: input.Authorize, ToolRef: agentexecution.ToolRef{ID: input.ID, RuntimeLockID: input.RuntimeLockID},
		Outcome: string(input.Outcome), Content: prepared.parts, Prepared: &prepared.content,
	})
	if err != nil {
		return ToolCallRecord{}, agentexecution.CompletedTool{}, err
	}
	if !completed.Changed {
		record, err := getToolCallTx(ctx, unit.DB(), input.ProjectID, input.AgentID, input.ID)
		return record, completed, err
	}
	completed.Projection.ResultContentParts = prepared.canonical
	return toolCallRecordFromGetSQLC(completed.Projection), completed, nil
}

func (s *Store) CompleteCustomToolCall(
	ctx context.Context,
	input CompleteCustomToolCallInput,
) (CompleteCustomToolCallResult, error) {
	parts, err := s.prepareToolResult(ctx, input.ProjectID, input.AgentID, input.ID, input.ContentBlocks)
	if err != nil {
		return CompleteCustomToolCallResult{}, err
	}
	input.ContentBlocks = parts
	return agentexecution.Retry(ctx,
		"complete_custom_tool_call",
		func(ctx context.Context) (CompleteCustomToolCallResult, error) {
			unit, err := s.cell.Begin(ctx)
			if err != nil {
				return CompleteCustomToolCallResult{}, err
			}
			defer func() { _ = unit.Rollback(ctx) }()

			result, timedOut, err := completeCustomToolCallTx(ctx, unit, input)
			if err != nil {
				return CompleteCustomToolCallResult{}, err
			}
			if !result.Applied && !timedOut {
				return result, nil
			}
			if err := unit.Commit(ctx, "complete custom tool call"); err != nil {
				resolved, resolveErr := s.resolveToolCompletionCommit(ctx, result.ToolCall, result.Event.ToolCallResultID, err)
				if resolved {
					return result, nil
				} else {
					return CompleteCustomToolCallResult{}, resolveErr
				}
			}
			if timedOut {
				return CompleteCustomToolCallResult{}, storeerr.ErrToolCallCompleted
			}
			return result, nil
		})
}

func completeCustomToolCallTx(
	ctx context.Context,
	unit *agentexecution.Unit,
	input CompleteCustomToolCallInput,
) (result CompleteCustomToolCallResult, timedOut bool, err error) {
	blocks, err := parseToolResultContentBlocks(input.ContentBlocks)
	if err != nil {
		return CompleteCustomToolCallResult{}, false, err
	}
	parts, err := executionContent(blocks)
	if err != nil {
		return CompleteCustomToolCallResult{}, false, err
	}
	h, err := lockExecution(ctx, unit, input.ProjectID, input.AgentID, false, uuid.Nil)
	if err != nil {
		return CompleteCustomToolCallResult{}, false, err
	}
	var event TypedAgentEventRecord
	switch input.Caller {
	case "program":
		if _, err := h.CompleteProgramCustomTool(ctx, input.ID, string(input.Outcome), parts); err != nil {
			return CompleteCustomToolCallResult{}, false, err
		}
	case "model":
		completed, err := h.CompleteCustomTool(ctx, input.ID, string(input.Outcome), parts)
		if err != nil || completed.TimedOut {
			return CompleteCustomToolCallResult{}, completed.TimedOut, err
		}
		event = TypedAgentEventRecord{
			Event:            executionEvent(input.AgentID, completed.Event, events.KindToolResult),
			TurnID:           completed.Event.TurnID,
			ToolCallResultID: completed.ResultID,
		}
	default:
		return CompleteCustomToolCallResult{}, false, errors.New("invalid custom tool caller")
	}
	record, err := getToolCallTx(ctx, unit.DB(), input.ProjectID, input.AgentID, input.ID)
	if err != nil {
		return CompleteCustomToolCallResult{}, false, err
	}
	return CompleteCustomToolCallResult{
		Applied: true, ToolCall: record, Event: event, ContentBlocks: record.ResultContentParts,
	}, false, nil
}

func (s *Store) CompleteRuntimeToolCall(
	ctx context.Context, input CompleteRuntimeToolCallInput,
) (ToolCallRecord, error) {
	if !input.Outcome.IsTerminal() || input.Outcome == ToolResultOutcomeDenied {
		return ToolCallRecord{}, errors.New("invalid runtime tool outcome")
	}
	return s.CompleteToolCall(ctx, CompleteToolCallInput{
		requireRuntime: true, ProjectID: input.ProjectID, AgentID: input.AgentID,
		ID: input.ID, RuntimeLockID: input.RuntimeLockID, Outcome: input.Outcome,
		ResultContentParts: input.ResultContentParts})
}

func (s *Store) resolveToolCompletionCommit(
	ctx context.Context, record ToolCallRecord, resultID uuid.UUID, commitErr error,
) (bool, error) {
	if !errors.Is(commitErr, storeerr.ErrCommitOutcomeUnknown) {
		return false, commitErr
	}
	resolveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	receipt, err := s.q.GetCommittedToolResult(resolveCtx, dbsqlc.GetCommittedToolResultParams{
		ProjectID: record.ProjectID, AgentID: record.AgentID, ToolCallID: record.ID,
	})
	if err == nil && receipt.ID == resultID && receipt.Outcome == string(record.Outcome) {
		return true, nil
	}
	return false, errors.Join(commitErr, err)
}
