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
	return agentSummary{
		AgentID: id, Relation: agentRelation(target.ParentID), Key: target.Key,
		Name: target.Name, State: target.State, LastActivityAt: target.LastActivityAt.UTC().Format(time.RFC3339),
		RunningProcessCount: target.RunningProcessCount, WorkingSubagentCount: target.WorkingSubagentCount,
	}, nil
}

func agentRelation(parentID uuid.UUID) string {
	if parentID != uuid.Nil {
		return "subagent"
	}
	return "peer"
}

type agentListRequest struct {
	executionstore.AgentListPage
	cursorScope string
}

func agentListPage(raw json.RawMessage, callerID uuid.UUID) (agentListRequest, error) {
	input := struct {
		Cursor   string  `json:"cursor"`
		Limit    *int32  `json:"limit"`
		Relation *string `json:"relation"`
	}{Relation: new("all")}
	var page agentListRequest
	if err := decodeStrictToolRequest(toolcatalog.ToolNameListAgents, raw, &input); err != nil {
		return page, err
	}
	if input.Relation == nil || (*input.Relation != "all" && *input.Relation != "subagent" && *input.Relation != "peer") {
		return page, errors.New("relation must be all, subagent, or peer")
	}
	page.Relation = *input.Relation
	limit, err := publicevents.TimelineLimit(
		input.Limit, toolcatalog.MaxAgentListPageSize, toolcatalog.MaxAgentListPageSize,
	)
	page.Limit = limit
	if err != nil {
		return page, err
	}
	caller, err := publicid.Encode(publicid.KindAgent, callerID)
	if err != nil {
		return page, err
	}
	page.cursorScope = caller + "/" + page.Relation
	if input.Cursor == "" {
		return page, nil
	}
	token, err := listing.DecodeKeysetToken(input.Cursor, page.cursorScope)
	if err != nil {
		return page, err
	}
	id, err := publicid.Decode(publicid.KindAgent, token.ID)
	page.After = listing.KeysetCursor{Set: true, CreatedAt: token.CreatedAt, ID: id}
	return page, err
}

func listAgentsPermissionChallenge(
	ctx context.Context, e Executor, turn Turn, call model.ToolCall, mode permissionModeContext,
) (toolpermission.Request, error) {
	if _, err := agentListPage(call.Input, turn.AgentID); err != nil {
		content, buildErr := toolFailureContent("malformed", err.Error(), false)
		if buildErr != nil {
			return toolpermission.Request{}, buildErr
		}
		return toolpermission.Request{}, newToolCallPreparationError(content, err)
	}
	return genericPermissionChallenge(ctx, e, turn, call, mode)
}

func listAgents(ctx context.Context, call transactionalToolContext) (transactionalPhaseResult, error) {
	page, err := agentListPage(call.Call.Input, call.Turn.AgentID)
	if err != nil {
		return failSubagentTransaction("malformed", err)
	}
	targets, err := call.Reader.ListConfiguredToolAgents(ctx, page.AgentListPage)
	if err != nil {
		return failSubagentTransactionForStorageError("list_agents_failed", err)
	}
	completion, returnedTargets, err := agentListCompletion(targets, page)
	if err != nil {
		return nil, err
	}
	return completeAgentToolRead(toolcatalog.ToolNameListAgents, completion, returnedTargets), nil
}

func agentListCompletion(
	targets []executionstore.AgentToolTarget, page agentListRequest,
) (executionstore.ToolCallCompletionInput, []executionstore.AgentToolTarget, error) {
	var completion executionstore.ToolCallCompletionInput
	count := min(int(page.Limit), len(targets))
	agents := make([]agentSummary, 0, count)
	for _, target := range targets[:count] {
		summary, err := agentSummaryFromTarget(target)
		if err != nil {
			return completion, nil, err
		}
		agents = append(agents, summary)
	}
	for {
		var next string
		if len(agents) < len(targets) {
			last := len(agents) - 1
			cursor, err := listing.EncodeKeysetToken(targets[last].CreatedAt, agents[last].AgentID, page.cursorScope)
			if err != nil {
				return completion, nil, err
			}
			next = cursor
		}
		content, err := structuredToolResultContent(struct {
			Agents []agentSummary `json:"agents"`
			Next   string         `json:"next_cursor,omitempty"`
		}{agents, next})
		if err != nil {
			return completion, nil, err
		}
		completion, err = successfulToolCallCompletion(content)
		if err != nil {
			return completion, nil, err
		}
		if len(completion.ResultContentParts) <= executionstore.ToolResultInlineBudgetBytes {
			return completion, targets[:len(agents)], nil
		}
		if len(agents) <= 1 {
			return completion, nil, errors.New("agent summary exceeds inline limit")
		}
		agents = agents[:len(agents)-1]
	}
}

