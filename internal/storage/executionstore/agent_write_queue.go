package executionstore

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/observability/metrics"
	log "github.com/omnara-ai/omnara/observability/wideevent"
	"golang.org/x/sync/semaphore"
)

// Bound local waiters independently of the durable input backlog. Tool results
// share this queue, including when the input backlog is full.
const maxAgentWriteWaiters = 50

// Only one writer per agent per store should tie up a pool connection waiting
// on the row lock. PostgreSQL still serializes workers and other API replicas.
type agentWriteQueue struct {
	mu       sync.Mutex
	entries  map[lifecyclelock.AgentRef]*agentWriters
	recorder *metrics.AgentWriteQueueRecorder
}

type agentWriters struct {
	slot  *semaphore.Weighted
	users int // holder plus waiters, protected by the queue mutex
}

func (q *agentWriteQueue) acquire(ctx context.Context, projectID, agentID uuid.UUID) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	start := time.Now() //nolint:omnaralint // Monotonic elapsed time for local queue metrics only.
	key := lifecyclelock.AgentRef{ProjectID: projectID, AgentID: agentID}
	q.mu.Lock()
	if q.entries == nil {
		q.entries = make(map[lifecyclelock.AgentRef]*agentWriters)
	}
	entry := q.entries[key]
	if entry == nil {
		entry = &agentWriters{slot: semaphore.NewWeighted(1)}
		q.entries[key] = entry
	}
	ahead := entry.users
	if ahead > maxAgentWriteWaiters {
		q.mu.Unlock()
		q.observe(ctx, start, ahead, "full")
		return nil, storeerr.ErrAgentWriteQueueFull
	}
	entry.users++
	q.mu.Unlock()

	if ahead > 0 {
		q.recorder.StartWaiting()
		defer q.recorder.StopWaiting()
	}
	if err := entry.slot.Acquire(ctx, 1); err != nil {
		q.drop(key, entry)
		q.observe(ctx, start, ahead, "canceled")
		return nil, err
	}
	q.observe(ctx, start, ahead, "acquired")
	return func() {
		entry.slot.Release(1)
		q.drop(key, entry)
	}, nil
}

func (q *agentWriteQueue) drop(key lifecyclelock.AgentRef, entry *agentWriters) {
	q.mu.Lock()
	defer q.mu.Unlock()
	entry.users--
	if entry.users == 0 {
		delete(q.entries, key)
	}
}

func (q *agentWriteQueue) observe(ctx context.Context, start time.Time, ahead int, outcome string) {
	elapsed := time.Since(start)
	q.recorder.Record(outcome, elapsed)
	log.Attach(ctx, log.Fields{
		"agent.write_queue.ahead":   ahead,
		"agent.write_queue.wait_ms": elapsed.Milliseconds(),
		"agent.write_queue.outcome": outcome,
	})
}
