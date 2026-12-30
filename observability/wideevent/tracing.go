package wideevent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// CancellationError names why a context was canceled. Pass one to a
// context.CancelCauseFunc so failed database queries report it as
// cancel_source instead of "unknown".
type CancellationError string

const (
	ErrSSEShutdown   CancellationError = "sse_shutdown"
	ErrSocketTimeout CancellationError = "socket_timeout"
	ErrSocketFailure CancellationError = "socket_failure"
	ErrSocketClosed  CancellationError = "socket_closed"
)

type DBQueryTraceRecord struct {
	Name          string
	Start         time.Time
	Duration      time.Duration
	Rows          int64
	ErrorKind     string
	ErrorSeverity string

	SQLState        string
	CancelSource    string
	RequestCanceled bool
	Failed          bool

	batchDuration *time.Duration
}

func AttachDBQuery(ctx context.Context, record DBQueryTraceRecord) {
	event, ok := FromContext(ctx)
	if !ok {
		return
	}
	event.attachDBQuery(record)
}

// DBBatchTraceRecord is a set of statements sent together. Only the batch as a
// whole has a meaningful duration, so its queries carry none of their own.
type DBBatchTraceRecord struct {
	Name     string
	Duration time.Duration
	Queries  []DBQueryTraceRecord
}

func AttachDBBatch(ctx context.Context, record DBBatchTraceRecord) {
	event, ok := FromContext(ctx)
	if !ok {
		return
	}
	event.attachDBBatch(record)
}

type HTTPRequestTraceRecord struct {
	Method     string
	Host       string
	Path       string
	StatusCode int
	Start      time.Time
	Duration   time.Duration
	Error      string
}

func AttachHTTPRequest(ctx context.Context, record HTTPRequestTraceRecord) {
	event, ok := FromContext(ctx)
	if !ok {
		return
	}
	event.attachHTTPRequest(record)
}

const (
	maxDBTraceRecords   = 128
	maxHTTPTraceRecords = 25
)

type traceStats struct {
	count       int
	timed       int
	errorCount  int
	msSum       int64
	maxDuration time.Duration
}

func (s *traceStats) add(duration time.Duration, failed bool) bool {
	s.tally(failed)
	return s.observe(duration)
}

func (s *traceStats) tally(failed bool) {
	s.count++
	if failed {
		s.errorCount++
	}
}

func (s *traceStats) observe(duration time.Duration) bool {
	s.timed++
	s.msSum += duration.Milliseconds()
	if s.timed == 1 || duration > s.maxDuration {
		s.maxDuration = duration
		return true
	}
	return false
}

// keepDBQuery bounds the kept queries at maxDBTraceRecords. Once full, a failure
// replaces the most recent kept success, so failures win while the earliest
// successes and chronological order survive.
func keepDBQuery(queries []DBQueryTraceRecord, record DBQueryTraceRecord) []DBQueryTraceRecord {
	if len(queries) < maxDBTraceRecords {
		return append(queries, record)
	}
	if !record.Failed {
		return queries
	}
	for i := len(queries) - 1; i >= 0; i-- {
		if !queries[i].Failed {
			return append(append(queries[:i], queries[i+1:]...), record)
		}
	}
	return queries
}

func (e *Event) attachDBQuery(record DBQueryTraceRecord) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.done {
		return
	}
	if e.requestCanceled != nil {
		record.RequestCanceled = e.requestCanceled()
	}
	if e.dbStats.add(record.Duration, record.Failed) {
		e.dbSlowest = record.Name
	}
	e.dbRows += record.Rows
	e.dbQueries = keepDBQuery(e.dbQueries, record)
}

func (e *Event) attachDBBatch(batch DBBatchTraceRecord) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.done || len(batch.Queries) == 0 {
		return
	}
	if e.dbStats.observe(batch.Duration) {
		e.dbSlowest = batch.Name
	}
	canceled := e.requestCanceled != nil && e.requestCanceled()
	for _, record := range batch.Queries {
		record.RequestCanceled = canceled
		record.batchDuration = &batch.Duration
		e.dbStats.tally(record.Failed)
		e.dbRows += record.Rows
		e.dbQueries = keepDBQuery(e.dbQueries, record)
	}
}

func (e *Event) attachHTTPRequest(record HTTPRequestTraceRecord) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.done {
		return
	}
	e.httpStats.add(record.Duration, record.Error != "")
	if len(e.httpReqs) < maxHTTPTraceRecords {
		e.httpReqs = append(e.httpReqs, record)
	}
}

func (e *Event) flushTraceFields() {
	e.flushDBQueries()
	e.flushHTTPRequests()
}

type dbQueryDetail struct {
	Name            string `json:"name"`
	StartTimeMS     int64  `json:"start_time_ms"`
	DurationMS      *int64 `json:"duration_ms,omitempty"`
	BatchDurationMS *int64 `json:"batch_duration_ms,omitempty"`
	Rows            int64  `json:"rows"`
	ErrorKind       string `json:"error_kind,omitempty"`
	ErrorSeverity   string `json:"error_severity,omitempty"`
	SQLState        string `json:"sqlstate,omitempty"`
	CancelSource    string `json:"cancel_source,omitempty"`
	RequestCanceled *bool  `json:"request_canceled,omitempty"`
}