func completeAgentToolRead(
	name string, completion executionstore.ToolCallCompletionInput, returnedTargets []executionstore.AgentToolTarget,
) transactionalPhaseResult {
	return executeInTransaction(executionstore.CompleteAgentToolRead(completion, returnedTargets),
		func(err error) (transactionalPhaseResult, error) {
			return failSubagentTransactionForStorageError(name+"_failed", err)
		})
}

func sendAgentMessage(ctx context.Context, call transactionalToolContext) (transactionalPhaseResult, error) {
	input, err := resolveSendAgentMessageRequest(call.Call.Input)
	if err != nil {
		return nil, err
	}
	id, err := publicid.Decode(publicid.KindAgent, input.AgentID)
	if err != nil {
		return nil, err
	}
	command := executionstore.SendAgentMessageForToolCall(executionstore.SendAgentMessageInput{
		TargetAgentID: id, Message: input.Message,
	}, func(target executionstore.AgentRecord) (executionstore.ToolCallCompletionInput, error) {
		content, err := structuredToolResultContent(agentMessageDeliveredResult(input.AgentID, target))
		if err != nil {
			return executionstore.ToolCallCompletionInput{}, err
		}
		return successfulToolCallCompletion(content)
	})
	return executeInTransaction(command, func(err error) (transactionalPhaseResult, error) {
		return failSubagentTransactionForStorageError("send_agent_message_failed", err)
	}), nil
}

func readAgent(ctx context.Context, call transactionalToolContext) (transactionalPhaseResult, error) {
	input, err := resolveReadAgentRequest(call.Call.Input)
	if err != nil {
		return nil, err
	}
	id, err := publicid.Decode(publicid.KindAgent, input.AgentID)
	if err != nil {
		return nil, err
	}
	var content toolResultContent
	var target executionstore.AgentToolTarget
	if input.TurnID == "" {
		before, _ := publicevents.SequenceBoundary(input.BeforeTurnSequence, "before_turn_sequence")
		limit, _ := publicevents.TimelineLimit(
			input.Limit, readAgentDefaultTurnLimit, executionstore.MaxAgentTurnsReadPageLimit,
		)
		var turns []executionstore.AgentTurnReadRecord
		target, turns, err = call.Reader.ReadConfiguredAgentTurns(ctx, id, before, limit+1)
		if err != nil {
			return failSubagentTransactionForStorageError("read_agent_failed", err)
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
			return failSubagentTransaction("read_agent_failed", fmt.Errorf("turn_id: %w", err))
		}
		before, _ := publicevents.SequenceBoundary(input.BeforeSequence, "before_sequence")
		limit, _ := publicevents.TimelineLimit(
			input.Limit, readAgentDefaultEventLimit, executionstore.MaxAgentEventsReadPageLimit,
		)
		var events []executionstore.AgentEventReadRecord
		target, events, err = call.Reader.ReadConfiguredAgentTurnEvents(ctx, id, turnID, before, limit+1)
		if err != nil {
			return failSubagentTransactionForStorageError("read_agent_failed", err)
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
	return completeAgentToolRead(toolcatalog.ToolNameReadAgent, completion, []executionstore.AgentToolTarget{target}), nil
}

func agentMessageDeliveredResult(agentID string, target executionstore.AgentRecord) map[string]any {
	message := "Message delivered. The agent reads it after its current model call and tool batch finish. " +
		"Any open question or permission request is canceled."
	if target.ParentAgentID != uuid.Nil {
		message += " Your subagent automatically sends you its final answer."
	} else {
		message += " You will only receive a reply if this agent explicitly messages you."
	}
	return map[string]any{
		"agent_id": agentID, "relation": agentRelation(target.ParentAgentID), "name": target.Name,
		"delivered": true, "message": message,
	}
}
