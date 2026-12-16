package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolpermission"
)

type ProgramToolScope struct {
	ProjectID       uuid.UUID
	AgentID         uuid.UUID
	ProcessID       uuid.UUID
	AgentConfigID   uuid.UUID
	CodeModeEnabled bool
}

const MaxOpenProgramToolCalls = agentexecution.MaxOpenProgramTools

type ProgramToolCallPhase uint8

const (
	ProgramToolCallPhaseAuthorize = ProgramToolCallPhase(agentexecution.ProgramToolAuthorize)
	ProgramToolCallPhaseExecute   = ProgramToolCallPhase(agentexecution.ProgramToolExecute)
)

type ProgramToolCallRef struct {
	ProjectID  uuid.UUID
	AgentID    uuid.UUID
	ProcessID  uuid.UUID
	ToolCallID uuid.UUID
	ClaimID    uuid.UUID
}

func (ref ProgramToolCallRef) ref() agentexecution.ProgramToolRef {
	return agentexecution.ProgramToolRef{ID: ref.ToolCallID, ProcessID: ref.ProcessID, ClaimID: ref.ClaimID}
}

func (ref ProgramToolCallRef) validate() error {
	if ref.ProjectID == uuid.Nil || ref.AgentID == uuid.Nil || ref.ProcessID == uuid.Nil || ref.ToolCallID == uuid.Nil {
		return errors.New("project, agent, process, and tool call are required")
	}
	return nil
}

type ProgramToolCallRecord struct {
	ToolCallRecord
	ProcessID uuid.UUID
	ClaimID   uuid.UUID
	Created   bool
	Applied   bool
}

type ProgramToolCallClaim struct {
	ProgramToolCallRecord
	Phase ProgramToolCallPhase
}

func (claim ProgramToolCallClaim) Ref() ProgramToolCallRef {
	return ProgramToolCallRef{ProjectID: claim.ProjectID, AgentID: claim.AgentID,
		ProcessID: claim.ProcessID, ToolCallID: claim.ID, ClaimID: claim.ClaimID}
}

type CreateProgramToolCallInput struct {
	ProjectID uuid.UUID
	AgentID   uuid.UUID
	ProcessID uuid.UUID
	Key       string
	Name      string
	Type      string
	Input     json.RawMessage
}

type CompleteProgramToolCallInput struct {
	ProgramToolCallRef
	Outcome            ToolResultOutcome
	ResultContentParts json.RawMessage
}