type httpRequestDetail struct {
	Method      string `json:"method"`
	Host        string `json:"host"`
	Path        string `json:"path"`
	StartTimeMS int64  `json:"start_time_ms"`
	TotalMS     int64  `json:"total_ms"`
	StatusCode  int    `json:"status_code,omitempty"`
	Error       string `json:"error,omitempty"`
}

// The named type prevents scrubAttr from rewriting already-scrubbed JSON.
type traceDetailsJSON string

func addTraceDetails(out Fields, key string, details any) {
	if encoded, err := json.Marshal(details); err == nil {
		out[key] = traceDetailsJSON(encoded)
	}
}

func (e *Event) flushDBQueries() {
	if e.dbStats.count == 0 {
		return
	}

	out := Fields{
		"db.queries.count":           e.dbStats.count,
		"db.queries.truncated_count": e.dbStats.count - len(e.dbQueries),
		"db.queries.error_count":     e.dbStats.errorCount,
		"db.queries.duration_ms_sum": e.dbStats.msSum,
		"db.queries.duration_ms_max": e.dbStats.maxDuration.Milliseconds(),
		"db.queries.rows_sum":        e.dbRows,
		"db.queries.slowest.name":    e.dbSlowest,
	}
	details := make([]dbQueryDetail, len(e.dbQueries))
	for i := range e.dbQueries {
		record := &e.dbQueries[i]
		detail := &details[i]
		detail.Name = ScrubLogString(record.Name)
		detail.StartTimeMS = relativeMilliseconds(record.Start, e.started)
		if record.batchDuration != nil {
			detail.BatchDurationMS = new(record.batchDuration.Milliseconds())
		} else {
			detail.DurationMS = new(record.Duration.Milliseconds())
		}
		detail.Rows = record.Rows
		if !record.Failed {
			continue
		}
		detail.ErrorKind = ScrubLogString(record.ErrorKind)
		detail.SQLState = ScrubLogString(record.SQLState)
		detail.CancelSource = ScrubLogString(record.CancelSource)
		if e.requestCanceled != nil {
			detail.RequestCanceled = &record.RequestCanceled
		}
		if record.ErrorSeverity != "none" {
			detail.ErrorSeverity = ScrubLogString(record.ErrorSeverity)
		}
	}
	addTraceDetails(out, "db.queries.details", details)
	e.applyFields(out)
}

func (e *Event) flushHTTPRequests() {
	if e.httpStats.count == 0 {
		return
	}

	out := Fields{
		"http.subrequests.count":           e.httpStats.count,
		"http.subrequests.truncated_count": e.httpStats.count - len(e.httpReqs),
		"http.subrequests.error_count":     e.httpStats.errorCount,
		"http.subrequests.total_ms_sum":    e.httpStats.msSum,
		"http.subrequests.total_ms_max":    e.httpStats.maxDuration.Milliseconds(),
	}
	details := make([]httpRequestDetail, len(e.httpReqs))
	for i, record := range e.httpReqs {
		details[i] = httpRequestDetail{
			Method:      ScrubLogString(record.Method),
			Host:        ScrubLogString(record.Host),
			Path:        ScrubLogString(record.Path),
			StartTimeMS: relativeMilliseconds(record.Start, e.started),
			TotalMS:     record.Duration.Milliseconds(),
			StatusCode:  record.StatusCode,
			Error:       ScrubLogString(record.Error),
		}
	}
	addTraceDetails(out, "http.subrequests.details", details)
	e.applyFields(out)
}

func relativeMilliseconds(t, base time.Time) int64 {
	if t.IsZero() || base.IsZero() {
		return 0
	}
	return t.Sub(base).Milliseconds()
}

func (s CancellationError) Error() string { return string(s) }

func DBCancellationSource(ctx context.Context) string {
	cause := context.Cause(ctx)
	var source CancellationError
	if errors.As(cause, &source) {
		return string(source)
	}
	if errors.Is(cause, context.DeadlineExceeded) {
		return "context_deadline"
	}
	return "unknown"
}

func DBQueryName(sql string) string {
	sql = strings.TrimSpace(sql)
	if sql == "" {
		return "unknown"
	}
	firstLine, _, _ := strings.Cut(sql, "\n")
	firstLine = strings.TrimSpace(firstLine)
	const prefix = "-- name:"
	if !strings.HasPrefix(firstLine, prefix) {
		switch keyword := strings.ToLower(strings.Fields(firstLine)[0]); keyword {
		case "begin", "commit", "rollback", "savepoint", "release":
			return keyword
		}
		return "unknown"
	}
	fields := strings.Fields(strings.TrimSpace(strings.TrimPrefix(firstLine, prefix)))
	if len(fields) == 0 {
		return "unknown"
	}
	return fields[0]
}
