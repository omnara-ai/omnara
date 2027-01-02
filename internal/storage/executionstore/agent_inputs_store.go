package executionstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type CancelQueuedBacklogInputInput struct {
	ProjectID uuid.UUID
	AgentID   uuid.UUID
	InputID   uuid.UUID
}

type MoveQueuedBacklogInputPosition string

const (
	MoveQueuedBacklogInputToFront MoveQueuedBacklogInputPosition = "front"
	MoveQueuedBacklogInputToBack  MoveQueuedBacklogInputPosition = "back"
	MoveQueuedBacklogInputBefore  MoveQueuedBacklogInputPosition = "before"
	MoveQueuedBacklogInputAfter   MoveQueuedBacklogInputPosition = "after"
)

type MoveQueuedBacklogInputInput struct {
	ProjectID     uuid.UUID
	AgentID       uuid.UUID
	InputID       uuid.UUID
	Position      MoveQueuedBacklogInputPosition
	AnchorInputID uuid.UUID
}

type ClaimNextAgentWorkInput struct {
	DatabaseTools   DatabaseToolPlanner
	WorkerProcessID uuid.UUID
	LeaseDuration   time.Duration
}

type AgentWorkKind uint8

const (
	AgentWorkNone AgentWorkKind = iota
	AgentWorkModel
	AgentWorkTool
)

type ModelWorkKind string

const (
	ModelWorkStart    ModelWorkKind = "start"
	ModelWorkResume   ModelWorkKind = "resume"
	ModelWorkContinue ModelWorkKind = "continue"
)

type ClaimedModelWork struct {
	Prepared                 *PreparedNormalModelCall
	Kind                     ModelWorkKind
	ModelCallContextID       uuid.UUID
	SourceModelCallContextID uuid.UUID
	SourceModelOutputID      uuid.UUID
	TurnID                   uuid.UUID
	InputIDs                 []uuid.UUID
	OpeningEventSequence     int64
	AdmittedInputTurn        AdmittedAgentInputTurn
}

type ClaimedToolWork struct {
	Prepared           *PreparedToolWork
	TurnID             uuid.UUID
	ModelCallContextID uuid.UUID
	ModelOutputID      uuid.UUID
	SourceEventID      uuid.UUID
}

type ClaimedAgentWork struct {
	StepDisposition           StepDisposition
	RootAgentID               uuid.UUID
	LocalLeaseBudgetStartedAt time.Time
	OrgID                     uuid.UUID
	ProjectID                 uuid.UUID
	AgentID                   uuid.UUID
	Kind                      AgentWorkKind
	RuntimeLock               AgentRuntimeLockRecord
	Model                     ClaimedModelWork
	Tool                      ClaimedToolWork
}

type AdmittedAgentInputTurn struct {
	Inputs []AgentInputRecord
	Events []events.Event
	Turn   AgentTurnRecord
}

func (s *Store) ClaimNextAgentWork(
	ctx context.Context,
	input ClaimNextAgentWorkInput,
) (ClaimedAgentWork, bool, error) {
	return s.claimNextAgentWork(ctx, input, true)
}