func (s *Store) GetDaemonProgramToolScope(
	ctx context.Context,
	orgID, machineID, processID uuid.UUID,
) (ProgramToolScope, bool, error) {
	if orgID == uuid.Nil || machineID == uuid.Nil || processID == uuid.Nil {
		return ProgramToolScope{}, false, errors.New("organization, machine, and process are required")
	}
	row, err := s.q.GetDaemonProgramToolScope(ctx, dbsqlc.GetDaemonProgramToolScopeParams{
		OrgID: orgID, MachineID: machineID, ProcessID: processID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ProgramToolScope{}, false, nil
	}
	if err != nil {
		return ProgramToolScope{}, false, fmt.Errorf("load daemon program tool scope: %w", err)
	}
	return ProgramToolScope{ProjectID: row.ProjectID, AgentID: row.AgentID, ProcessID: row.ProcessID,
		AgentConfigID: row.AgentConfigID, CodeModeEnabled: row.CodeModeEnabled}, true, nil
}

// programUnit runs a program tool call command holding the agent's mutation lock.
func programUnit[T any](
	ctx context.Context, s *Store, operation string, projectID, agentID uuid.UUID,
	run func(*agentexecution.Unit, *agentexecution.Handle) (T, error),
) (T, error) {
	return runProgramUnit(ctx, s, operation, projectID, agentID, false, run)
}

// programSharedUnit runs a program tool call command holding only FOR KEY SHARE on the agent,
// so commands on the agent's calls run in parallel with one another and with the agent's
// execution, and wait only for lifecycle changes such as archiving.
func programSharedUnit[T any](
	ctx context.Context, s *Store, operation string, projectID, agentID uuid.UUID,
	run func(*agentexecution.Unit, *agentexecution.Handle) (T, error),
) (T, error) {
	return runProgramUnit(ctx, s, operation, projectID, agentID, true, run)
}

func runProgramUnit[T any](
	ctx context.Context, s *Store, operation string, projectID, agentID uuid.UUID, shared bool,
	run func(*agentexecution.Unit, *agentexecution.Handle) (T, error),
) (T, error) {
	return agentexecution.Retry(ctx, operation, func(ctx context.Context) (T, error) {
		var zero T
		var unit *agentexecution.Unit
		var h *agentexecution.Handle
		var err error
		if shared {
			unit, h, err = beginProgramExecution(ctx, s, projectID, agentID)
		} else {
			unit, h, err = beginExecution(ctx, s, projectID, agentID, false, uuid.Nil)
		}
		if err != nil {
			return zero, err
		}
		defer func() { _ = unit.Rollback(ctx) }()
		result, err := run(unit, h)
		if err != nil {
			return zero, err
		}
		if err := unit.Commit(ctx, operation); err != nil {
			return zero, err
		}
		return result, nil
	})
}

// beginProgramExecution begins a unit holding FOR KEY SHARE on the agent.
func beginProgramExecution(
	ctx context.Context, s *Store, projectID, agentID uuid.UUID,
) (*agentexecution.Unit, *agentexecution.Handle, error) {
	unit, err := s.cell.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	h, err := unit.LockAgentKeyShare(ctx, projectID, agentID)
	if err != nil {
		_ = unit.Rollback(ctx)
		return nil, nil, err
	}
	return unit, h, nil
}

// programToolCallRecord builds the record of the call a command returned. Only a call
// completed before the command is read again, for its stored result.
func programToolCallRecord(
	ctx context.Context, tx dbsqlc.DBTX, projectID, agentID uuid.UUID, tool agentexecution.ProgramTool,
) (ProgramToolCallRecord, error) {
	if tool.State == string(ToolCallStateCompleted) && !tool.Applied {
		return programToolCallRecordTx(ctx, tx, projectID, agentID, tool)
	}
	parts := tool.Content
	if parts == nil {
		parts = json.RawMessage(`[]`)
	}
	return ProgramToolCallRecord{ToolCallRecord: ToolCallRecord{
		ID: tool.ID, ProjectID: projectID, AgentID: agentID, TurnID: tool.TurnID, SourceEventID: tool.SourceEventID,
		ModelCallContextID: tool.ModelCallContextID, ProviderCallID: tool.ProviderCallID, Name: tool.Name,
		Input: tool.Input, Type: tool.Type, CreatedAt: tool.CreatedAt, State: ToolCallState(tool.State),
		Outcome: ToolResultOutcome(tool.Outcome), CompletedAt: tool.CompletedAt, ResultContentParts: parts,
		Caller: "program", ParentToolCallID: tool.ParentID,
	}, ProcessID: tool.ProcessID, ClaimID: tool.ClaimID, Created: tool.Created, Applied: tool.Applied}, nil
}

func programToolCallRecordTx(
	ctx context.Context, tx dbsqlc.DBTX, projectID, agentID uuid.UUID, tool agentexecution.ProgramTool,
) (ProgramToolCallRecord, error) {
	record, err := getToolCallTx(ctx, tx, projectID, agentID, tool.ID)
	if err != nil {
		return ProgramToolCallRecord{}, err
	}
	return ProgramToolCallRecord{ToolCallRecord: record, ProcessID: tool.ProcessID,
		ClaimID: tool.ClaimID, Created: tool.Created, Applied: tool.Applied}, nil
}

func (s *Store) CreateProgramToolCall(
	ctx context.Context, input CreateProgramToolCallInput,
) (ProgramToolCallRecord, error) {
	if input.ProjectID == uuid.Nil || input.AgentID == uuid.Nil || input.ProcessID == uuid.Nil {
		return ProgramToolCallRecord{}, errors.New("project, agent, and process are required")
	}
	return programUnit(ctx, s, "create_program_tool_call", input.ProjectID, input.AgentID,
		func(unit *agentexecution.Unit, h *agentexecution.Handle) (ProgramToolCallRecord, error) {
			tool, err := h.CreateProgramTool(ctx, agentexecution.CreateProgramToolInput{ProcessID: input.ProcessID,
				Key: input.Key, Name: input.Name, Type: input.Type, Input: input.Input})
			if err != nil {
				return ProgramToolCallRecord{}, err
			}
			return programToolCallRecordTx(ctx, unit.DB(), input.ProjectID, input.AgentID, tool)
		})
}

func (s *Store) ResumeProgramToolCall(
	ctx context.Context, input CreateProgramToolCallInput,
) (ProgramToolCallRecord, bool, error) {
	if input.ProjectID == uuid.Nil || input.AgentID == uuid.Nil || input.ProcessID == uuid.Nil {
		return ProgramToolCallRecord{}, false, errors.New("project, agent, and process are required")
	}
	type resumed struct {
		record ProgramToolCallRecord
		found  bool
	}
	result, err := programSharedUnit(ctx, s, "resume_program_tool_call", input.ProjectID, input.AgentID,
		func(unit *agentexecution.Unit, h *agentexecution.Handle) (resumed, error) {
			tool, found, err := h.ResumeProgramTool(ctx, agentexecution.CreateProgramToolInput{
				ProcessID: input.ProcessID, Key: input.Key, Name: input.Name, Input: input.Input})
			if err != nil || !found {
				return resumed{}, err
			}
			record, err := programToolCallRecordTx(ctx, unit.DB(), input.ProjectID, input.AgentID, tool)
			return resumed{record: record, found: true}, err
		})
	return result.record, result.found, err
}

func (s *Store) AuthorizeProgramToolCall(
	ctx context.Context, ref ProgramToolCallRef, lease time.Duration,
) (ProgramToolCallRecord, error) {
	if err := ref.validate(); err != nil {
		return ProgramToolCallRecord{}, err
	}
	if lease <= 0 {
		return ProgramToolCallRecord{}, errors.New("lease is required")
	}
	return programSharedUnit(ctx, s, "authorize_program_tool_call", ref.ProjectID, ref.AgentID,
		func(unit *agentexecution.Unit, h *agentexecution.Handle) (ProgramToolCallRecord, error) {
			tool, err := h.AuthorizeProgramTool(ctx, ref.ref(), lease)
			if err != nil {
				return ProgramToolCallRecord{}, err
			}
			return programToolCallRecord(ctx, unit.DB(), ref.ProjectID, ref.AgentID, tool)
		})
}

type ProgramPermissionInteraction struct {
	AgentInteractionRecord
	Created bool
}

func (s *Store) OpenProgramPermissionInteraction(
	ctx context.Context, ref ProgramToolCallRef, request toolpermission.Request,
) (ProgramPermissionInteraction, error) {
	if err := ref.validate(); err != nil {
		return ProgramPermissionInteraction{}, err
	}
	return programSharedUnit(ctx, s, "open_program_permission", ref.ProjectID, ref.AgentID,
		func(unit *agentexecution.Unit, h *agentexecution.Handle) (ProgramPermissionInteraction, error) {
			destination, err := captureInteractionDestinationTx(ctx, unit.DB(), ref.ProjectID, ref.AgentID)
			if err != nil {
				return ProgramPermissionInteraction{}, err
			}
			result, err := h.OpenProgramPermission(ctx, ref.ref(), request, destination)
			if err != nil {
				return ProgramPermissionInteraction{}, err
			}
			row, err := dbsqlc.New(unit.DB()).GetAgentInteraction(ctx, dbsqlc.GetAgentInteractionParams{
				ProjectID: ref.ProjectID, AgentID: ref.AgentID, ID: result.ID})
			if err != nil {
				return ProgramPermissionInteraction{}, err
			}
			return ProgramPermissionInteraction{
				AgentInteractionRecord: agentInteractionRecordFromSQLC(row), Created: result.Created}, nil
		})
}

func (s *Store) CompleteProgramToolCall(
	ctx context.Context, input CompleteProgramToolCallInput,
) (ProgramToolCallRecord, error) {
	if err := input.validate(); err != nil {
		return ProgramToolCallRecord{}, err
	}
	parts, err := s.prepareToolResult(ctx, input.ProjectID, input.AgentID, input.ToolCallID, input.ResultContentParts)
	if err != nil {
		return ProgramToolCallRecord{}, err
	}
	input.ResultContentParts = parts
	return programSharedUnit(ctx, s, "complete_program_tool_call", input.ProjectID, input.AgentID,
		func(unit *agentexecution.Unit, _ *agentexecution.Handle) (ProgramToolCallRecord, error) {
			return completeProgramTool(ctx, unit, input.ProgramToolCallRef, ToolCallCompletionInput{
				Outcome: input.Outcome, ResultContentParts: input.ResultContentParts})
		})
}

func completeProgramTool(
	ctx context.Context, unit *agentexecution.Unit, ref ProgramToolCallRef, input ToolCallCompletionInput,
) (ProgramToolCallRecord, error) {
	h, err := unit.Handle(ref.ProjectID, ref.AgentID)
	if err != nil {
		return ProgramToolCallRecord{}, err
	}
	parts, err := programToolResultContent(input)
	if err != nil {
		return ProgramToolCallRecord{}, err
	}
	tool, err := h.CompleteProgramTool(ctx, ref.ref(), string(input.Outcome), parts)
	if err != nil {
		return ProgramToolCallRecord{}, err
	}
	return programToolCallRecord(ctx, unit.DB(), ref.ProjectID, ref.AgentID, tool)
}

func programToolResultContent(input ToolCallCompletionInput) ([]agentexecution.Content, error) {
	blocks, err := parseToolResultContentBlocks(input.ResultContentParts)
	if err != nil {
		return nil, err
	}
	return executionContent(blocks)
}

func (s *Store) ReleaseProgramToolCallClaim(ctx context.Context, ref ProgramToolCallRef) error {
	if err := ref.validate(); err != nil {
		return err
	}
	_, err := programSharedUnit(ctx, s, "release_program_tool_call", ref.ProjectID, ref.AgentID,
		func(_ *agentexecution.Unit, h *agentexecution.Handle) (struct{}, error) {
			return struct{}{}, h.ReleaseProgramTool(ctx, ref.ref())
		})
	return err
}

func (s *Store) ClaimProgramToolCall(
	ctx context.Context, ref ProgramToolCallRef, lease time.Duration,
) (ProgramToolCallClaim, bool, error) {
	if err := ref.validate(); err != nil {
		return ProgramToolCallClaim{}, false, err
	}
	type result struct {
		claim ProgramToolCallClaim
		found bool
	}
	got, err := programSharedUnit(ctx, s, "claim_program_tool_call", ref.ProjectID, ref.AgentID,
		func(unit *agentexecution.Unit, h *agentexecution.Handle) (result, error) {
			tool, phase, found, err := h.ClaimProgramTool(ctx, ref.ref(), lease)
			if err != nil || !found {
				return result{}, err
			}
			record, err := programToolCallRecord(ctx, unit.DB(), ref.ProjectID, ref.AgentID, tool)
			return result{claim: ProgramToolCallClaim{ProgramToolCallRecord: record, Phase: ProgramToolCallPhase(phase)},
				found: true}, err
		})
	return got.claim, got.found, err
}

func (s *Store) RenewProgramToolCallClaim(
	ctx context.Context, ref ProgramToolCallRef, lease time.Duration,
) error {
	if err := ref.validate(); err != nil {
		return err
	}
	return s.cell.RenewProgramTool(ctx, ref.AgentID, ref.ref(), lease)
}

func (s *Store) GetProgramToolCall(
	ctx context.Context, projectID, agentID, processID, toolCallID uuid.UUID,
) (ProgramToolCallRecord, bool, error) {
	ref := ProgramToolCallRef{ProjectID: projectID, AgentID: agentID, ProcessID: processID, ToolCallID: toolCallID}
	if err := ref.validate(); err != nil {
		return ProgramToolCallRecord{}, false, err
	}
	record, err := getProgramToolCallTx(ctx, s.pool, ref)
	if errors.Is(err, storeerr.ErrNotFound) {
		return ProgramToolCallRecord{}, false, nil
	}
	return record, err == nil, err
}

func getProgramToolCallTx(ctx context.Context, tx dbsqlc.DBTX, ref ProgramToolCallRef) (ProgramToolCallRecord, error) {
	record, err := getToolCallTx(ctx, tx, ref.ProjectID, ref.AgentID, ref.ToolCallID)
	if err != nil {
		return ProgramToolCallRecord{}, err
	}
	process, err := dbsqlc.New(tx).GetProcess(ctx, dbsqlc.GetProcessParams{
		ProjectID: ref.ProjectID, AgentID: ref.AgentID, ID: ref.ProcessID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ProgramToolCallRecord{}, storeerr.ErrNotFound
	}
	if err != nil {
		return ProgramToolCallRecord{}, fmt.Errorf("load program tool call process: %w", err)
	}
	if record.Caller != "program" || record.ParentToolCallID != process.ToolCallID {
		return ProgramToolCallRecord{}, storeerr.ErrNotFound
	}
	return ProgramToolCallRecord{ToolCallRecord: record, ProcessID: ref.ProcessID}, nil
}

func (s *Store) ListRunnableProgramToolCalls(ctx context.Context, limit int) ([]ProgramToolCallRef, error) {
	if limit <= 0 {
		return nil, errors.New("limit must be positive")
	}
	rows, err := s.cell.ListProgramToolRunnable(ctx, int32(min(limit, 1000)))
	if err != nil {
		return nil, fmt.Errorf("list runnable program tool calls: %w", err)
	}
	refs := make([]ProgramToolCallRef, len(rows))
	for i, row := range rows {
		refs[i] = ProgramToolCallRef{ProjectID: row.ProjectID, AgentID: row.AgentID, ProcessID: row.ProcessID,
			ToolCallID: row.ID}
	}
	return refs, nil
}

const programToolReapPages = 10

func (s *Store) ReapProgramToolCalls(ctx context.Context, batch int) (int, error) {
	if batch <= 0 {
		return 0, errors.New("batch must be positive")
	}
	page := int32(min(batch, 1000))
	reaped := 0
	var failed error
	var after agentexecution.ReapableProgramTool
	for range programToolReapPages {
		rows, err := s.cell.ListProgramToolReapable(ctx, after, page)
		if err != nil {
			return reaped, errors.Join(failed, fmt.Errorf("list reapable program tool calls: %w", err))
		}
		for _, row := range rows {
			after = row
			done, err := programSharedUnit(ctx, s, "reap_program_tool_call", row.ProjectID, row.AgentID,
				func(_ *agentexecution.Unit, h *agentexecution.Handle) (bool, error) {
					return h.ReapProgramTool(ctx, row.ID)
				})
			switch {
			case errors.Is(err, storeerr.ErrNotFound):
			case ctx.Err() != nil:
				return reaped, errors.Join(failed, err)
			case err != nil:
				failed = errors.Join(failed, fmt.Errorf("reap program tool call %s: %w", row.ID, err))
			case done:
				reaped++
			}
		}
		if len(rows) < int(page) || reaped >= batch {
			break
		}
	}
	return reaped, failed
}

func (s *Store) ExecuteProgramToolCall(
	ctx context.Context, ref ProgramToolCallRef, plan ToolCallPlan,
) (ExecuteToolCallResult, error) {
	return s.executeProgramToolCall(ctx, ref, 0, plan)
}

// AuthorizeAndExecuteProgramToolCall authorizes a claimed non-custom call awaiting
// authorization, as AuthorizeProgramToolCall does with the lease, and runs the plan in the
// same transaction, so an allowed call takes one transaction to authorize and start or
// complete. A call already authorized runs as ExecuteProgramToolCall runs it.
func (s *Store) AuthorizeAndExecuteProgramToolCall(
	ctx context.Context, ref ProgramToolCallRef, lease time.Duration, plan ToolCallPlan,
) (ExecuteToolCallResult, error) {
	if lease <= 0 {
		return ExecuteToolCallResult{}, errors.New("lease is required")
	}
	return s.executeProgramToolCall(ctx, ref, lease, plan)
}

func (s *Store) executeProgramToolCall(
	ctx context.Context, ref ProgramToolCallRef, authorize time.Duration, plan ToolCallPlan,
) (ExecuteToolCallResult, error) {
	if err := ref.validate(); err != nil {
		return ExecuteToolCallResult{}, err
	}
	if ref.ClaimID == uuid.Nil {
		return ExecuteToolCallResult{}, errors.New("program tool call claim is required")
	}
	if plan == nil {
		return ExecuteToolCallResult{}, errors.New("tool call plan is required")
	}
	return agentexecution.Retry(ctx, "execute_program_tool_call",
		func(ctx context.Context) (ExecuteToolCallResult, error) {
			return s.executeToolCallOnce(ctx, ExecuteToolCallInput{
				ProjectID: ref.ProjectID, AgentID: ref.AgentID, ToolCallID: ref.ToolCallID}, &ref, authorize, plan)
		})
}

func (input CompleteProgramToolCallInput) validate() error {
	if err := input.ProgramToolCallRef.validate(); err != nil {
		return err
	}
	if !input.Outcome.IsTerminal() {
		return errors.New("tool outcome is invalid")
	}
	return nil
}
