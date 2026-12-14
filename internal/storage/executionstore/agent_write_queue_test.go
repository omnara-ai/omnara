package executionstore

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestAgentWriteQueueBoundsAndCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var queue agentWriteQueue
		project, agent := uuid.New(), uuid.New()
		release, err := queue.acquire(t.Context(), project, agent)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, maxAgentWriteWaiters)
		for range maxAgentWriteWaiters {
			go func() {
				unlock, err := queue.acquire(ctx, project, agent)
				if err == nil {
					unlock()
				}
				done <- err
			}()
		}
		synctest.Wait()
		require.Empty(t, done)
		_, err = queue.acquire(t.Context(), project, agent)
		require.ErrorIs(t, err, storeerr.ErrAgentWriteQueueFull)
		other, err := queue.acquire(t.Context(), uuid.New(), agent)
		require.NoError(t, err)
		other()
		cancel()
		for range maxAgentWriteWaiters {
			require.ErrorIs(t, <-done, context.Canceled)
		}

		// A fresh waiter can still take over from the original holder.
		go func() {
			unlock, err := queue.acquire(t.Context(), project, agent)
			if err == nil {
				unlock()
			}
			done <- err
		}()
		synctest.Wait()
		require.Empty(t, done)
		release()
		require.NoError(t, <-done)
		require.Empty(t, queue.entries)
	})
}
