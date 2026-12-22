// Package deliveryrunner runs the claim loop shared by outbound delivery
// senders: claim a queued delivery, hand it to the sender on its own
// goroutine, and keep no more than a fixed number in flight. The queue stays
// the source of truth: an optional wakeup only shortens the idle wait.
package deliveryrunner

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

// Recorder reports how many delivery slots a sender has and how many are in
// use. Implementations must accept calls on a nil receiver.
type Recorder interface {
	RecordCapacity(capacity int)
	StartDelivery() (finished func())
}

// Config describes one sender's queue. Building requests and handling
// responses stay with the sender, inside Deliver.
type Config[D any] struct {
	// MaxInFlight is how many deliveries may be in progress at once.
	MaxInFlight int
	// IdleInterval is how long to wait before claiming again when the queue
	// had nothing due. It still bounds latency when Wakeup is set: wakeups can
	// be lost, and retries and expired claims become due without one.
	IdleInterval time.Duration
	// Wakeup is optional. A receive claims at once instead of waiting out
	// IdleInterval. It is ignored while every slot is busy, and a pending
	// wakeup is consumed by the next claim, so senders should signal it
	// through NewWakeup to coalesce bursts.
	Wakeup <-chan struct{}
	// Claim returns the next due delivery, or storeerr.ErrNotFound when there
	// is none. It bounds its own store call.
	Claim func(ctx context.Context) (D, error)
	// Deliver sends one claimed delivery and persists its outcome.
	Deliver func(ctx context.Context, delivery D)
	// ClaimFailed reports a claim error other than an empty queue.
	ClaimFailed func(ctx context.Context, err error)
	// Recorder is optional.
	Recorder Recorder
}

// Run claims and delivers until ctx is canceled, then waits for the
// deliveries in flight to return.
func Run[D any](ctx context.Context, config Config[D]) {
	if config.Recorder != nil {
		config.Recorder.RecordCapacity(config.MaxInFlight)
		defer config.Recorder.RecordCapacity(0)
	}
	inFlight := 0
	completed := make(chan struct{}, config.MaxInFlight)
	var deliveries sync.WaitGroup
	defer deliveries.Wait()
	for ctx.Err() == nil {
		if inFlight < config.MaxInFlight {
			// Wakeups are sent after the enqueue commits, so this claim
			// observes whatever a pending wakeup announced.
			consumeWakeup(config.Wakeup)
			delivery, err := config.Claim(ctx)
			if err == nil {
				inFlight++
				finished := func() {}
				if config.Recorder != nil {
					finished = config.Recorder.StartDelivery()
				}
				deliveries.Go(func() {
					config.Deliver(ctx, delivery)
					finished()
					completed <- struct{}{}
				})
				continue
			}
			if !errors.Is(err, storeerr.ErrNotFound) && ctx.Err() == nil && config.ClaimFailed != nil {
				config.ClaimFailed(ctx, err)
			}
		}
		// At capacity only a finished delivery frees a slot, so there is
		// nothing to poll for and a wakeup stays pending until then.
		var idle <-chan time.Time
		var wakeup <-chan struct{}
		if inFlight < config.MaxInFlight {
			idle = time.After(config.IdleInterval)
			wakeup = config.Wakeup
		}
		select {
		case <-ctx.Done():
		case <-completed:
			inFlight--
		case <-wakeup:
		case <-idle:
		}
	}
}

// NewWakeup returns a channel for Config.Wakeup and a notify function that
// never blocks. Notifications that arrive while one is pending coalesce into
// it, so a burst costs the runner at most one extra claim.
func NewWakeup() (<-chan struct{}, func()) {
	wakeup := make(chan struct{}, 1)
	return wakeup, func() {
		select {
		case wakeup <- struct{}{}:
		default:
		}
	}
}

func consumeWakeup(wakeup <-chan struct{}) {
	select {
	case <-wakeup:
	default:
	}
}
