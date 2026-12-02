package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/omnara-ai/omnara/internal/httpapi/publicevents"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
)

func validateMessageAgentInput(raw json.RawMessage) error {
	var input sendAgentMessageRequest
	if err := decodeStrictToolRequest(toolcatalog.ToolNameMessageAgent, raw, &input); err != nil {
		return err
	}
	if strings.TrimSpace(input.Message) == "" {
		return errors.New("message is required")
	}
	_, err := publicid.Decode(publicid.KindAgent, input.AgentID)
	return err
}

func validateReadAgentEventsInput(raw json.RawMessage) error {
	input, err := resolveAgentTimelineRequest(toolcatalog.ToolNameReadAgentEvents, raw)
	if err != nil {
		return err
	}
	if input.TurnID != "" {
		if _, err := publicid.Decode(publicid.KindAgentTurn, input.TurnID); err != nil {
			return fmt.Errorf("turn_id: %w", err)
		}
	}
	_, err = publicid.Decode(publicid.KindAgent, input.AgentID)
	return err
}

func agentTargetPermissionChallenge(
	ctx context.Context, e Executor, turn Turn, call model.ToolCall, mode permissionModeContext,
) (toolpermission.Request, error) {
	var input readAgentRequest
	if err := json.Unmarshal(call.Input, &input); err != nil {
		return toolpermission.Request{}, err
	}
	id, err := publicid.Decode(publicid.KindAgent, strings.TrimSpace(input.AgentID))
	if err != nil {
		return toolpermission.Request{}, err
	}
	var turnID uuid.UUID
	if value := strings.TrimSpace(input.TurnID); value != "" {
		turnID, err = publicid.Decode(publicid.KindAgentTurn, value)
		if err != nil {
			return toolpermission.Request{}, err
		}
	}
	err = e.Store.Execution().CheckAgentToolTarget(
		ctx, turn.ProjectID, turn.AgentID, turn.ModelCallContextID, call.Name, id, turnID,
	)
	if err != nil {
		if !subagentStorageErrorIsToolFailure(err) {
			return toolpermission.Request{}, err
		}
		content, buildErr := toolFailureContent(call.Name+"_failed", err.Error(), false)
		if buildErr != nil {
			return toolpermission.Request{}, buildErr
		}
		return toolpermission.Request{}, newToolCallPreparationError(content, err)
	}
	return genericPermissionChallenge(ctx, e, turn, call, mode)
}

func agentSummaryFromTarget(target executionstore.AgentToolTarget) (agentSummary, error) {
	id, err := publicid.Encode(publicid.KindAgent, target.ID)
	if err != nil {
		return agentSummary{}, err
	}
	return agentSummary{AgentID: id, Name: target.Name, State: target.State,
		LastActivityAt: target.LastActivityAt.UTC().Format(time.RFC3339)}, nil
}

func projectAgentPage(raw json.RawMessage) (listing.KeysetCursor, int32, error) {
	var input struct {
		Cursor string `json:"cursor"`
		Limit  *int32 `json:"limit"`
	}
	if err := decodeStrictToolRequest(toolcatalog.ToolNameListProjectAgents, raw, &input); err != nil {
		return listing.KeysetCursor{}, 0, err
	}
	limit, err := publicevents.TimelineLimit(
		input.Limit, toolcatalog.MaxAgentListPageSize, toolcatalog.MaxAgentListPageSize,
	)
	if err != nil || input.Cursor == "" {
		return listing.KeysetCursor{}, limit, err
	}
	token, err := listing.DecodeKeysetToken(input.Cursor)
	if err != nil {
		return listing.KeysetCursor{}, 0, err
	}
	id, err := publicid.Decode(publicid.KindAgent, token.ID)
	return listing.KeysetCursor{Set: true, CreatedAt: token.CreatedAt, ID: id}, limit, err
}

func listProjectAgents(ctx context.Context, call transactionalToolContext) (transactionalPhaseResult, error) {
	after, limit, err := projectAgentPage(call.Call.Input)
	if err != nil {
		return nil, err
	}
	targets, err := call.Reader.ListConfiguredToolAgents(ctx, after, limit+1)
	if err != nil {
		return failSubagentTransactionForStorageError("list_project_agents_failed", err)
	}
	completion, err := projectAgentListCompletion(targets, int(limit))
	if err != nil {
		return nil, err
	}
	return completeAgentToolRead(toolcatalog.ToolNameListProjectAgents, completion), nil
}

