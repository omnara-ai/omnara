package httpapi

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

const (
	historyActiveOrgs   = 2
	historyRetrySeconds = "1"
	historyRetryHint    = ", retry after " + historyRetrySeconds + "s"
)

type historyQueue struct {
	name          string
	perOrg, total int
	wait          time.Duration
	encoder       chan struct{}

	mu          sync.Mutex
	active      int
	outstanding int
	orgs        map[uuid.UUID]*historyOrg
	rotation    []*historyOrg
}

type historyOrg struct {
	active      *historyRead
	outstanding int
	reads       []*historyRead
}

type historyRead struct {
	queue *historyQueue
	stats *historyStats
	org   *historyOrg
	orgID uuid.UUID
	ready chan struct{}
}

type historyStats struct {
	class       string
	outstanding int
	wait        time.Duration
	rejected    string
}

func (s *historyStats) log(ctx context.Context) {
	if s.class == "" {
		return
	}
	fields := logpkg.Fields{
		"history.class": s.class, "history.outstanding": s.outstanding, "history.wait_ms": s.wait.Milliseconds(),
	}
	if s.rejected != "" {
		fields["history.rejected"] = s.rejected
	}
	logpkg.Attach(ctx, fields)
}

func newHistoryQueue(name string, perOrg, total int, wait time.Duration) *historyQueue {
	return &historyQueue{
		name: name, perOrg: perOrg, total: total, wait: wait,
		orgs: make(map[uuid.UUID]*historyOrg), encoder: make(chan struct{}, 1),
	}
}

func (q *historyQueue) reserve(stats *historyStats, id uuid.UUID) (*historyRead, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	stats.class, stats.outstanding = q.name, q.outstanding
	org := q.orgs[id]
	if org != nil && org.outstanding >= q.perOrg {
		stats.rejected = "organization"
		return nil, apierror.FromCode(openapi.ErrorCodeRateLimited, "too many concurrent history reads"+historyRetryHint)
	}
	if q.outstanding >= q.total {
		stats.rejected = "capacity"
		return nil, historyBusy()
	}
	if org == nil {
		org = &historyOrg{}
		q.orgs[id] = org
	}
	org.outstanding++
	q.outstanding++
	return &historyRead{queue: q, stats: stats, org: org, orgID: id}, nil
}

func historyBusy() error {
	return apierror.FromCode(openapi.ErrorCodeServiceUnavailable, "history capacity exhausted"+historyRetryHint)
}

// Only organizations with waiting reads and no active read are in rotation.
func (q *historyQueue) scheduleLocked() {
	for q.active < historyActiveOrgs && len(q.rotation) > 0 {
		org := q.rotation[0]
		q.rotation = slices.Delete(q.rotation, 0, 1)
		org.active = org.reads[0]
		org.reads = slices.Delete(org.reads, 0, 1)
		q.active++
		close(org.active.ready)
	}
}

func (r *historyRead) acquire(ctx context.Context) (err error) {
	defer func() {
		if err != nil {
			r.yield()
		}
	}()
	q, org := r.queue, r.org
	q.mu.Lock()
	r.ready = make(chan struct{})
	if org.active == nil && len(org.reads) == 0 {
		q.rotation = append(q.rotation, org)
	}
	org.reads = append(org.reads, r)
	q.scheduleLocked()
	first := org.active == r
	q.mu.Unlock()
	if first {
		return ctx.Err()
	}

	start := time.Now()
	defer func() { r.stats.wait += time.Since(start) }()
	timer := time.NewTimer(q.wait)
	defer timer.Stop()
	select {
	case <-r.ready:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		r.stats.rejected = "timeout"
		return historyBusy()
	}
}

func (r *historyRead) yield() {
	r.queue.mu.Lock()
	defer r.queue.mu.Unlock()
	r.yieldLocked()
}

func (r *historyRead) yieldLocked() {
	if r.ready == nil {
		return
	}
	q, org := r.queue, r.org
	r.ready = nil
	if org.active == r {
		org.active = nil
		q.active--
		if len(org.reads) > 0 {
			q.rotation = append(q.rotation, org)
		}
		q.scheduleLocked()
		return
	}
	i := slices.Index(org.reads, r)
	org.reads = slices.Delete(org.reads, i, i+1)
	if org.active == nil && len(org.reads) == 0 {
		j := slices.Index(q.rotation, org)
		q.rotation = slices.Delete(q.rotation, j, j+1)
	}
}

func (r *historyRead) release() {
	q := r.queue
	q.mu.Lock()
	defer q.mu.Unlock()
	r.yieldLocked()
	q.outstanding--
	r.org.outstanding--
	if r.org.outstanding == 0 {
		delete(q.orgs, r.orgID)
	}
}
