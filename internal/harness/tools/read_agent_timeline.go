package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"iter"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/httpapi/publicevents"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

type readAgentTurnsResult struct {
	Agent                  agentSummary      `json:"agent"`
	Turns                  []json.RawMessage `json:"turns"`
	NextBeforeTurnSequence *int64            `json:"next_before_turn_sequence"`
}

type readAgentTurnEventsResult struct {
	Agent              agentSummary      `json:"agent"`
	TurnID             string            `json:"turn_id"`
	Events             []json.RawMessage `json:"events"`
	NextBeforeSequence *int64            `json:"next_before_sequence"`
}

type readAgentTurn struct {
	ID                  string           `json:"id"`
	TurnSequence        int64            `json:"turn_sequence"`
	EventCount          int64            `json:"event_count"`
	OpeningEvents       []readAgentEvent `json:"opening_events"`
	LatestEvent         readAgentEvent   `json:"latest_event,omitempty"`
	LatestSemanticEvent readAgentEvent   `json:"latest_semantic_event,omitempty"`
	StartedAt           time.Time        `json:"started_at"`
	UpdatedAt           time.Time        `json:"updated_at"`
}

type readAgentEvent interface {
	readAgentTimelineEvent()
}

type readAgentEventHeader struct {
	EventKind string    `json:"event_kind"`
	Sequence  int64     `json:"sequence"`
	CreatedAt time.Time `json:"created_at"`
}

func (readAgentEventHeader) readAgentTimelineEvent() {}

type readAgentInputEvent struct {
	readAgentEventHeader
	InputKind     openapi.AgentInputKind           `json:"input_kind"`
	ControlType   openapi.AgentControlType         `json:"control_type,omitempty"`
	ContentBlocks []openapi.AgentInputContentBlock `json:"content_blocks"`
}

type readAgentModelOutputEvent struct {
	readAgentEventHeader
	StopReason    openapi.ModelOutputStopReason     `json:"stop_reason"`
	ContentBlocks []openapi.ModelOutputContentBlock `json:"content_blocks"`
}

type readAgentToolResultEvent struct {
	readAgentEventHeader
	ToolCallID    string                           `json:"tool_call_id"`
	Outcome       openapi.ToolCallOutcome          `json:"outcome"`
	ContentBlocks []openapi.ToolResultContentBlock `json:"content_blocks"`
}

type readAgentCheckpointEvent struct {
	readAgentEventHeader
	SummarizedThroughEventSequence int64  `json:"summarized_through_event_sequence"`
	Summary                        string `json:"summary"`
}

func readAgentTurnsContent(
	summary agentSummary,
	records []executionstore.AgentTurnReadRecord,
	limit int32,
) (toolResultContent, error) {
	result := readAgentTurnsResult{
		Agent: summary, Turns: []json.RawMessage{}, NextBeforeTurnSequence: new(int64(math.MaxInt64)),
	}
	rows, next, err := boundedTimelinePage(slices.All(records), limit, result,
		func(r executionstore.AgentTurnReadRecord) (int64, any, error) {
			turn, err := readAgentTurnFromRecord(r)
			return r.TurnSequence, turn, err
		}, func(r executionstore.AgentTurnReadRecord, _ json.RawMessage) (any, error) {
			id, err := publicid.Encode(publicid.KindAgentTurn, r.ID)
			return map[string]any{"id": id, "turn_sequence": r.TurnSequence, "event_count": r.EventCount, "truncated": true}, err
		})
	if err != nil {
		return toolResultContent{}, err
	}
	result.Turns, result.NextBeforeTurnSequence = rows, next
	return structuredToolResultContent(result)
}

func readAgentTurnEventsContent(
	summary agentSummary, turnID string, records []executionstore.AgentEventReadRecord, limit int32,
) (toolResultContent, error) {
	result := readAgentTurnEventsResult{
		Agent: summary, TurnID: turnID, Events: []json.RawMessage{}, NextBeforeSequence: new(int64(math.MaxInt64)),
	}
	rows, next, err := boundedTimelinePage(slices.Backward(records), limit, result,
		func(r executionstore.AgentEventReadRecord) (int64, any, error) {
			event, err := readAgentEventFromRecord(r)
			return r.Sequence, event, err
		}, truncatedTimelineEvent)
	if err != nil {
		return toolResultContent{}, err
	}
	slices.Reverse(rows)
	result.Events, result.NextBeforeSequence = rows, next
	return structuredToolResultContent(result)
}

