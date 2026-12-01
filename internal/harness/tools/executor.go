package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

func (e Executor) Dispatch(ctx context.Context, turn Turn, call model.ToolCall) (Result, error) {
	if call.ID == "" || call.Name == "" {
		return Result{}, errors.New("tool call id and name are required")
	}
	proposal, err := e.recordedToolCall(ctx, turn, call)
	if err != nil {
		return Result{}, fmt.Errorf("load tool call %s: %w", call.ID, err)
	}
	return e.DispatchRecordedToolCall(ctx, turn, proposal)
}

func (e Executor) DispatchRecordedToolCall(
	ctx context.Context, turn Turn, proposal executionstore.ToolCallRecord,
) (Result, error) {
	if proposal.ProjectID != turn.ProjectID || proposal.AgentID != turn.AgentID ||
		proposal.ModelCallContextID != turn.ModelCallContextID {
		return Result{}, storeerr.ErrIdempotencyConflict
	}
	call := model.ToolCall{ID: proposal.ProviderCallID, Name: proposal.Name, Input: proposal.Input}
	var err error
	if proposal.State == executionstore.ToolCallStateCompleted {
		return Result{
			ToolCallID:   call.ID,
			Name:         call.Name,
			ContentParts: proposal.ResultContentParts,
			Disposition:  DispatchCompleted,
		}, nil
	}
	implementation, implemented, err := toolImplementationFor(proposal.Type, call.Name)
	if err != nil {
		return Result{}, err
	}
	isCustom := proposal.Type == toolcatalog.ToolTypeCustom
	execErr := toolAvailabilityError(call.Name, proposal.Type, turn.Tools, implemented || isCustom)
	var content toolResultContent
	var dispatchResult toolDispatchResult
	outcome := executionstore.ToolResultOutcomeSucceeded
	errorCode := ""
	if execErr != nil {
		errorCode = "unsupported"
	} else if implemented {
		execErr = implementation.validateInput(call.Input)
		if execErr != nil {
			errorCode = "malformed"
		}
	}
	if execErr == nil &&
		(proposal.State == executionstore.ToolCallStateAwaitingAuthorization ||
			proposal.State == executionstore.ToolCallStateAwaitingPermission) {
		return Result{}, ErrActionRequired
	}
	if execErr == nil && isCustom {
		return Result{ToolCallID: call.ID, Name: call.Name, Disposition: DispatchDeferred}, nil
	}
	if execErr == nil {
		dispatchResult, err = e.dispatchToolHandler(
			ctx,
			turn,
			call,
			proposal.ID,
			implementation.handler,
		)
		if err != nil {
			err = fmt.Errorf("dispatch tool %s: %w", call.Name, err)
			if errors.Is(err, ErrToolAuthorizationInvalidated) {
				execErr = err
			} else {
				return Result{}, err
			}
		}
	}
	if execErr == nil {
		switch dispatchResult := dispatchResult.(type) {
		case toolDispatchAwaiting:
			return Result{
				ToolCallID:  call.ID,
				Name:        call.Name,
				Disposition: DispatchDeferred,
			}, nil
		case toolDispatchCompleted:
			return Result{
				ToolCallID: call.ID, Name: call.Name, ContentParts: dispatchResult.record.ResultContentParts,
				Disposition: DispatchCompleted,
			}, nil
		case toolDispatchFailed:
			content = dispatchResult.content
			execErr = dispatchResult.cause
		case nil:
			execErr = errors.New("tool dispatch returned no result")
		default:
			execErr = fmt.Errorf(
				"unsupported tool dispatch result %T",
				dispatchResult,
			)
		}
	}
	if errors.Is(execErr, ErrActionRequired) {
		return Result{}, execErr
	}
	if errors.Is(execErr, storeerr.ErrIdempotencyConflict) {
		return Result{}, execErr
	}
	if errors.Is(execErr, storeerr.ErrRuntimeLockInactive) {
		return Result{}, execErr
	}
	if execErr != nil {
		outcome = executionstore.ToolResultOutcomeFailed
		if errors.Is(execErr, ErrToolAuthorizationInvalidated) {
			content, err = structuredToolResultContent(map[string]any{
				"error_code": ErrToolAuthorizationInvalidated.Error(),
				"error":      "The approved tool request changed before it could run. Submit a new tool call for approval.",
			})
			if err != nil {
				return Result{}, fmt.Errorf("marshal invalidated authorization result: %w", err)
			}
		}
		if !content.isSet {
			result := map[string]any{"error": execErr.Error()}
			if errorCode != "" {
				result["error_code"] = errorCode
			}
			content, err = structuredToolResultContent(result)
			if err != nil {
				return Result{}, fmt.Errorf("marshal failed tool result: %w", err)
			}
		}
	}
	contentParts, err := content.contentParts()
	if err != nil {
		return Result{}, fmt.Errorf("marshal tool result content parts: %w", err)
	}
	completed, err := e.Store.Execution().CompleteToolCall(
		ctx,
		executionstore.CompleteToolCallInput{
			ProjectID:          turn.ProjectID,
			AgentID:            turn.AgentID,
			ID:                 proposal.ID,
			Outcome:            outcome,
			RuntimeLockID:      turn.RuntimeLockID,
			ResultContentParts: contentParts,
		},
	)
	if err != nil {
		return Result{}, fmt.Errorf("complete tool call: %w", err)
	}
	return Result{
		ToolCallID:   call.ID,
		Name:         call.Name,
		ContentParts: completed.ResultContentParts,
		Disposition:  DispatchCompleted,
	}, nil
}

