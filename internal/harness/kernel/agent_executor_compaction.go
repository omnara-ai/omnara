package kernel

import (
	"context"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/compaction"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelretry"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

func (e AgentExecutor) executeCompaction(
	ctx context.Context,
	input ModelWorkExecution,
	resolver model.Resolver,
	plan compaction.Plan,
	prefetched *compaction.PrefetchedContext,
	claim executionstore.ModelCallClaim,
) error {
	runner := compaction.Runner{
		Store:           e.Store.Execution(),
		Resolver:        resolver,
		Now:             e.Now,
		ModelRetryDelay: e.ModelRetryDelay,
	}
	result, err := runner.RunClaimed(ctx, compaction.RunInput{
		Plan:                 plan,
		TurnID:               input.TurnID,
		OpeningInputIDs:      input.InputIDs,
		OpeningEventSequence: input.OpeningEventSequence,
		RuntimeLockID:        input.RuntimeLockID,
		SafetyIdentifier:     e.safetyIdentifier(input.OrgID),
		Prefetched:           prefetched,
	}, claim)
	if err != nil {
		return err
	}
	if result.State == compaction.RunTerminal {
		e.notifyModelFailure(ctx, input)
	}
	return nil
}

func (e AgentExecutor) resumeCompactionContext(
	ctx context.Context,
	input ModelWorkExecution,
	resolver model.Resolver,
	contextRow executionstore.ModelCallContextRecord,
) error {
	if contextRow.SourceEventSequenceEnd == nil {
		return fmt.Errorf("active compaction context has no source range: %w", storeerr.ErrStateTransitionConflict)
	}
	claim, err := e.Store.Execution().ClaimNextModelCallContext(ctx, executionstore.ClaimNextModelCallContextInput{
		ProjectID: contextRow.ProjectID, AgentID: contextRow.AgentID,
		PredecessorModelCallContextID: contextRow.ID, RuntimeLockID: input.RuntimeLockID,
	})
	if err != nil || !claim.Created {
		return err
	}
	contextRow = claim.Context
	sourceStart := int64(1)
	checkpoint, found, err := e.Store.Execution().GetLatestApplicableContextCheckpoint(
		ctx,
		contextRow.ProjectID,
		contextRow.AgentID,
		contextRow.InputEventSequence,
	)
	if err != nil {
		return err
	}
	if found {
		sourceStart = checkpoint.SummarizedThroughEventSequence + 1
	}
	return e.executeCompaction(
		ctx,
		input,
		resolver,
		compaction.Plan{
			ProjectID:          contextRow.ProjectID,
			AgentID:            contextRow.AgentID,
			InputEventSequence: contextRow.InputEventSequence,
			EventSequenceStart: sourceStart,
			EventSequenceEnd:   *contextRow.SourceEventSequenceEnd,
		},
		nil,
		claim,
	)
}

// planCompactionForContext also returns the planning reads the compaction run
// can reuse for the returned plan.
func (e AgentExecutor) planCompactionForContext(
	ctx context.Context,
	contextRow executionstore.ModelCallContextRecord,
	client model.Client,
	input ModelWorkExecution,
	scope *modelStepScope,
) (compaction.Plan, *compaction.PrefetchedContext, bool, error) {
	frontier := contextRow.InputEventSequence
	checkpoint, hasCheckpoint, err := e.checkpointReader(scope).GetLatestApplicableContextCheckpoint(
		ctx,
		contextRow.ProjectID,
		contextRow.AgentID,
		frontier,
	)
	if err != nil {
		return compaction.Plan{}, nil, false, err
	}
	summarizedThrough := int64(0)
	if hasCheckpoint {
		summarizedThrough = checkpoint.SummarizedThroughEventSequence
	}
	if frontier <= summarizedThrough+1 {
		return compaction.Plan{}, nil, false, nil
	}
	groups, err := e.Store.Execution().ListCompactionAtomicGroups(
		ctx,
		contextRow.ProjectID,
		contextRow.AgentID,
		summarizedThrough,
		frontier,
	)
	if err != nil {
		return compaction.Plan{}, nil, false, err
	}
	atomicGroups := make([]compaction.AtomicGroup, 0, len(groups))
	for _, group := range groups {
		atomicGroups = append(atomicGroups, compaction.AtomicGroup{
			Kind:          group.Kind,
			StartSequence: group.StartSequence,
			EndSequence:   group.EndSequence,
		})
	}
	events, err := loadContextEventsForCompaction(
		ctx,
		e.Store.Execution(),
		contextRow.ProjectID,
		contextRow.AgentID,
		summarizedThrough,
		frontier,
	)
	if err != nil {
		return compaction.Plan{}, nil, false, err
	}
	if len(events) < 2 {
		return compaction.Plan{}, nil, false, nil
	}
	capabilities := model.CapabilitiesForClient(client)
	var requestPolicy model.RequestPolicy
	if scope != nil && scope.policy != nil && scope.contextID == contextRow.ID {
		// The step already derived this policy for the same context and client.
		requestPolicy = *scope.policy
	} else {
		requestPolicy, err = modelretry.RequestPolicyForModelCall(
			ctx,
			e.Store.Execution(),
			contextRow.ProjectID,
			contextRow.AgentID,
			contextRow.ID,
			model.RequestPolicyFromCapabilities(capabilities),
		)
		if err != nil {
			return compaction.Plan{}, nil, false, err
		}
	}
	recentTailTargetTokens := compaction.RecentTailTargetTokens(
		model.UsableInputTokensForRequest(capabilities, requestPolicy),
	)
	retainFrom := retainFromForRecentEvents(events, recentTailTargetTokens)
	maxRetainFrom := frontier + 1
	if modelCallOpeningRequiresVerbatimRetention(
		events,
		summarizedThrough,
		input.OpeningEventSequence,
	) {
		if retainFrom > input.OpeningEventSequence {
			retainFrom = input.OpeningEventSequence
		}
		maxRetainFrom = input.OpeningEventSequence
	}
	boundaryInput := compaction.RetainBoundaryInput{
		SourceEventSequenceStart:  summarizedThrough + 1,
		DesiredRetainFromSequence: retainFrom,
		DesiredRetainTokens:       recentTailTargetTokens,
		MaximumRetainFromSequence: maxRetainFrom,
		Events:                    events,
		AtomicGroups:              atomicGroups,
	}
	retainFrom, ok, err := compaction.SelectRetainFromEventSequence(boundaryInput)
	if err != nil {
		return compaction.Plan{}, nil, false, err
	}
	if !ok {
		return compaction.Plan{}, nil, false, nil
	}
	boundaryInput.DesiredRetainFromSequence = retainFrom
	projectionSummary := "[Earlier conversation compacted.]"
	if hasCheckpoint {
		projectionSummary = checkpoint.Summary + "\n\n[Additional closed history compacted.]"
	}
	budgetRetainFrom, fitsEstimate, snapshot, err := e.clampRetainFromToModelBudget(
		ctx,
		contextRow,
		client,
		input,
		boundaryInput,
		projectionSummary,
		requestPolicy,
		scope,
	)
	if err != nil {
		return compaction.Plan{}, nil, false, err
	}
	if fitsEstimate {
		retainFrom = budgetRetainFrom
	}
	plan, ok, err := compaction.PlanCheckpoint(compaction.PlanInput{
		ProjectID:                      contextRow.ProjectID,
		AgentID:                        contextRow.AgentID,
		InputEventSequence:             frontier,
		SummarizedThroughEventSequence: summarizedThrough,
		RetainFromEventSequence:        retainFrom,
		AtomicGroups:                   atomicGroups,
	})
	if err != nil || !ok {
		return plan, nil, ok, err
	}
	prefetched := &compaction.PrefetchedContext{
		ProjectID:          contextRow.ProjectID,
		AgentID:            contextRow.AgentID,
		InputEventSequence: frontier,
		EventSequenceStart: summarizedThrough + 1,
		SourceEvents:       events,
		AtomicGroups:       groups,
		ConfigSnapshot:     &snapshot,
	}
	if hasCheckpoint {
		prefetched.PriorCheckpoint = &checkpoint
	}
	return plan, prefetched, true, nil
}

func (e AgentExecutor) clampRetainFromToModelBudget(
	ctx context.Context,
	contextRow executionstore.ModelCallContextRecord,
	client model.Client,
	input ModelWorkExecution,
	boundaryInput compaction.RetainBoundaryInput,
	projectionSummary string,
	requestPolicy model.RequestPolicy,
	scope *modelStepScope,
) (int64, bool, executionstore.AgentConfigSnapshotRecord, error) {
	candidates, err := compaction.RetainFromEventSequenceCandidates(boundaryInput)
	if err != nil {
		return 0, false, executionstore.AgentConfigSnapshotRecord{}, err
	}
	snapshot, err := e.agentConfigAtWatermark(ctx, contextRow, scope)
	if err != nil {
		return 0, false, executionstore.AgentConfigSnapshotRecord{}, err
	}
	verified, err := modelcontext.VerifySnapshot(snapshot)
	if err != nil {
		return 0, false, executionstore.AgentConfigSnapshotRecord{}, err
	}
	builder := e.contextBuilder()
	if scope != nil {
		builder = scope.builder
	}
	retainFrom, fits, err := firstFittingRetainFrom(
		candidates,
		boundaryInput.DesiredRetainFromSequence,
		func(retainFrom int64) (bool, error) {
			bundle, buildErr := builder.Build(ctx, modelcontext.BuildInput{
				ProjectID:                  contextRow.ProjectID,
				AgentID:                    contextRow.AgentID,
				TurnID:                     input.TurnID,
				OpeningInputIDs:            input.InputIDs,
				Now:                        input.Now,
				AgentConfigSnapshot:        verified,
				MediaProjector:             model.MediaProjectorForClient(client),
				TextAttachmentBudgetTokens: model.TextAttachmentBudgetTokens(client),
				CheckpointOverride: &modelcontext.CheckpointRef{
					SummarizedThroughEventSequence: retainFrom - 1,
					Summary:                        projectionSummary,
				},
			})
			if buildErr != nil {
				return false, buildErr
			}
			prepared, prepareErr := model.PrepareForSend(
				ctx,
				client,
				model.PrepareForSendInput{
					Context:     bundle,
					Policy:      requestPolicy,
					ErrorSource: modelErrorSourceForClient(client),
				},
			)
			if prepareErr != nil {
				return false, prepareErr
			}
			return prepared.InputBudget.Fits(), nil
		},
	)
	return retainFrom, fits, snapshot, err
}

// checkpointReader reads checkpoints through the step cache when one is
// active.
func (e AgentExecutor) checkpointReader(scope *modelStepScope) interface {
	GetLatestApplicableContextCheckpoint(
		context.Context, uuid.UUID, uuid.UUID, int64,
	) (executionstore.ContextCheckpointRecord, bool, error)
} {
	if scope != nil && scope.store != nil {
		return scope.store
	}
	return e.Store.Execution()
}

// agentConfigAtWatermark captures the agent config at contextRow's watermark,
// reusing the step's capture of the same watermark.
func (e AgentExecutor) agentConfigAtWatermark(
	ctx context.Context,
	contextRow executionstore.ModelCallContextRecord,
	scope *modelStepScope,
) (executionstore.AgentConfigSnapshotRecord, error) {
	if scope != nil && scope.snapshot != nil && scope.contextID == contextRow.ID &&
		scope.snapshot.InputEventSequence == contextRow.InputEventSequence {
		return *scope.snapshot, nil
	}
	return e.Store.Execution().CaptureAgentConfigForEventWatermark(
		ctx,
		contextRow.ProjectID,
		contextRow.AgentID,
		contextRow.InputEventSequence,
	)
}

func firstFittingRetainFrom(
	candidates []int64,
	desired int64,
	fits func(int64) (bool, error),
) (int64, bool, error) {
	low := sort.Search(len(candidates), func(index int) bool { return candidates[index] >= desired })
	high := len(candidates) - 1
	best := -1
	for low <= high {
		mid := low + (high-low)/2
		ok, err := fits(candidates[mid])
		if err != nil {
			return 0, false, err
		}
		if ok {
			best = mid
			high = mid - 1
			continue
		}
		low = mid + 1
	}
	if best < 0 {
		return 0, false, nil
	}
	return candidates[best], true, nil
}

func modelCallOpeningRequiresVerbatimRetention(
	events []executionstore.CompactionSourceEventRecord,
	summarizedThrough, openingEventSequence int64,
) bool {
	if openingEventSequence <= summarizedThrough {
		return false
	}
	return compaction.OpeningEventsRequireVerbatimRetention(events, openingEventSequence)
}

func loadContextEventsForCompaction(
	ctx context.Context,
	store interface {
		ListCompactionSourceEvents(
			context.Context,
			uuid.UUID,
			uuid.UUID,
			int64,
			int32,
		) ([]executionstore.CompactionSourceEventRecord, error)
	},
	projectID, agentID uuid.UUID,
	afterSequence, watermark int64,
) ([]executionstore.CompactionSourceEventRecord, error) {
	var records []executionstore.CompactionSourceEventRecord
	after := afterSequence
	for after < watermark {
		page, err := store.ListCompactionSourceEvents(ctx, projectID, agentID, after, 500)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		for _, event := range page {
			if event.Sequence > watermark {
				return records, nil
			}
			records = append(records, event)
			after = event.Sequence
		}
		if len(page) < 500 || after >= watermark {
			break
		}
	}
	return records, nil
}

func retainFromForRecentEvents(events []executionstore.CompactionSourceEventRecord, recentTailTargetTokens int) int64 {
	if len(events) == 0 {
		return 0
	}
	if recentTailTargetTokens <= 0 {
		return events[len(events)-1].Sequence
	}
	tokens := 0
	retainFrom := events[len(events)-1].Sequence
	for index := len(events) - 1; index >= 0; index-- {
		retainFrom = events[index].Sequence
		tokens += compaction.EstimateSourceEventTokens(events[index])
		if tokens >= recentTailTargetTokens {
			break
		}
	}
	return retainFrom
}