func projectAgentListCompletion(
	targets []executionstore.AgentToolTarget, limit int,
) (executionstore.ToolCallCompletionInput, error) {
	var completion executionstore.ToolCallCompletionInput
	count := min(limit, len(targets))
	agents := make([]agentSummary, 0, count)
	for _, target := range targets[:count] {
		summary, err := agentSummaryFromTarget(target)
		if err != nil {
			return completion, err
		}
		agents = append(agents, summary)
	}
	for {
		var next string
		if len(agents) < len(targets) {
			last := len(agents) - 1
			cursor, err := listing.EncodeKeysetToken(targets[last].CreatedAt, agents[last].AgentID)
			if err != nil {
				return completion, err
			}
			next = cursor
		}
		content, err := structuredToolResultContent(struct {
			Agents []agentSummary `json:"agents"`
			Next   string         `json:"next_cursor,omitempty"`
		}{agents, next})
		if err != nil {
			return completion, err
		}
		completion, err = successfulToolCallCompletion(content)
		if err != nil || len(completion.ResultContentParts) <= executionstore.ToolResultInlineBudgetBytes {
			return completion, err
		}
		if len(agents) <= 1 {
			return completion, errors.New("agent summary exceeds inline limit")
		}
		agents = agents[:len(agents)-1]
	}
}

func completeAgentToolRead(name string, completion executionstore.ToolCallCompletionInput) transactionalPhaseResult {
	return executeInTransaction(executionstore.CompleteAgentToolRead(completion),
		func(err error) (transactionalPhaseResult, error) {
			return failSubagentTransactionForStorageError(name+"_failed", err)
		})
}

func messageAgent(ctx context.Context, call transactionalToolContext) (transactionalPhaseResult, error) {
	var input sendAgentMessageRequest
	if err := decodeStrictToolRequest(toolcatalog.ToolNameMessageAgent, call.Call.Input, &input); err != nil {
		return nil, err
	}
	id, err := publicid.Decode(publicid.KindAgent, input.AgentID)
	if err != nil {
		return nil, err
	}
	command := executionstore.MessageAgentForToolCall(executionstore.MessageAgentInput{
		TargetAgentID: id, Message: input.Message,
	}, func(record executionstore.AgentInputRecord) (executionstore.ToolCallCompletionInput, error) {
		inputID, err := publicid.Encode(publicid.KindAgentInput, record.ID)
		if err != nil {
			return executionstore.ToolCallCompletionInput{}, err
		}
		content, err := structuredToolResultContent(map[string]any{
			"agent_id": input.AgentID, "input_id": inputID, "delivery": "queued",
		})
		if err != nil {
			return executionstore.ToolCallCompletionInput{}, err
		}
		return successfulToolCallCompletion(content)
	})
	return executeInTransaction(command, func(err error) (transactionalPhaseResult, error) {
		return failSubagentTransactionForStorageError("message_agent_failed", err)
	}), nil
}

func readAgentEvents(ctx context.Context, call transactionalToolContext) (transactionalPhaseResult, error) {
	input, err := resolveAgentTimelineRequest(toolcatalog.ToolNameReadAgentEvents, call.Call.Input)
	if err != nil {
		return nil, err
	}
	id, err := publicid.Decode(publicid.KindAgent, input.AgentID)
	if err != nil {
		return nil, err
	}
	var content toolResultContent
	if input.TurnID == "" {
		before, _ := publicevents.SequenceBoundary(input.BeforeTurnSequence, "before_turn_sequence")
		limit, _ := publicevents.TimelineLimit(
			input.Limit, readAgentDefaultTurnLimit, executionstore.MaxAgentTurnsReadPageLimit,
		)
		target, turns, err := call.Reader.ReadConfiguredAgentTurns(ctx, id, before, limit+1)
		if err != nil {
			return failSubagentTransactionForStorageError("read_agent_events_failed", err)
		}
		summary, err := agentSummaryFromTarget(target)
		if err != nil {
			return nil, err
		}
		content, err = readAgentTurnsContent(summary, turns, limit)
		if err != nil {
			return nil, err
		}
	} else {
		turnID, err := publicid.Decode(publicid.KindAgentTurn, input.TurnID)
		if err != nil {
			return failSubagentTransaction("read_agent_events_failed", fmt.Errorf("turn_id: %w", err))
		}
		before, _ := publicevents.SequenceBoundary(input.BeforeSequence, "before_sequence")
		limit, _ := publicevents.TimelineLimit(
			input.Limit, readAgentDefaultEventLimit, executionstore.MaxAgentEventsReadPageLimit,
		)
		target, events, err := call.Reader.ReadConfiguredAgentTurnEvents(ctx, id, turnID, before, limit+1)
		if err != nil {
			return failSubagentTransactionForStorageError("read_agent_events_failed", err)
		}
		summary, err := agentSummaryFromTarget(target)
		if err != nil {
			return nil, err
		}
		content, err = readAgentTurnEventsContent(summary, input.TurnID, events, limit)
		if err != nil {
			return nil, err
		}
	}
	completion, err := successfulToolCallCompletion(content)
	if err != nil {
		return nil, err
	}
	return completeAgentToolRead(toolcatalog.ToolNameReadAgentEvents, completion), nil
}