func (s *Store) claimNextAgentWork(
	ctx context.Context, input ClaimNextAgentWorkInput, prepare bool,
) (ClaimedAgentWork, bool, error) {
	type executionResult struct {
		work  ClaimedAgentWork
		found bool
	}
	var selected agentexecution.AgentRoute
	var selectedToolOutput uuid.UUID
	result, err := agentexecution.Retry(ctx,
		"claim_next_agent_work",
		func(ctx context.Context) (executionResult, error) {
			selected = agentexecution.AgentRoute{}
			selectedToolOutput = uuid.Nil
			if input.WorkerProcessID == uuid.Nil {
				return executionResult{ClaimedAgentWork{}, false}, errors.New("worker process id is required")
			}
			if err := executionpolicy.ValidateLeaseDuration(input.LeaseDuration); err != nil {
				return executionResult{ClaimedAgentWork{}, false}, err
			}
			unit, err := s.cell.Begin(ctx)
			if err != nil {
				return executionResult{ClaimedAgentWork{}, false}, err
			}
			defer func() { _ = unit.Rollback(ctx) }()
			route, err := unit.ClaimAgent(ctx)
			if errors.Is(err, pgx.ErrNoRows) {
				return executionResult{ClaimedAgentWork{}, false}, storeerr.ErrNoClaimableAgentWakeup
			}
			if err != nil {
				return executionResult{ClaimedAgentWork{}, false}, err
			}
			selected = route
			h, err := unit.Agent(route)
			if err != nil {
				return executionResult{ClaimedAgentWork{}, false}, err
			}
			started := time.Now() //nolint:omnaralint // Monotonic lease budget.
			work, err := h.Claim(ctx, agentexecution.ClaimInput{WorkerID: input.WorkerProcessID, LeaseDuration: input.LeaseDuration, PrepareModel: prepare})
			if err != nil {
				return executionResult{ClaimedAgentWork{}, false}, err
			}
			if err := applyAdmissionDestination(ctx, unit, route.ProjectID, route.AgentID, work.Admission); err != nil {
				return executionResult{ClaimedAgentWork{}, false}, err
			}
			if tool := work.Selection.Tool; tool != nil {
				selectedToolOutput = tool.OutputID
			}
			claim, err := shapeClaimedWork(
				ctx, unit, route.ProjectID, route.AgentID, work, prepare && input.DatabaseTools != nil,
			)
			if err != nil {
				return executionResult{ClaimedAgentWork{}, false}, err
			}
			var completed []*toolCallTransaction
			if prepare && claim.Kind == AgentWorkTool {
				var next *agentexecution.ModelDecision
				completed, next, err = s.completeClaimedDatabaseTools(ctx, unit, claim, input.DatabaseTools)
				if err != nil {
					return executionResult{}, err
				}
				if next != nil {
					// One fair queue visit permits at most one model request.
					// No provider I/O runs inside this transaction.
					claim.Kind = AgentWorkModel
					claim.Model = shapeModelDecision(next)
					claim.Tool = ClaimedToolWork{}
				} else if len(completed) > 0 {
					claim.StepDisposition = StepFinished
				}
			}
			if prepare && claim.Kind == AgentWorkModel && claim.Model.Prepared == nil && claim.Model.Kind != ModelWorkResume {
				prepared, err := prepareExecutionModel(ctx, unit, PrepareNormalModelCallInput{
					ProjectID: claim.ProjectID, AgentID: claim.AgentID, RuntimeLockID: claim.RuntimeLock.ID,
					OpeningInputIDs: claim.Model.InputIDs, SourceModelCallContextID: claim.Model.SourceModelCallContextID,
					SourceModelOutputID: claim.Model.SourceModelOutputID,
				})
				if err != nil {
					return executionResult{}, err
				}
				claim.Model.Prepared = &prepared
			}
			claim.LocalLeaseBudgetStartedAt = started
			// Completed tool results identify this commit. They cannot establish
			// ownership of a model lease, which still follows ordinary recovery.
			if claim.StepDisposition == StepFinished && len(completed) > 0 {
				err = s.commitToolWork(ctx, unit, "claim agent work", route.ProjectID, route.AgentID, func(ctx context.Context) (bool, error) {
					for _, tool := range completed {
						ok, err := tool.resolveCommitted(ctx)
						if err != nil || !ok {
							return false, err
						}
					}
					return true, nil
				})
			} else {
				err = unit.Commit(ctx, "claim agent work")
			}
			if err != nil {
				return executionResult{}, err
			}
			return executionResult{claim, true}, nil
		})
	if selected.AgentID != uuid.Nil && ctx.Err() == nil && shouldDeferClaim(err) {
		deferred, deferErr := s.deferFailedClaim(ctx, selected, selectedToolOutput)
		if deferErr != nil {
			return ClaimedAgentWork{}, false, errors.Join(err, fmt.Errorf("defer failed claim: %w", deferErr))
		}
		if !deferred {
			return ClaimedAgentWork{}, false, err
		}
		return ClaimedAgentWork{}, false, &ClaimDeferredError{
			ProjectID: selected.ProjectID, AgentID: selected.AgentID, Cause: err,
		}
	}
	if err != nil {
		return ClaimedAgentWork{}, false, err
	}
	return result.work, result.found, nil
}

