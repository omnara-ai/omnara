package httpapi

import (
	"context"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/stretchr/testify/require"
)

func TestHistoryQueueRotatesOrganizationsAndPreservesArrivalOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newHistoryQueue("bulk", 3, 8, time.Second)
		a, b, c := uuid.New(), uuid.New(), uuid.New()
		first, err := q.reserve(t.Context(), a)
		require.NoError(t, err)
		require.NoError(t, first.acquire(t.Context()))

		order := make(chan int, 6)
		for i, org := range []uuid.UUID{a, a, b, b, c, c} {
			read, err := q.reserve(t.Context(), org)
			require.NoError(t, err)
			go func() {
				defer read.release()
				if err := read.acquire(t.Context()); err != nil {
					t.Error(err)
					return
				}
				order <- i
			}()
			synctest.Wait()
		}
		require.Empty(t, order)
		first.yield()
		synctest.Wait()
		close(order)
		var got []int
		for i := range order {
			got = append(got, i)
		}
		require.Equal(t, []int{2, 4, 0, 3, 5, 1}, got)
		require.Equal(t, 1, q.outstanding, "a slow writer keeps only its reservation")
		first.release()
		require.Empty(t, q.orgs)
		require.Empty(t, q.rotation)
	})
}

func TestHistoryQueueCleansUpOnTimeoutAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newHistoryQueue("small", 3, 4, time.Second)
		a, b := uuid.New(), uuid.New()
		first, err := q.reserve(t.Context(), a)
		require.NoError(t, err)
		require.NoError(t, first.acquire(t.Context()))
		wait := func(ctx context.Context, org uuid.UUID) <-chan error {
			read, err := q.reserve(ctx, org)
			require.NoError(t, err)
			done := make(chan error, 1)
			go func() {
				defer read.release()
				done <- read.acquire(ctx)
			}()
			synctest.Wait()
			return done
		}
		ctx, cancel := context.WithCancel(t.Context())
		same := wait(ctx, a)
		other := wait(ctx, b)
		timeout, err := q.reserve(t.Context(), b)
		require.NoError(t, err)
		cancel()
		require.ErrorIs(t, <-same, context.Canceled)
		require.ErrorIs(t, <-other, context.Canceled)
		require.Equal(t, historyBusy(), timeout.acquire(t.Context()))
		ctx, cancel = context.WithCancel(t.Context())
		racing := wait(ctx, b)
		next := wait(t.Context(), a)
		first.release()
		cancel()
		if err := <-racing; err != nil {
			require.ErrorIs(t, err, context.Canceled)
		}
		require.NoError(t, <-next, "timed out reads must leave rotation before writing their error")
		timeout.release()
		synctest.Wait()
		require.Zero(t, q.outstanding)
		require.Empty(t, q.orgs)
		require.Empty(t, q.rotation)
	})
}

func TestHistoryPageBoundsActiveQuery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newHistoryQueue("bulk", 1, 2, time.Second)
		load := func(ctx context.Context) (*openapi.ListAgentEventsResponse, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		stalled := historyJSON(t.Context(), q, uuid.New(), load)
		w := httptest.NewRecorder()
		require.Equal(t, historyBusy(), stalled(w))
		require.Equal(t, "1", w.Header().Get("Retry-After"))
		next := historyJSON(t.Context(), q, uuid.New(), func(context.Context) (*openapi.ListAgentEventsResponse, error) {
			return &openapi.ListAgentEventsResponse{}, nil
		})
		require.NoError(t, next(httptest.NewRecorder()))
		require.Zero(t, q.outstanding)
	})
}
