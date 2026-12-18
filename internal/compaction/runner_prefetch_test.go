package compaction

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

type countingCompactionStore struct {
	*fakeStore
	sourceAfters    []int64
	sourceLimits    []int32
	sourceRows      int
	checkpointCalls int
	captureCalls    int
	groupCalls      int
}

func (s *countingCompactionStore) ListCompactionSourceEvents(
	ctx context.Context,
	projectID, agentID uuid.UUID,
	afterSequence int64,
	limit int32,
) ([]executionstore.CompactionSourceEventRecord, error) {
	s.sourceAfters = append(s.sourceAfters, afterSequence)
	s.sourceLimits = append(s.sourceLimits, limit)
	rows, err := s.fakeStore.ListCompactionSourceEvents(ctx, projectID, agentID, afterSequence, limit)
	s.sourceRows += len(rows)
	return rows, err
}

func (s *countingCompactionStore) GetLatestApplicableContextCheckpoint(
	ctx context.Context,
	projectID, agentID uuid.UUID,
	maxEventSequence int64,
) (executionstore.ContextCheckpointRecord, bool, error) {
	s.checkpointCalls++
	return s.fakeStore.GetLatestApplicableContextCheckpoint(ctx, projectID, agentID, maxEventSequence)
}

func (s *countingCompactionStore) CaptureAgentConfigForEventWatermark(
	ctx context.Context,
	projectID, agentID uuid.UUID,
	watermark int64,
) (executionstore.AgentConfigSnapshotRecord, error) {
	s.captureCalls++
	return s.fakeStore.CaptureAgentConfigForEventWatermark(ctx, projectID, agentID, watermark)
}

func (s *countingCompactionStore) ListCompactionAtomicGroups(
	ctx context.Context,
	projectID, agentID uuid.UUID,
	lastCheckpointEnd, inputEventSequence int64,
) ([]executionstore.CompactionAtomicGroupRecord, error) {
	s.groupCalls++
	return s.fakeStore.ListCompactionAtomicGroups(ctx, projectID, agentID, lastCheckpointEnd, inputEventSequence)
}

// witnessCompactionStore needs the later tool result as a boundary witness for
// the answered opening input at sequence 2.
func witnessCompactionStore() *fakeStore {
	turnID := testIDN(820)
	oldOutput := textCompactionEvent(1, strings.Repeat("older closed output ", 40))
	oldOutput.TurnID = testIDN(821)
	answeredInput := textCompactionEvent(2, strings.Repeat("answered opening input ", 40))
	answeredInput.Kind = string(events.KindAgentInput)
	answeredInput.IsOpeningEvent = true
	answeredInput.TurnID = turnID
	toolOutput := textCompactionEvent(3, "tool group output")
	toolOutput.TurnID = turnID
	toolResult := textCompactionEvent(4, "tool group result")
	toolResult.Kind = string(events.KindToolResult)
	toolResult.TurnID = turnID
	return &fakeStore{
		events: []executionstore.CompactionSourceEventRecord{oldOutput, answeredInput, toolOutput, toolResult},
		atomicGroups: []executionstore.CompactionAtomicGroupRecord{{
			Kind: "tool_call_result", StartSequence: 3, EndSequence: 4,
		}},
	}
}

func runCountedCompaction(
	t *testing.T,
	store *countingCompactionStore,
	input RunInput,
) (RunResult, *summaryModel) {
	t.Helper()
	client := &summaryModel{results: []summaryResult{{
		response: completeSummaryResponse("Concise checkpoint for the answered request."),
	}}}
	runner := Runner{Store: store, Resolver: compactionResolver(client)}
	store.clock = runner.now
	result, err := runner.RunClaimed(context.Background(), input, store.addStartedClaim(input))
	require.NoError(t, err, "run compaction")
	require.Equal(t, RunCompleted, result.State, "run result = %+v", result)
	require.NotNil(t, result.Checkpoint, "run result = %+v", result)
	require.Len(t, client.requests, 1, "provider requests")
	return result, client
}

func TestRunnerLoadsOnlyTheWitnessTailAfterTheSourceRange(t *testing.T) {
	store := &countingCompactionStore{fakeStore: witnessCompactionStore()}
	result, client := runCountedCompaction(t, store, runInput(testPlan(1, 2, 4)))
	require.Equal(t, int64(2), result.Checkpoint.SummarizedThroughEventSequence, "summarized through")
	require.Equal(t, []int64{0, 2}, store.sourceAfters,
		"source events are loaded once from the source start and once after the source end")
	require.Equal(t, []int32{2, 2}, store.sourceLimits,
		"each range read bounds its page limit so tail events are not fetched and discarded")
	require.Equal(t, 4, store.sourceRows, "each event in 1..4 is fetched once across both reads")
	require.Contains(t, string(client.requests[0].ProviderRequest), "answered opening input", "source prompt")
	require.NotContains(t, string(client.requests[0].ProviderRequest), "tool group", "source prompt")
}