func (s *Store) deferFailedClaim(
	ctx context.Context, route agentexecution.AgentRoute, toolOutputID uuid.UUID,
) (bool, error) {
	if toolOutputID == uuid.Nil {
		return true, s.cell.DeferClaim(ctx, route.AgentID)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return agentexecution.Retry(ctx, "defer_tool_claim", func(ctx context.Context) (bool, error) {
		unit, h, err := beginExecution(ctx, s, route.ProjectID, route.AgentID, false, uuid.Nil)
		if errors.Is(err, storeerr.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		defer func() { _ = unit.Rollback(ctx) }()
		deferred, err := h.DeferToolClaim(ctx, toolOutputID)
		if err != nil || !deferred {
			return false, err
		}
		if err := unit.Commit(ctx, "defer tool claim"); err != nil {
			return false, err
		}
		return true, nil
	})
}

func (s *Store) ListQueuedBacklogInputs(
	ctx context.Context,
	input ListQueuedBacklogInputsInput,
) (ListQueuedBacklogInputsResult, error) {
	if input.ProjectID == uuid.Nil || input.AgentID == uuid.Nil {
		return ListQueuedBacklogInputsResult{}, errors.New("project id and agent id are required")
	}
	if input.Limit <= 0 {
		return ListQueuedBacklogInputsResult{}, errors.New("limit must be positive")
	}
	params := dbsqlc.ListQueuedBacklogInputsParams{
		ProjectID: input.ProjectID,
		AgentID:   input.AgentID,
		RowLimit:  int64(input.Limit) + 1,
	}
	if input.After.Set {
		mode := string(input.After.DeliveryMode)
		rank := input.After.InputRank
		queuedAt := input.After.QueuedAt
		id := input.After.ID
		params.CursorDeliveryMode = &mode
		params.CursorInputRank = &rank
		params.CursorQueuedAt = &queuedAt
		params.CursorID = &id
		params.CursorScheduledFor = input.After.ScheduledFor
	}
	rows, err := s.q.ListQueuedBacklogInputs(ctx, params)
	if err != nil {
		return ListQueuedBacklogInputsResult{}, fmt.Errorf("list queued backlog inputs: %w", err)
	}
	result := ListQueuedBacklogInputsResult{}
	if len(rows) > input.Limit {
		result.HasMore = true
		rows = rows[:input.Limit]
	}
	result.Inputs = make([]AgentInputRecord, 0, len(rows))
	inputIDs := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		record := agentInputRecordFromBacklogSQLC(row)
		result.Inputs = append(result.Inputs, record)
		inputIDs = append(inputIDs, record.ID)
	}
	contentBlocks, err := agentInputContentBlocks(ctx, s.q, input.ProjectID, input.AgentID, inputIDs)
	if err != nil {
		return ListQueuedBacklogInputsResult{}, err
	}
	for index := range result.Inputs {
		result.Inputs[index].ContentBlocks = contentBlocks[result.Inputs[index].ID]
	}
	return result, nil
}

func (s *Store) CancelQueuedBacklogInput(ctx context.Context, input CancelQueuedBacklogInputInput) error {
	return s.changeBacklog(ctx, input.ProjectID, input.AgentID,
		agentexecution.BacklogChange{ID: input.InputID, DeliveryMode: "queued", Cancel: true}, false)
}

func (s *Store) MoveQueuedBacklogInput(ctx context.Context, input MoveQueuedBacklogInputInput) error {
	return s.changeBacklog(
		ctx,
		input.ProjectID,
		input.AgentID,
		agentexecution.BacklogChange{
			ID:           input.InputID,
			DeliveryMode: "queued",
			Position:     string(input.Position),
			BeforeID:     input.AnchorInputID,
		},
		false,
	)
}