func truncatedTimelineEvent(record executionstore.AgentEventReadRecord, raw json.RawMessage) (any, error) {
	var content struct {
		Summary       string
		ContentBlocks []struct {
			Type, Text, Name string
			ArtifactID       string `json:"artifact_id"`
			Value            json.RawMessage
		} `json:"content_blocks"`
	}
	if err := json.Unmarshal(raw, &content); err != nil {
		return nil, err
	}
	kind, text := "summary", content.Summary
	for _, block := range content.ContentBlocks {
		if (block.Type == "text" || block.Type == "error") && block.Text != "" {
			kind, text = block.Type, block.Text
			break
		}
		if text != "" {
			continue
		}
		kind = block.Type
		switch block.Type {
		case "structured_data":
			text = string(block.Value)
		case "tool_call":
			text = block.Name
		case "media_ref":
			text = block.ArtifactID
		default:
			text = block.Text
		}
	}
	preview, err := executionstore.InlineToolResultPreview(text)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"event_kind": record.EventKind, "sequence": record.Sequence, "created_at": record.CreatedAt,
		"truncated": true, "size_bytes": len(raw), "preview_type": kind, "preview": preview,
	}, nil
}

func boundedTimelinePage[R any](
	newestFirst iter.Seq2[int, R], limit int32, emptyPage any,
	encode func(R) (int64, any, error), truncated func(R, json.RawMessage) (any, error),
) ([]json.RawMessage, *int64, error) {
	empty, err := structuredToolResultContent(emptyPage)
	if err != nil {
		return nil, nil, err
	}
	parts, err := empty.contentParts()
	if err != nil {
		return nil, nil, err
	}
	budget := executionstore.ToolResultInlineBudgetBytes - len(parts)
	if budget <= 0 {
		return nil, nil, fmt.Errorf("timeline header exceeds inline limit")
	}
	rows := make([]json.RawMessage, 0)
	remaining := budget
	var last int64
	for _, record := range newestFirst {
		if len(rows) == int(limit) {
			return rows, &last, nil
		}
		sequence, item, err := encode(record)
		if err != nil {
			return nil, nil, err
		}
		raw, err := json.Marshal(item)
		if err != nil {
			return nil, nil, err
		}
		if len(raw) > budget {
			preview, err := truncated(record, raw)
			if err != nil {
				return nil, nil, err
			}
			raw, err = json.Marshal(preview)
			if err != nil {
				return nil, nil, err
			}
			if len(raw) > budget {
				return nil, nil, fmt.Errorf("timeline preview exceeds inline limit")
			}
		}
		if len(rows) > 0 {
			remaining--
		}
		if len(raw) > remaining {
			return rows, &last, nil
		}
		rows = append(rows, raw)
		remaining -= len(raw)
		last = sequence
	}
	return rows, nil, nil
}

func readAgentTurnFromRecord(record executionstore.AgentTurnReadRecord) (readAgentTurn, error) {
	id, err := publicid.Encode(publicid.KindAgentTurn, record.ID)
	if err != nil {
		return readAgentTurn{}, err
	}
	opening, err := readAgentEventsFromRecords(record.OpeningEvents)
	if err != nil {
		return readAgentTurn{}, err
	}
	turn := readAgentTurn{
		ID: id, TurnSequence: record.TurnSequence, EventCount: record.EventCount,
		OpeningEvents: opening, StartedAt: record.StartedAt, UpdatedAt: record.UpdatedAt,
	}
	seen := make(map[uuid.UUID]struct{}, len(record.OpeningEvents)+1)
	for _, event := range record.OpeningEvents {
		seen[event.ID] = struct{}{}
	}
	if _, duplicate := seen[record.LatestEvent.ID]; record.LatestEvent.ID != uuid.Nil && !duplicate {
		turn.LatestEvent, err = readAgentEventFromRecord(record.LatestEvent)
		if err != nil {
			return readAgentTurn{}, err
		}
		seen[record.LatestEvent.ID] = struct{}{}
	}
	if _, duplicate := seen[record.LatestSemanticEvent.ID]; record.LatestSemanticEvent.ID != uuid.Nil && !duplicate {
		turn.LatestSemanticEvent, err = readAgentEventFromRecord(record.LatestSemanticEvent)
		if err != nil {
			return readAgentTurn{}, err
		}
	}
	return turn, nil
}