func TestRunnerReusesPrefetchedPlanningReads(t *testing.T) {
	baseline := &countingCompactionStore{fakeStore: witnessCompactionStore()}
	_, baselineClient := runCountedCompaction(t, baseline, runInput(testPlan(1, 2, 4)))

	store := &countingCompactionStore{fakeStore: witnessCompactionStore()}
	snapshot, err := store.fakeStore.CaptureAgentConfigForEventWatermark(
		context.Background(), testProjectID, testAgentID, 4,
	)
	require.NoError(t, err, "capture snapshot")
	input := runInput(testPlan(1, 2, 4))
	input.Prefetched = &PrefetchedContext{
		ProjectID:          testProjectID,
		AgentID:            testAgentID,
		InputEventSequence: 4,
		EventSequenceStart: 1,
		SourceEvents:       store.events,
		AtomicGroups:       store.atomicGroups,
		ConfigSnapshot:     &snapshot,
	}
	result, client := runCountedCompaction(t, store, input)
	require.Equal(t, int64(2), result.Checkpoint.SummarizedThroughEventSequence, "summarized through")
	require.Empty(t, store.sourceAfters, "prefetched source events should not be reloaded")
	require.Zero(t, store.checkpointCalls, "prefetched prior checkpoint should not be reloaded")
	require.Zero(t, store.captureCalls, "prefetched config snapshot should not be reloaded")
	require.Equal(t, 1, store.groupCalls, "atomic groups through an earlier source end are still loaded")
	require.Equal(t, string(baselineClient.requests[0].ProviderRequest), string(client.requests[0].ProviderRequest),
		"prefetched compaction request")
}

func TestRunnerReusesPrefetchedAtomicGroupsWhenSourceEndsAtFrontier(t *testing.T) {
	store := &countingCompactionStore{fakeStore: &fakeStore{events: []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(1, strings.Repeat("User asked for a detailed status. ", 20)),
		textCompactionEvent(2, strings.Repeat("Assistant reported completed work and next steps. ", 20)),
	}}}
	plan := testPlan(1, 2, 2)
	plan.InputEventSequence = 2
	input := runInput(plan)
	input.OpeningEventSequence = 1
	input.Prefetched = &PrefetchedContext{
		ProjectID:          testProjectID,
		AgentID:            testAgentID,
		InputEventSequence: 2,
		EventSequenceStart: 1,
		SourceEvents:       store.events,
		AtomicGroups:       []executionstore.CompactionAtomicGroupRecord{},
	}
	runCountedCompaction(t, store, input)
	require.Empty(t, store.sourceAfters, "prefetched source events should not be reloaded")
	require.Zero(t, store.groupCalls, "prefetched atomic groups should not be reloaded")
	require.Zero(t, store.checkpointCalls, "prefetched prior checkpoint should not be reloaded")
	require.Equal(t, 1, store.captureCalls, "missing prefetched snapshot is loaded")
}

func TestRunnerIgnoresPrefetchedContextForAnotherPlan(t *testing.T) {
	for name, mutate := range map[string]func(*PrefetchedContext){
		"frontier":     func(p *PrefetchedContext) { p.InputEventSequence = 5 },
		"source start": func(p *PrefetchedContext) { p.EventSequenceStart = 2 },
		"agent":        func(p *PrefetchedContext) { p.AgentID = testIDN(830) },
		"prior": func(p *PrefetchedContext) {
			p.PriorCheckpoint = &executionstore.ContextCheckpointRecord{SummarizedThroughEventSequence: 1}
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := &countingCompactionStore{fakeStore: witnessCompactionStore()}
			prefetched := &PrefetchedContext{
				ProjectID:          testProjectID,
				AgentID:            testAgentID,
				InputEventSequence: 4,
				EventSequenceStart: 1,
				AtomicGroups:       store.atomicGroups,
			}
			mutate(prefetched)
			input := runInput(testPlan(1, 2, 4))
			input.Prefetched = prefetched
			runCountedCompaction(t, store, input)
			require.Equal(t, []int64{0, 2}, store.sourceAfters, "mismatched prefetched events are not used")
			require.Equal(t, 1, store.checkpointCalls, "mismatched prefetched checkpoint is not used")
			require.Equal(t, 1, store.captureCalls, "mismatched prefetched snapshot is not used")
		})
	}
}

func TestClosedEventRangeRequiresEverySequence(t *testing.T) {
	events := []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(1, "one"), textCompactionEvent(2, "two"), textCompactionEvent(4, "four"),
	}
	got, err := closedEventRange(1, 2, events)
	require.NoError(t, err, "closed prefix")
	require.Equal(t, events[:2], got, "closed prefix")
	_, err = closedEventRange(1, 3, events)
	require.EqualError(t, err, "compaction source range 1..3 is not closed", "short range")
	_, err = closedEventRange(1, 4, events, []executionstore.CompactionSourceEventRecord{textCompactionEvent(5, "five")})
	require.EqualError(t, err, "compaction source range 1..4 is not closed", "gap")
	_, err = closedEventRange(1, 4, events[:2], events[2:3], []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(3, "three"),
	})
	require.EqualError(t, err, "compaction source range missing event sequence 3", "out of order")
}
