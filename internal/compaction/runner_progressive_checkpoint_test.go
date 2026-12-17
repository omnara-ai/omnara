package compaction

import (
	"context"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestRunnerCheckpointControlEventDoesNotMakeOpeningCompactable(t *testing.T) {
	checkpointEvent := textCompactionEvent(3, "checkpoint control event")
	checkpointEvent.Kind = string(events.KindContextCheckpoint)
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(1, "old completed state"),
		textCompactionEvent(2, "current unanswered opening input"),
		checkpointEvent,
	}}
	input := runInput(testPlan(1, 2, 3))
	input.OpeningEventSequence = 2

	_, err := testRunner(store, &summaryModel{}).RunClaimed(context.Background(), input, store.addStartedClaim(input))
	require.Error(t, err, "checkpoint control opening protection error")
	require.Contains(t, err.Error(), "retain unanswered opening events", "checkpoint control opening protection error")

}

func TestRunnerUsesPriorCumulativeCheckpointAndNextClosedRange(t *testing.T) {
	store := &fakeStore{
		priorCheckpoint: &executionstore.ContextCheckpointRecord{
			ID: testIDN(800), SummarizedThroughEventSequence: 2,
			CheckpointEventSequence: 3, Summary: "Earlier cumulative state.",
		},
		events: []executionstore.CompactionSourceEventRecord{
			mustCompactionEvent(3, string(events.KindContextCheckpoint), "published", nil),
			textCompactionEvent(4, strings.Repeat("New durable fact. ", 30)),
			textCompactionEvent(5, strings.Repeat("New next step. ", 30)),
		},
	}
	client := &summaryModel{}
	compactionInput := runInput(testPlan(3, 5, 5))
	result, err := testRunner(store, client).
		RunClaimed(context.Background(), compactionInput, store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run cumulative compaction")
	require.NotNil(t, result.Checkpoint, "checkpoint lineage")
	require.Equal(t, int64(5), result.Checkpoint.SummarizedThroughEventSequence, "checkpoint lineage")
	prompt := string(client.preparedBundles[0].Messages[0].Content)
	require.Contains(t, prompt, "Earlier cumulative state.",
		"prompt omitted prior cumulative checkpoint: %s", prompt)
	require.NotContains(t, prompt, "context_checkpoint", "prompt rendered checkpoint control or omitted new content")
	require.Contains(t, prompt, "New durable fact.", "prompt rendered checkpoint control or omitted new content")
}
