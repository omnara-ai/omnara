package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/httpapi/publicevents"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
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
	_, err = publicid.Decode(publicid.KindAgent, input.AgentID)
	return err
}

func agentSummaryFromTarget(target executionstore.AgentToolTarget) (agentSummary, error) {
	id, err := publicid.Encode(publicid.KindAgent, target.ID)
	if err != nil {
		return agentSummary{}, err
	}
	return agentSummary{AgentID: id, Name: target.Name, State: target.State,
		LastActivityAt: target.LastActivityAt.UTC().Format(time.RFC3339)}, nil
}

func listProjectAgents(ctx context.Context, call transactionalToolContext) (transactionalPhaseResult, error) {
	targets, err := call.Reader.ListConfiguredToolAgents(ctx)
	if err != nil {
		return failSubagentTransactionForStorageError("list_project_agents_failed", err)
	}
	agents := make([]agentSummary, 0, len(targets))
	ids := make([]uuid.UUID, 0, len(targets))
	for _, target := range targets {
		summary, err := agentSummaryFromTarget(target)
		if err != nil {
			return nil, err
		}
		agents = append(agents, summary)
		ids = append(ids, target.ID)
	}
	content, err := structuredToolResultContent(map[string]any{"agents": agents})
	if err != nil {
		return nil, err
	}
	return completeAgentToolRead(toolcatalog.ToolNameListProjectAgents, ids, content)
}

func completeAgentToolRead(name string, ids []uuid.UUID, content toolResultContent) (transactionalPhaseResult, error) {
	completion, err := successfulToolCallCompletion(content)
	if err != nil {
		return nil, err
	}
	return executeInTransaction(executionstore.CompleteAgentToolRead(name, ids, completion),
		func(err error) (transactionalPhaseResult, error) {
			return failSubagentTransactionForStorageError(name+"_failed", err)
		}), nil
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
	ids, err := agentconfig.AgentToolTargetIDs(call.Turn.Tools[toolcatalog.ToolNameMessageAgent].Config)
	if err != nil {
		return failSubagentTransaction("message_agent_failed", err)
	}
	if !slices.Contains(ids, id) || id == call.Turn.AgentID {
		return failSubagentTransaction("message_agent_failed", errors.New("agent is unavailable to this tool"))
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
	return completeAgentToolRead(toolcatalog.ToolNameReadAgentEvents, []uuid.UUID{id}, content)
}
