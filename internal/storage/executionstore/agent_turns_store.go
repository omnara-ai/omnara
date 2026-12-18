package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type AgentTurnRecord struct {
	ID                    uuid.UUID `json:"id"`
	ProjectID             uuid.UUID `json:"project_id"`
	AgentID               uuid.UUID `json:"agent_id"`
	TurnSequence          int64     `json:"turn_sequence"`
	LatestEventID         uuid.UUID `json:"latest_event_id,omitempty"`
	LatestSemanticEventID uuid.UUID `json:"latest_semantic_event_id,omitempty"`
}

type AgentEventReadRecord struct {
	AgentProfileID uuid.UUID `json:"agent_profile_id"`
	ParentAgentID  uuid.UUID `json:"parent_agent_id"`
	RootAgentID    uuid.UUID `json:"root_agent_id"`
	ID             uuid.UUID `json:"id"`
	OrgID          uuid.UUID `json:"org_id"`
	ProjectID      uuid.UUID `json:"project_id"`
	AgentID        uuid.UUID `json:"agent_id"`
	TurnID         uuid.UUID `json:"turn_id"`
	TurnSequence   int64     `json:"turn_sequence,omitempty"`
	IsOpeningEvent bool      `json:"is_opening_event"`
	Sequence       int64     `json:"sequence"`
	EventKind      string    `json:"event_kind"`
	InputKind      string    `json:"input_kind,omitempty"`
	ActorID        uuid.UUID `json:"actor_id,omitzero"`
	AgentInputID   uuid.UUID `json:"agent_input_id,omitzero"`
	// InputIdempotencyKey echoes the caller-chosen idempotency key of the
	// content input behind this event, so producers can correlate their own
	// submissions. Empty for events from any other input path.
	InputIdempotencyKey            string                         `json:"input_idempotency_key,omitempty"`
	ControlType                    string                         `json:"control_type,omitempty"`
	TargetInteractionID            uuid.UUID                      `json:"target_interaction_id,omitzero"`
	AgentConfigID                  uuid.UUID                      `json:"agent_config_id,omitzero"`
	ToolCallID                     uuid.UUID                      `json:"tool_call_id,omitempty"`
	ToolOutcome                    ToolResultOutcome              `json:"tool_outcome,omitempty"`
	ModelCallContextID             uuid.UUID                      `json:"model_call_context_id,omitempty"`
	ModelStopReason                modelenvelope.StopReason       `json:"model_stop_reason,omitempty"`
	ContextCheckpointID            uuid.UUID                      `json:"context_checkpoint_id,omitempty"`
	SummarizedThroughEventSequence int64                          `json:"summarized_through_event_sequence,omitempty"`
	CheckpointSummary              string                         `json:"checkpoint_summary,omitempty"`
	ContentBlocks                  json.RawMessage                `json:"content_blocks"`
	ModelUsage                     modelenvelope.Usage            `json:"model_usage,omitzero"`
	ProviderMetadata               modelenvelope.ProviderMetadata `json:"provider_metadata,omitzero"`
	CreatedAt                      time.Time                      `json:"created_at"`
}

type AgentEventFrontier struct {
	AgentID       uuid.UUID
	EventSequence int64
}

type AgentTurnReadRecord struct {
	AgentTurnRecord
	EventCount          int64
	StartedAt           time.Time
	UpdatedAt           time.Time
	OpeningEvents       []AgentEventReadRecord
	LatestEvent         AgentEventReadRecord
	LatestSemanticEvent AgentEventReadRecord
}

const (
	// DefaultAgentEventsReadPageLimit is the public default page size for agent event timelines.
	DefaultAgentEventsReadPageLimit int32 = 100
	// MaxAgentEventsReadPageLimit is the public maximum page size for agent event timelines.
	MaxAgentEventsReadPageLimit int32 = 500
	// DefaultAgentTurnsReadPageLimit is the public default page size for agent turn timelines.
	DefaultAgentTurnsReadPageLimit int32 = 25
	// MaxAgentTurnsReadPageLimit is the public maximum page size for agent turn timelines.
	MaxAgentTurnsReadPageLimit int32 = 100

	HistoryPagePayloadBytes = 4 * 1024 * 1024
)

type HistoryPageRequest struct {
	Limit        int32
	ReserveBytes func(int64) error
}

type AgentEventPage struct {
	Events  []AgentEventReadRecord
	HasMore bool
}

func (p AgentEventPage) NextBeforeSequence() *int64 {
	if !p.HasMore {
		return nil
	}
	return new(p.Events[0].Sequence)
}

type AgentTurnPage struct {
	Turns   []AgentTurnReadRecord
	HasMore bool
}