func (e Executor) FailRunnableToolCall(
	ctx context.Context,
	turn Turn,
	call model.ToolCall,
	cause error,
) error {
	if cause == nil {
		return errors.New("tool call failure cause is required")
	}
	record, err := e.recordedToolCall(ctx, turn, call)
	if err != nil {
		return err
	}
	runnable := record.State == executionstore.ToolCallStateAwaitingAuthorization ||
		(record.State == executionstore.ToolCallStateReady &&
			toolcatalog.IsPlatformManagedToolType(record.Type))
	if !runnable {
		return storeerr.ErrStateTransitionConflict
	}
	content, err := structuredToolResultContent(map[string]any{
		"error_code": "tool_work_no_progress",
		"error":      cause.Error(),
	})
	if err != nil {
		return err
	}
	contentParts, err := content.contentParts()
	if err != nil {
		return err
	}
	_, err = e.Store.Execution().CompleteToolCall(
		ctx,
		executionstore.CompleteToolCallInput{
			ProjectID:          turn.ProjectID,
			AgentID:            turn.AgentID,
			ID:                 record.ID,
			Outcome:            executionstore.ToolResultOutcomeFailed,
			RuntimeLockID:      turn.RuntimeLockID,
			ResultContentParts: contentParts,
		},
	)
	return err
}

type machineUnavailableResult struct {
	Cause   error
	Content toolResultContent
}

func machineUnavailableToolResult(cause error) (machineUnavailableResult, error) {
	errorCode := ErrNoActiveAgentMachineBinding.Error()
	if cause != nil {
		errorCode = cause.Error()
	}
	message := errorCode
	body := map[string]any{"error": message, "error_code": errorCode}
	if errors.Is(cause, ErrNoActiveAgentMachineBinding) {
		body["error"] = "no executable machine is available"
		body["error_code"] = ErrNoActiveAgentMachineBinding.Error()
		body["next_action"] = toolcatalog.ToolNameListMachines
	}
	if errors.Is(cause, ErrMachineSelectionRequired) {
		body["error"] = "machine_id is required when multiple machines are available"
		body["error_code"] = ErrMachineSelectionRequired.Error()
		body["next_action"] = toolcatalog.ToolNameListMachines
		content, marshalErr := structuredToolResultContent(body)
		if marshalErr != nil {
			return machineUnavailableResult{}, marshalErr
		}
		return machineUnavailableResult{Cause: ErrMachineSelectionRequired, Content: content}, nil
	}
	if errors.Is(cause, ErrMachineIDUnavailable) {
		body["error"] = "machine_id is unavailable; " +
			"it may be provisioning, offline, failed, deleted, or not attached to this agent"
		body["error_code"] = ErrMachineIDUnavailable.Error()
		body["next_action"] = toolcatalog.ToolNameListMachines
		content, marshalErr := structuredToolResultContent(body)
		if marshalErr != nil {
			return machineUnavailableResult{}, marshalErr
		}
		return machineUnavailableResult{Cause: ErrMachineIDUnavailable, Content: content}, nil
	}
	content, marshalErr := structuredToolResultContent(body)
	if marshalErr != nil {
		return machineUnavailableResult{}, marshalErr
	}
	return machineUnavailableResult{Cause: errors.New(errorCode), Content: content}, nil
}

func (e Executor) recordedToolCall(
	ctx context.Context,
	turn Turn,
	call model.ToolCall,
) (executionstore.ToolCallRecord, error) {
	record, found, err := e.Store.Execution().GetToolCallByProviderCall(
		ctx,
		turn.ProjectID,
		turn.AgentID,
		turn.ModelCallContextID,
		call.ID,
	)
	if err != nil {
		return executionstore.ToolCallRecord{}, err
	}
	if !found {
		return executionstore.ToolCallRecord{}, fmt.Errorf("tool call %s has not been recorded", call.ID)
	}
	if !toolCallMatches(record, call) {
		return executionstore.ToolCallRecord{}, storeerr.ErrIdempotencyConflict
	}
	return record, nil
}

func toolCallMatches(record executionstore.ToolCallRecord, call model.ToolCall) bool {
	return record.Name == call.Name && jsoncanonical.Equal(record.Input, call.Input)
}

func toolAvailabilityError(name, toolType string, available map[string]ToolSpec, implemented bool) error {
	if available != nil {
		if spec, enabled := available[name]; !enabled || cmp.Or(spec.Type, toolcatalog.ToolTypeBuiltIn) != toolType {
			return fmt.Errorf("tool %q of type %q is not enabled for this agent config", name, toolType)
		}
	}
	if implemented {
		return nil
	}
	return fmt.Errorf("unsupported tool \"%s\"", name)
}
