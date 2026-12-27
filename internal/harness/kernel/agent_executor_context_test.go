package kernel

import (
	"testing"

	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestModelCallOpeningRequiresVerbatimRetention(t *testing.T) {
	t.Parallel()

	unanswered := []executionstore.CompactionSourceEventRecord{{Sequence: 11, Kind: string(events.KindAgentInput)}}
	require.True(t, modelCallOpeningRequiresVerbatimRetention(unanswered, 10, 11),
		"unanswered opening after the checkpoint was not protected")
	require.False(t, modelCallOpeningRequiresVerbatimRetention(unanswered, 11, 11),
		"opening already represented by the checkpoint was protected again")

	answered := append(unanswered, executionstore.CompactionSourceEventRecord{
		Sequence: 12,
		Kind:     string(events.KindModelOutput),
	})
	require.False(t, modelCallOpeningRequiresVerbatimRetention(answered, 10, 11),
		"opening followed by a model output was treated as unanswered")
}