func (r HistoryPageRequest) pageLength(n int, totalBytes func(int) int64) (int, error) {
	if n > 1 && (n > int(r.Limit) || totalBytes(n-1) > HistoryPagePayloadBytes) {
		n--
	}
	if r.ReserveBytes != nil {
		return n, r.ReserveBytes(totalBytes(n - 1))
	}
	return n, nil
}

func (s *Store) GetAgentEventForRead(
	ctx context.Context, projectID, agentID uuid.UUID, sequence int64,
) (AgentEventReadRecord, error) {
	if projectID == uuid.Nil || agentID == uuid.Nil || sequence <= 0 {
		return AgentEventReadRecord{}, errors.New("project, agent, and positive event sequence are required")
	}
	rows, err := s.q.ListAgentEventsForRead(ctx, dbsqlc.ListAgentEventsForReadParams{
		ProjectID: projectID, AgentID: agentID, Sequences: []int64{sequence},
	})
	if err != nil {
		return AgentEventReadRecord{}, fmt.Errorf("get agent event: %w", err)
	}
	if len(rows) != 1 || rows[0].Sequence != sequence {
		return AgentEventReadRecord{}, storeerr.ErrNotFound
	}
	return agentEventReadRecordFromSQLC(rows[0]), nil
}

func (s *Store) ListAgentEventsForRead(
	ctx context.Context, projectID, agentID uuid.UUID, after int64, request HistoryPageRequest,
) (AgentEventPage, error) {
	return s.agentEventPage(ctx, projectID, agentID, after, false, request)
}

func (s *Store) ListAgentEventsBeforeForRead(
	ctx context.Context, projectID, agentID uuid.UUID, before int64, request HistoryPageRequest,
) (AgentEventPage, error) {
	return s.agentEventPage(ctx, projectID, agentID, before, true, request)
}

func (s *Store) agentEventPage(
	ctx context.Context, projectID, agentID uuid.UUID, cursor int64, backwards bool, request HistoryPageRequest,
) (AgentEventPage, error) {
	if projectID == uuid.Nil || agentID == uuid.Nil {
		return AgentEventPage{}, errors.New("project and agent are required")
	}
	page, err := readEventPage(ctx, s.q, dbsqlc.ListAgentEventPageSizesParams{
		ProjectID: projectID, AgentID: agentID, CursorSequence: cursor, Backwards: backwards,
	}, request)
	if err == nil && len(page.Events) == 0 {
		err = s.requireAgentInProject(ctx, projectID, agentID)
	}
	return page, err
}

func readEventPage(
	ctx context.Context, q *dbsqlc.Queries, selection dbsqlc.ListAgentEventPageSizesParams,
	request HistoryPageRequest,
) (AgentEventPage, error) {
	if request.Limit <= 0 {
		request.Limit = DefaultAgentEventsReadPageLimit
	}
	request.Limit = min(request.Limit, MaxAgentEventsReadPageLimit)
	selection.PageLimit = request.Limit + 1
	selection.ByteLimit = HistoryPagePayloadBytes
	if selection.Backwards && selection.CursorSequence <= 0 {
		selection.CursorSequence = math.MaxInt64
	}
	sizes, err := q.ListAgentEventPageSizes(ctx, selection)
	if err != nil {
		return AgentEventPage{}, fmt.Errorf("select event page: %w", err)
	}
	if len(sizes) == 0 {
		return AgentEventPage{}, nil
	}
	n, err := request.pageLength(len(sizes), func(i int) int64 { return sizes[i].TotalBytes })
	if err != nil {
		return AgentEventPage{}, err
	}
	sequences := make([]int64, n)
	for i, row := range sizes[:n] {
		sequences[i] = row.Sequence
	}
	events, err := readEvents(ctx, q, selection.ProjectID, selection.AgentID, sequences)
	if err != nil {
		return AgentEventPage{}, err
	}
	return AgentEventPage{Events: events, HasMore: n < len(sizes)}, nil
}

func readEvents(
	ctx context.Context, q *dbsqlc.Queries, projectID, agentID uuid.UUID, sequences []int64,
) ([]AgentEventReadRecord, error) {
	rows, err := q.ListAgentEventsForRead(ctx, dbsqlc.ListAgentEventsForReadParams{
		ProjectID: projectID, AgentID: agentID, Sequences: sequences,
	})
	if err != nil {
		return nil, fmt.Errorf("list agent events for read: %w", err)
	}
	if len(rows) != len(sequences) {
		return nil, errors.New("event page changed while reading history")
	}
	events := make([]AgentEventReadRecord, len(rows))
	for i, row := range rows {
		events[i] = agentEventReadRecordFromSQLC(row)
	}
	return events, nil
}

