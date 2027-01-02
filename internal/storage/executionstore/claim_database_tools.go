package executionstore

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

// Only used by read-only plans while the same transaction holds the caller
// lock. Ordinary dispatch must refresh access after acquiring its locks.
type claimedToolRead struct {
	call   ToolCallRecord
	config *AgentConfigRecord
	caller agentToolCaller
}

type DatabaseToolPlan func(context.Context, *ToolCallReader) (ToolCallCompletionInput, bool, error)

type DatabaseToolPlanner func(ClaimedAgentWork, ToolCallRecord) (DatabaseToolPlan, bool, error)

func (s *Store) completeClaimedDatabaseTools(
	ctx context.Context, unit *agentexecution.Unit, claim ClaimedAgentWork, planner DatabaseToolPlanner,
) ([]*toolCallTransaction, *agentexecution.ClaimedWork, error) {
	if planner == nil || claim.Tool.Prepared == nil || claim.Tool.Prepared.FirstCall == nil {
		return nil, nil, nil
	}
	prepared := claim.Tool.Prepared
	if prepared.databaseBlocked || len(prepared.databaseRows) == 0 {
		return nil, nil, nil
	}
	rows := prepared.databaseRows
	first := &rows[0]
	caller := agentToolCaller{
		ID: first.AgentID, ProjectID: first.ProjectID, ParentAgentID: storeutil.IDFromPtr(first.CallerParentID),
		State: AgentState(first.CallerState), CurrentConfigID: first.CallerConfigID,
	}
	plans := make([]DatabaseToolPlan, len(rows))
	transactions := make([]*toolCallTransaction, len(rows))
	q := dbsqlc.New(unit.DB())
	var err error
	for i := range rows {
		row := &rows[i]
		call := claimedToolCallRecord(row, claim.Tool)
		if call.Type != "built_in" || call.State != ToolCallStateAwaitingAuthorization && call.State != ToolCallStateReady {
			return nil, nil, nil
		}
		if row.AgentID != claim.AgentID || row.ProjectID != claim.ProjectID || row.ModelOutputID != claim.Tool.ModelOutputID {
			return nil, nil, storeerr.ErrStateTransitionConflict
		}
		var eligible bool
		plans[i], eligible, err = planner(claim, call)
		if err != nil || !eligible {
			return nil, nil, databaseToolFallbackError(err)
		}
		if plans[i] == nil {
			return nil, nil, errors.New("database tool planner returned no plan")
		}
		transactions[i] = &toolCallTransaction{
			unit: unit, store: s, tx: unit.DB(), q: q, notifications: unit.Notifications(),
			input: ExecuteToolCallInput{
				RootAgentID: claim.RootAgentID, ProjectID: claim.ProjectID, AgentID: claim.AgentID,
				RuntimeLockID: claim.RuntimeLock.ID, ToolCallID: call.ID, Authorize: true,
				BatchOutputID: claim.Tool.ModelOutputID, RequireCompletion: true,
			},
			observedState: call.State, claimedRead: &claimedToolRead{call: call, config: &prepared.Config, caller: caller},
		}
	}
	completions := make([]ToolCallCompletionInput, len(plans))
	for i, plan := range plans {
		var complete bool
		completions[i], complete, err = plan(ctx, &ToolCallReader{transaction: transactions[i]})
		if err != nil || !complete {
			return nil, nil, databaseToolFallbackError(err)
		}
	}
	h, err := unit.Handle(claim.ProjectID, claim.AgentID)
	if err != nil {
		return nil, nil, err
	}
	complete := func() error {
		for i, tx := range transactions {
			if _, err := tx.completeToolCall(ctx, completions[i]); err != nil {
				return err
			}
			if !tx.applied {
				return storeerr.ErrStateTransitionConflict
			}
		}
		return nil
	}
	if prepared.wholeBatch {
		next, err := h.CompleteClaimedToolBatch(ctx,
			agentexecution.RuntimeRecord(claim.RuntimeLock), claim.Tool.ModelOutputID,
			prepared.databaseRows, complete)
		if err != nil {
			return nil, nil, err
		}
		return transactions, next, nil
	}
	if err := complete(); err != nil {
		return nil, nil, err
	}
	finished, transferred, err := h.FinishToolBatch(ctx, claim.RuntimeLock.ID, claim.Tool.ModelOutputID)
	if err != nil {
		return nil, nil, err
	}
	if !finished || transferred {
		return nil, nil, errors.New("database tool batch did not finish its claim")
	}
	return transactions, nil, nil
}

func databaseToolFallbackError(err error) error {
	var postgres *pgconn.PgError
	if shouldDeferClaim(err) && !errors.As(err, &postgres) &&
		!errors.Is(err, agentexecution.ErrUnitAborted) && !errors.Is(err, agentexecution.ErrUnitClosed) {
		return nil
	}
	return err
}
