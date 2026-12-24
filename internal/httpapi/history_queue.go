package httpapi

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/observability/metrics"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
	"golang.org/x/sync/semaphore"
)

const (
	historyExtraBytes   = 64 * 1024 * 1024
	historyActiveOrgs   = 2
	historyRetrySeconds = "1"
	historyRetryHint    = ", retry after " + historyRetrySeconds + "s"
)

type historyBudget struct {
	name       string
	bytes      *semaphore.Weighted
	included   int64
	rejections *metrics.HistoryRejections
}

type historyQueue struct {
	historyBudget
	perOrg, total int
	wait          time.Duration
	encoder       chan struct{}
	recorder      *metrics.HistoryRecorder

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

type historyMemory struct {
	*historyBudget
	stats *historyStats
	extra int64
}

func (m *historyMemory) page(limit int32) executionstore.HistoryPageRequest {
	return executionstore.HistoryPageRequest{Limit: limit, ReserveBytes: m.reserveBytes}
}

func (m *historyMemory) reserveBytes(size int64) error {
	extra := min(size-m.included, historyExtraBytes)
	if extra <= m.extra {
		return nil
	}
	if !m.bytes.TryAcquire(extra - m.extra) {
		m.reject(m.stats, metrics.HistoryMemoryLimit)
		return historyBusy()
	}
	m.extra = extra
	return nil
}

func (m *historyMemory) releaseBytes() {
	if m.extra > 0 {
		m.bytes.Release(m.extra)
		m.extra = 0
	}
}

type historyRead struct {
	historyMemory
	queue *historyQueue
	org   *historyOrg
	orgID uuid.UUID
	ready chan struct{}
}

type historyStats struct {
	last        historyAdmission
	wait        time.Duration
	encoderWait time.Duration
	delivery    time.Duration
}

type historyAdmission struct {
	class          string
	outstanding    int
	orgOutstanding int
	rejected       metrics.HistoryRejection
}

func (s *historyStats) log(ctx context.Context) {
	last := s.last
	if last.class == "" {
		return
	}
	fields := logpkg.Fields{
		"history.class": last.class, "history.outstanding": last.outstanding, "history.org_outstanding": last.orgOutstanding,
		"history.wait_ms": s.wait.Milliseconds(), "history.encoder_wait_ms": s.encoderWait.Milliseconds(),
	}
	if s.delivery > 0 {
		fields["history.delivery_ms"] = s.delivery.Milliseconds()
	}
	if last.rejected != "" {
		fields["history.rejected"] = last.rejected
	}
	logpkg.Attach(ctx, fields)
}

func WithHistoryMetrics(set *metrics.Set) Option {
	return func(s *Server) {
		s.liveEvents.rejections = metrics.NewHistoryRejections(set, s.liveEvents.name, metrics.HistoryMemoryLimit)
		for _, q := range []*historyQueue{s.smallHistory, s.bulkHistory} {
			q.rejections = metrics.NewHistoryRejections(set, q.name,
				metrics.HistoryOrganizationLimit, metrics.HistoryCapacityLimit, metrics.HistoryMemoryLimit,
				metrics.HistoryQueueTimeout, metrics.HistoryBuildTimeout)
			q.recorder = metrics.NewHistoryRecorder(set, q.name, func() (int, int) {
				q.mu.Lock()
				defer q.mu.Unlock()
				return q.outstanding, q.active
			})
		}
	}
}

func (b *historyBudget) reject(stats *historyStats, reason metrics.HistoryRejection) {
	if stats.last.class != b.name {
		stats.last = historyAdmission{class: b.name}
	}
	stats.last.rejected = reason
	b.rejections.Reject(reason)
}

func newHistoryQueues() (*historyQueue, *historyQueue) {
	overflow := semaphore.NewWeighted(historyExtraBytes)
	return newHistoryQueue("small", 12, 32, 250*time.Millisecond, overflow),
		newHistoryQueue("bulk", 8, 20, 600*time.Millisecond, overflow)
}

func newHistoryQueue(name string, perOrg, total int, wait time.Duration, overflow *semaphore.Weighted) *historyQueue {
	return &historyQueue{
		historyBudget: historyBudget{name: name, bytes: overflow, included: executionstore.HistoryPagePayloadBytes},
		perOrg:        perOrg, total: total, wait: wait,
		orgs: make(map[uuid.UUID]*historyOrg), encoder: make(chan struct{}, 1),
	}
}

func (q *historyQueue) reserve(stats *historyStats, id uuid.UUID) (*historyRead, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	stats.last = historyAdmission{class: q.name, outstanding: q.outstanding}
	org := q.orgs[id]
	if org != nil {
		stats.last.orgOutstanding = org.outstanding
		if org.outstanding >= q.perOrg {
			q.reject(stats, metrics.HistoryOrganizationLimit)
			return nil, apierror.FromCode(openapi.ErrorCodeRateLimited, "too many concurrent history reads"+historyRetryHint)
		}
	}
	if q.outstanding >= q.total {
		q.reject(stats, metrics.HistoryCapacityLimit)
		return nil, historyBusy()
	}
	if org == nil {
		org = &historyOrg{}
		q.orgs[id] = org
	}
	org.outstanding++
	q.outstanding++
	return &historyRead{
		historyMemory: historyMemory{historyBudget: &q.historyBudget, stats: stats},
		queue:         q,
		org:           org, orgID: id,
	}, nil
}

func historyBusy() error {
	return apierror.FromCode(openapi.ErrorCodeServiceUnavailable, "history capacity exhausted"+historyRetryHint)
}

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
		q.recorder.RecordQueueWait(0)
		return ctx.Err()
	}

	start := time.Now()
	defer func() {
		wait := time.Since(start)
		r.stats.wait += wait
		q.recorder.RecordQueueWait(wait)
	}()
	timer := time.NewTimer(q.wait)
	defer timer.Stop()
	select {
	case <-r.ready:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		q.reject(r.stats, metrics.HistoryQueueTimeout)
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
	r.releaseBytes()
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