func (s *Store) ListAgentEventFrontiers(
	ctx context.Context,
	agentIDs []uuid.UUID,
) ([]AgentEventFrontier, error) {
	if len(agentIDs) == 0 {
		return nil, nil
	}
	rows, err := s.q.ListAgentEventFrontiers(
		ctx,
		dbsqlc.ListAgentEventFrontiersParams{AgentIds: agentIDs},
	)
	if err != nil {
		return nil, fmt.Errorf("list agent event frontiers: %w", err)
	}
	frontiers := make([]AgentEventFrontier, 0, len(rows))
	for _, row := range rows {
		frontiers = append(frontiers, AgentEventFrontier{
			AgentID:       row.AgentID,
			EventSequence: row.EventSequence,
		})
	}
	return frontiers, nil
}

func (s *Store) ListTurnEventsForRead(
	ctx context.Context, projectID, agentID, turnID uuid.UUID,
	beforeSequence int64, request HistoryPageRequest,
) (AgentEventPage, error) {
	if projectID == uuid.Nil || agentID == uuid.Nil || turnID == uuid.Nil {
		return AgentEventPage{}, errors.New("project, agent, and turn are required")
	}
	page, err := listTurnEventsForReadTx(ctx, s.q, projectID, agentID, turnID, beforeSequence, request)
	if err == nil && len(page.Events) == 0 {
		err = s.requireAgentTurnInProject(ctx, projectID, agentID, turnID)
	}
	return page, err
}

func listTurnEventsForReadTx(
	ctx context.Context, qtx *dbsqlc.Queries, projectID, agentID, turnID uuid.UUID,
	beforeSequence int64, request HistoryPageRequest,
) (AgentEventPage, error) {
	return readEventPage(ctx, qtx, dbsqlc.ListAgentEventPageSizesParams{
		ProjectID: projectID, AgentID: agentID, TurnID: &turnID, CursorSequence: beforeSequence, Backwards: true,
	}, request)
}

func (s *Store) ListAgentTurnsForRead(
	ctx context.Context,
	projectID, agentID uuid.UUID,
	beforeTurnSequence int64,
	request HistoryPageRequest,
) (AgentTurnPage, error) {
	if projectID == uuid.Nil || agentID == uuid.Nil {
		return AgentTurnPage{}, errors.New("project and agent are required")
	}
	page, err := listAgentTurnsForReadTx(ctx, s.q, projectID, agentID, beforeTurnSequence, request)
	if err == nil && len(page.Turns) == 0 {
		err = s.requireAgentInProject(ctx, projectID, agentID)
	}
	return page, err
}

func listAgentTurnsForReadTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	projectID, agentID uuid.UUID,
	beforeTurnSequence int64,
	request HistoryPageRequest,
) (AgentTurnPage, error) {
	if request.Limit <= 0 {
		request.Limit = DefaultAgentTurnsReadPageLimit
	}
	request.Limit = min(request.Limit, MaxAgentTurnsReadPageLimit)
	if beforeTurnSequence <= 0 {
		beforeTurnSequence = math.MaxInt64
	}
	rows, err := qtx.ListAgentTurnsForRead(
		ctx,
		dbsqlc.ListAgentTurnsForReadParams{
			ProjectID:          projectID,
			AgentID:            agentID,
			BeforeTurnSequence: beforeTurnSequence,
			PageLimit:          request.Limit + 1,
			ByteLimit:          HistoryPagePayloadBytes,
		},
	)
	if err != nil {
		return AgentTurnPage{}, fmt.Errorf("list agent turns for read: %w", err)
	}
	if len(rows) == 0 {
		return AgentTurnPage{}, nil
	}
	n, err := request.pageLength(len(rows), func(i int) int64 { return rows[i].TotalBytes })
	if err != nil {
		return AgentTurnPage{}, err
	}
	out := make([]AgentTurnReadRecord, 0, n)
	sequences := make([]int64, 0, n*3)
	turnIndex := make(map[uuid.UUID]int, n)
	for _, row := range rows[:n] {
		turn := AgentTurnReadRecord{
			AgentTurnRecord: AgentTurnRecord{
				ID:                    row.ID,
				ProjectID:             row.ProjectID,
				AgentID:               row.AgentID,
				TurnSequence:          row.TurnSequence,
				LatestEventID:         row.LatestEventID,
				LatestSemanticEventID: row.LatestSemanticEventID,
			},
			EventCount: row.EventCount,
		}
		turnIndex[row.ID] = len(out)
		out = append(out, turn)
		sequences = append(sequences, row.Sequences...)
	}
	boundaries, err := readEvents(ctx, qtx, projectID, agentID, sequences)
	if err != nil {
		return AgentTurnPage{}, err
	}
	for _, event := range boundaries {
		i, ok := turnIndex[event.TurnID]
		if !ok {
			return AgentTurnPage{}, errors.New("unexpected event outside selected turns")
		}
		if event.IsOpeningEvent {
			if out[i].StartedAt.IsZero() {
				out[i].StartedAt = event.CreatedAt
			}
			out[i].OpeningEvents = append(out[i].OpeningEvents, event)
		}
		if event.ID == out[i].LatestEventID {
			out[i].LatestEvent = event
			out[i].UpdatedAt = event.CreatedAt
		}
		if event.ID == out[i].LatestSemanticEventID {
			out[i].LatestSemanticEvent = event
		}
	}
	return AgentTurnPage{Turns: out, HasMore: len(rows) > n}, nil
}

