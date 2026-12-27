package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestClaimDeferralDoesNotBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := 0
		store := &retainedRuntimeStore{claimErr: &executionstore.ClaimDeferredError{Cause: errors.New("invalid head")}}
		store.beforeClaimReturn = func() {
			calls++
			if calls == 4 {
				cancel()
			}
		}
		w := NewWorker(store, nil, Options{Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
		start := time.Now()
		w.claimLoop(ctx, ctx, make(chan struct{}, 1), &sync.WaitGroup{})
		require.Equal(t, 4, calls, "claims")
		require.Equal(t, time.Duration(0), time.Since(start), "elapsed")
	})
}
