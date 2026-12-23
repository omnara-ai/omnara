package skillops

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/blobstore"
	log "github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/require"
)

type purgeStore struct {
	blobstore.Store
	remove func(context.Context) error
}

func (s purgeStore) DeleteBlob(ctx context.Context, _ string) error {
	return s.remove(ctx)
}

func purgeAfterCancellation(t *testing.T, remove func(context.Context) error) string {
	t.Helper()
	var logs bytes.Buffer
	ctx, cancel := context.WithCancel(log.WithLogger(t.Context(), slog.New(slog.NewTextHandler(&logs, nil))))
	cancel()
	archives := make([]ArchiveRef, 20)
	for i := range archives {
		archives[i] = ArchiveRef{SkillID: uuid.New(), RevisionID: uuid.New()}
	}
	Purge(ctx, purgeStore{remove: remove}, archives)
	require.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("level=WARN")))
	return logs.String()
}

func TestPurgeSurvivesCancellationAndContinuesAfterFailure(t *testing.T) {
	var calls atomic.Int32
	warning := purgeAfterCancellation(t, func(ctx context.Context) error {
		if ctx.Err() != nil {
			t.Error("cleanup inherited cancellation")
		}
		if calls.Add(1) == 1 {
			return errors.New("delete failed")
		}
		return nil
	})
	require.Equal(t, int32(20), calls.Load())
	require.Contains(t, warning, "unconfirmed=1 ")
	require.Contains(t, warning, "timed_out=false")
}

func TestPurgeHasOneDeadlineForAllArchives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		start := time.Now()
		warning := purgeAfterCancellation(t, func(ctx context.Context) error {
			calls.Add(1)
			<-ctx.Done()
			return ctx.Err()
		})
		require.Equal(t, 10*time.Second, time.Since(start))
		require.Equal(t, int32(8), calls.Load())
		require.Contains(t, warning, "unconfirmed=20 ")
		require.Contains(t, warning, "timed_out=true")
		require.Contains(t, warning, context.DeadlineExceeded.Error())
	})
}

func TestPurgeReportsTimeoutAlongsideEarlierFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var first atomic.Bool
		warning := purgeAfterCancellation(t, func(ctx context.Context) error {
			if !first.Swap(true) {
				return errors.New("access denied")
			}
			<-ctx.Done()
			return ctx.Err()
		})
		require.Contains(t, warning, "access denied")
		require.Contains(t, warning, "timed_out=true")
	})
}