func (s *Store) requireAgentInProject(ctx context.Context, projectID, agentID uuid.UUID) error {
	owned, err := s.q.AgentExistsInProject(
		ctx,
		dbsqlc.AgentExistsInProjectParams{ProjectID: projectID, ID: agentID},
	)
	if err != nil {
		return fmt.Errorf("check agent project ownership: %w", err)
	}
	if !owned {
		return storeerr.ErrNotFound
	}
	return nil
}

func (s *Store) requireAgentTurnInProject(ctx context.Context, projectID, agentID, turnID uuid.UUID) error {
	owned, err := s.q.AgentTurnExistsInProject(
		ctx,
		dbsqlc.AgentTurnExistsInProjectParams{ProjectID: projectID, AgentID: agentID, ID: turnID},
	)
	if err != nil {
		return fmt.Errorf("check agent turn project ownership: %w", err)
	}
	if !owned {
		return storeerr.ErrNotFound
	}
	return nil
}

func agentEventReadRecordFromSQLC(row dbsqlc.AgentEventReadProjection) AgentEventReadRecord {
	record := AgentEventReadRecord{
		AgentProfileID:      storeutil.IDFromPtr(row.AgentProfileID),
		ParentAgentID:       storeutil.IDFromPtr(row.ParentAgentID),
		RootAgentID:         row.RootAgentID,
		ID:                  row.ID,
		OrgID:               row.OrgID,
		ProjectID:           row.ProjectID,
		AgentID:             row.AgentID,
		TurnID:              row.TurnID,
		TurnSequence:        row.TurnSequence,
		IsOpeningEvent:      row.IsOpeningEvent,
		Sequence:            row.Sequence,
		EventKind:           row.EventKind,
		InputKind:           stringFromSQLCText(row.InputKind),
		ControlType:         stringFromSQLCText(row.ControlType),
		ToolCallID:          storeutil.IDFromPtr(row.ToolCallID),
		ToolOutcome:         ToolResultOutcome(stringFromSQLCText(row.ToolOutcome)),
		ModelCallContextID:  storeutil.IDFromPtr(row.ModelCallContextID),
		ModelStopReason:     modelenvelope.StopReason(stringFromSQLCText(row.ModelStopReason)),
		ContextCheckpointID: storeutil.IDFromPtr(row.ContextCheckpointID),
		CheckpointSummary:   stringFromSQLCText(row.CheckpointSummary),
		ContentBlocks:       normalizedJSONArray(row.ContentBlocks),
		ModelUsage: modelUsageFromSQLC(
			row.InputTokensTotal,
			row.UncachedInputTokens,
			row.CacheReadInputTokens,
			row.CacheWriteInputTokens,
			row.OutputTokensTotal,
			row.ReasoningOutputTokens,
		),
		CreatedAt: row.CreatedAt,
	}
	if row.ProviderMetadata != nil {
		record.ProviderMetadata = providerMetadataFromSQLC(*row.ProviderMetadata)
	}
	record.ActorID = storeutil.IDFromPtr(row.ActorID)
	record.AgentInputID = storeutil.IDFromPtr(row.AgentInputID)
	record.TargetInteractionID = storeutil.IDFromPtr(row.TargetInteractionID)
	record.AgentConfigID = storeutil.IDFromPtr(row.AgentConfigID)
	if stringFromSQLCText(row.IdempotencyScope) == "content_input" {
		record.InputIdempotencyKey = stringFromSQLCText(row.InputIdempotencyKey)
	}
	if row.SummarizedThroughEventSequence != nil {
		record.SummarizedThroughEventSequence = *row.SummarizedThroughEventSequence
	}
	return record
}
