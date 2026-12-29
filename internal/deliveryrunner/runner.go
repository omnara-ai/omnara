// Package deliveryrunner runs the claim loop shared by outbound delivery
// senders: claim a queued delivery, hand it to the sender on its own
// goroutine, and keep no more than a fixed number in flight.
package deliveryrunner

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

const wakeupCooldownBase = 50 * time.Millisecond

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
	// had nothing due.
	IdleInterval time.Duration
	// Wakeup is optional; a receive triggers an immediate claim when idle.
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
	emptyWakeups := 0
	woken := false
	completed := make(chan struct{}, config.MaxInFlight)
	var deliveries sync.WaitGroup
	defer deliveries.Wait()
	for ctx.Err() == nil {
		claimFailed := false
		if inFlight < config.MaxInFlight {
			consumeWakeup(config.Wakeup)
			delivery, err := config.Claim(ctx)
			if err == nil {
				emptyWakeups = 0
				woken = false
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
			if errors.Is(err, storeerr.ErrNotFound) {
				if woken {
					emptyWakeups++
				}
			} else {
				claimFailed = true
				if ctx.Err() == nil && config.ClaimFailed != nil {
					config.ClaimFailed(ctx, err)
				}
			}
			woken = false
		}
		// At capacity only a finished delivery frees a slot, so there is
		// nothing to poll for.
		if inFlight >= config.MaxInFlight {
			select {
			case <-ctx.Done():
			case <-completed:
				inFlight--
			}
			continue
		}
		idleTimer := time.NewTimer(config.IdleInterval)
		if claimFailed {
			waitTimer(ctx, idleTimer.C, completed, &inFlight)
			idleTimer.Stop()
			continue
		}
		var cooldown <-chan time.Time
		var cooldownTimer *time.Timer
		if config.Wakeup != nil {
			if delay := wakeupCooldown(emptyWakeups, config.IdleInterval); delay > 0 {
				cooldownTimer = time.NewTimer(delay)
				cooldown = cooldownTimer.C
			}
		}
		var wakeup <-chan struct{}
		if cooldown == nil {
			wakeup = config.Wakeup
		}
	wait:
		for {
			select {
			case <-ctx.Done():
				break wait
			case <-completed:
				inFlight--
				break wait
			case <-cooldown:
				cooldown = nil
				wakeup = config.Wakeup
			case <-wakeup:
				woken = true
				break wait
			case <-idleTimer.C:
				emptyWakeups = 0
				break wait
			}
		}
		idleTimer.Stop()
		if cooldownTimer != nil {
			cooldownTimer.Stop()
		}
	}
}

func wakeupCooldown(emptyWakeups int, idleInterval time.Duration) time.Duration {
	if emptyWakeups <= 0 || idleInterval <= 0 {
		return 0
	}
	ceiling := min(wakeupCooldownBase, idleInterval)
	for range min(emptyWakeups-1, 5) {
		ceiling = min(ceiling*2, idleInterval)
	}
	half := ceiling / 2
	if half <= 0 {
		return ceiling
	}
	return half + time.Duration(rand.Int64N(int64(ceiling-half)))
}

func waitTimer(ctx context.Context, timer <-chan time.Time, completed <-chan struct{}, inFlight *int) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-completed:
			*inFlight--
		case <-timer:
			return
		}
	}
}

// NewWakeup returns a coalescing wakeup channel and non-blocking notify function.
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