func readAgentEventsFromRecords(records []executionstore.AgentEventReadRecord) ([]readAgentEvent, error) {
	events := make([]readAgentEvent, 0, len(records))
	for _, record := range records {
		event, err := readAgentEventFromRecord(record)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}

func readAgentEventFromRecord(record executionstore.AgentEventReadRecord) (readAgentEvent, error) {
	header := readAgentEventHeader{
		EventKind: record.EventKind, Sequence: record.Sequence, CreatedAt: record.CreatedAt,
	}
	if record.IsOpeningEvent && record.EventKind != "agent_input" {
		return nil, fmt.Errorf("%s cannot open a turn", record.EventKind)
	}
	if len(record.ContentBlocks) > 0 {
		var blocks []map[string]json.RawMessage
		if err := json.Unmarshal(record.ContentBlocks, &blocks); err != nil {
			return nil, fmt.Errorf("decode timeline content: %w", err)
		}
		visible := blocks[:0]
		for _, block := range blocks {
			if bytes.Equal(block["exclude_from_model_context"], []byte("true")) {
				continue
			}
			delete(block, "metadata")
			visible = append(visible, block)
		}
		var err error
		record.ContentBlocks, err = json.Marshal(visible)
		if err != nil {
			return nil, fmt.Errorf("encode model-facing content: %w", err)
		}
	}
	switch record.EventKind {
	case "agent_input":
		inputKind := openapi.AgentInputKind(record.InputKind)
		if !inputKind.Valid() {
			return nil, fmt.Errorf("invalid agent input kind %q", record.InputKind)
		}
		controlType := openapi.AgentControlType(record.ControlType)
		if controlType != "" && !controlType.Valid() {
			return nil, fmt.Errorf("invalid agent control type %q", record.ControlType)
		}
		blocks, err := publicevents.AgentInputContentBlocks(record.ContentBlocks)
		if err != nil {
			return nil, err
		}
		return readAgentInputEvent{
			readAgentEventHeader: header, InputKind: inputKind, ControlType: controlType, ContentBlocks: blocks,
		}, nil
	case "model_output":
		stopReason := openapi.ModelOutputStopReason(record.ModelStopReason)
		if !stopReason.Valid() {
			return nil, fmt.Errorf("invalid model stop reason %q", record.ModelStopReason)
		}
		blocks, err := publicevents.ModelOutputContentBlocks(record.ContentBlocks)
		if err != nil {
			return nil, err
		}
		return readAgentModelOutputEvent{
			readAgentEventHeader: header, StopReason: stopReason, ContentBlocks: blocks,
		}, nil
	case "tool_result":
		toolCallID, err := publicid.Encode(publicid.KindToolCall, record.ToolCallID)
		if err != nil {
			return nil, err
		}
		outcome, err := publicevents.ToolCallOutcome(record.ToolOutcome)
		if err != nil {
			return nil, err
		}
		blocks, err := publicevents.ToolResultContentBlocks(record.ContentBlocks)
		if err != nil {
			return nil, err
		}
		return readAgentToolResultEvent{
			readAgentEventHeader: header, ToolCallID: toolCallID, Outcome: outcome, ContentBlocks: blocks,
		}, nil
	case "context_checkpoint":
		return readAgentCheckpointEvent{
			readAgentEventHeader:           header,
			SummarizedThroughEventSequence: record.SummarizedThroughEventSequence, Summary: record.CheckpointSummary,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported agent event kind %q", record.EventKind)
	}
}
