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
	historyRetrySeconds = "1"
	historyRetryHint    = ", retry after " + historyRetrySeconds + "s"
)

type historyQueue struct {
	name          string
	perOrg, total int
	wait          time.Duration

	mu          sync.Mutex
	outstanding int
	orgs        map[uuid.UUID]*historyOrg
	rotation    []*historyOrg
}

type historyOrg struct {
	outstanding int
	reads       []*historyRead
}

type historyRead struct {
	queue *historyQueue
	org   *historyOrg
	orgID uuid.UUID
	ready chan struct{}
}

func newHistoryQueue(name string, perOrg, total int, wait time.Duration) *historyQueue {
	return &historyQueue{name: name, perOrg: perOrg, total: total, wait: wait, orgs: make(map[uuid.UUID]*historyOrg)}
}

func (q *historyQueue) reserve(ctx context.Context, id uuid.UUID) (*historyRead, error) {
	q.mu.Lock()
	fields := logpkg.Fields{"history.class": q.name, "history.outstanding": q.outstanding}
	defer logpkg.Attach(ctx, fields)
	defer q.mu.Unlock()
	org := q.orgs[id]
	if org != nil && org.outstanding >= q.perOrg {
		fields["history.rejected"] = "organization"
		return nil, apierror.FromCode(openapi.ErrorCodeRateLimited, "too many concurrent history reads"+historyRetryHint)
	}
	if q.outstanding >= q.total {
		fields["history.rejected"] = "capacity"
		return nil, historyBusy()
	}
	if org == nil {
		org = &historyOrg{}
		q.orgs[id] = org
	}
	org.outstanding++
	q.outstanding++
	return &historyRead{queue: q, org: org, orgID: id}, nil
}

func historyBusy() error {
	return apierror.FromCode(openapi.ErrorCodeServiceUnavailable, "history capacity exhausted"+historyRetryHint)
}

// The first read of the first organization owns the build slot until it yields.
func (r *historyRead) acquire(ctx context.Context) (err error) {
	defer func() {
		if err != nil {
			r.yield()
		}
	}()
	q, org := r.queue, r.org
	q.mu.Lock()
	r.ready = make(chan struct{})
	if len(org.reads) == 0 {
		q.rotation = append(q.rotation, org)
	}
	org.reads = append(org.reads, r)
	first := q.rotation[0] == org && org.reads[0] == r
	q.mu.Unlock()
	if first {
		return ctx.Err()
	}

	start := time.Now()
	defer func() { logpkg.Attach(ctx, logpkg.Fields{"history.wait_ms": time.Since(start).Milliseconds()}) }()
	timer := time.NewTimer(q.wait)
	defer timer.Stop()
	select {
	case <-r.ready:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		logpkg.Attach(ctx, logpkg.Fields{"history.rejected": "timeout"})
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
	i := slices.Index(org.reads, r)
	org.reads = slices.Delete(org.reads, i, i+1)
	r.ready = nil
	if i != 0 {
		return
	}
	if q.rotation[0] != org {
		if len(org.reads) == 0 {
			j := slices.Index(q.rotation, org)
			q.rotation = slices.Delete(q.rotation, j, j+1)
		}
		return
	}
	q.rotation = slices.Delete(q.rotation, 0, 1)
	if len(org.reads) > 0 {
		q.rotation = append(q.rotation, org)
	}
	if len(q.rotation) > 0 {
		close(q.rotation[0].reads[0].ready)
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
