package executionstore

import (
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestPrepareCreateAgentContentInputRejectsQueuedInteractionCancellation(t *testing.T) {
	t.Parallel()

	_, err := prepareCreateAgentContentInput(CreateAgentContentInputInput{CancelOpenInteractions: true})
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "queued cancellation option error = %v, want ErrInvalidRequest",
		err)
}
