package wideevent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func traceDetails(t *testing.T, record map[string]any, key string) []map[string]any {
	t.Helper()
	raw, ok := record[key].(string)
	require.True(t, ok, "expected %s to be a JSON string", key)
	var details []map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &details))
	return details
}

func TestTracingFlushesDetailsAndAggregates(t *testing.T) {
	var buf bytes.Buffer
	ctx := WithLogger(context.Background(), testLogger(&buf))
	event := NewEvent(ctx, "test.event")
	ctx = WithEvent(ctx, event)

	AttachDBQuery(ctx, DBQueryTraceRecord{
		Name:     "GetAgent",
		Start:    event.started,
		Duration: 12 * time.Millisecond,
		Rows:     1,
	})
	AttachDBQuery(ctx, DBQueryTraceRecord{
		Name:      "InsertAgent",
		Start:     event.started.Add(12 * time.Millisecond),
		Duration:  30 * time.Millisecond,
		Rows:      0,
		Failed:    true,
		ErrorKind: "postgres",
	})
	AttachHTTPRequest(ctx, HTTPRequestTraceRecord{
		Method:   "POST",
		Host:     "api.anthropic.com",
		Start:    event.started,
		Duration: 38 * time.Millisecond,
	})
	AttachHTTPRequest(ctx, HTTPRequestTraceRecord{
		Method:   "POST",
		Host:     "api.anthropic.com",
		Start:    event.started.Add(38 * time.Millisecond),
		Duration: 4180 * time.Millisecond,
	})

	event.Done(context.Background())
	record := oneRecord(t, &buf)
	require.Equal(t, []map[string]any{
		{"name": "GetAgent", "start_time_ms": float64(0), "duration_ms": float64(12), "rows": float64(1)},
		{"name": "InsertAgent", "start_time_ms": float64(12), "duration_ms": float64(30),
			"rows": float64(0), "error_kind": "postgres"},
	}, traceDetails(t, record, "db.queries.details"))
	requests := traceDetails(t, record, "http.subrequests.details")
	require.Len(t, requests, 2)
	require.Equal(t, "POST", requests[0]["method"])
	require.NotContains(t, requests[0], "status_code")
	require.NotContains(t, requests[0], "error")
	assertDecodedField(t, requests[1], "start_time_ms", 38)
	assertDecodedField(t, requests[1], "total_ms", 4180)

	for key, want := range map[string]any{
		"db.queries.count":                 2,
		"db.queries.truncated_count":       0,
		"db.queries.slowest.name":          "InsertAgent",
		"db.queries.duration_ms_sum":       int64(42),
		"db.queries.duration_ms_max":       int64(30),
		"db.queries.rows_sum":              int64(1),
		"db.queries.error_count":           1,
		"http.subrequests.count":           2,
		"http.subrequests.truncated_count": 0,
		"http.subrequests.total_ms_sum":    int64(4218),
		"http.subrequests.total_ms_max":    int64(4180),
		"http.subrequests.error_count":     0,
	} {
		assertDecodedField(t, record, key, want)
	}
}

func TestTracingCapsQueryDetailsAndKeepsAggregates(t *testing.T) {
	var buf bytes.Buffer
	ctx := WithLogger(context.Background(), testLogger(&buf))
	event := NewEvent(ctx, "test.event")
	ctx = WithEvent(ctx, event)

	const total = 178
	for i := range total {
		AttachDBQuery(ctx, DBQueryTraceRecord{
			Name:     fmt.Sprintf("Query%d", i),
			Start:    event.started.Add(time.Duration(i) * time.Millisecond),
			Duration: time.Duration(i+1) * time.Millisecond,
			Rows:     1,
		})
	}

	event.Done(context.Background())
	record := oneRecord(t, &buf)

	for key, want := range map[string]any{
		"db.queries.count":           total,
		"db.queries.truncated_count": 50,
		"db.queries.duration_ms_sum": int64(total * (total + 1) / 2),
		"db.queries.duration_ms_max": int64(total),
		"db.queries.slowest.name":    "Query177",
		"db.queries.rows_sum":        int64(total),
	} {
		assertDecodedField(t, record, key, want)
	}
	details := traceDetails(t, record, "db.queries.details")
	require.Len(t, details, 128)
	require.Equal(t, "Query127", details[127]["name"])
}

func TestDBQueryDetailsScrubBeforeEncoding(t *testing.T) {
	var buf bytes.Buffer
	ctx, event := Start(WithLogger(t.Context(), testLogger(&buf)), "test.event")
	AttachDBQuery(ctx, DBQueryTraceRecord{Name: "First", Duration: 100 * time.Microsecond})
	AttachDBQuery(ctx, DBQueryTraceRecord{Name: `Query "two" token=private`, Duration: 900 * time.Microsecond})
	event.Done(ctx)

	require.NotContains(t, buf.String(), "private")
	record := oneRecord(t, &buf)
	details := traceDetails(t, record, "db.queries.details")
	require.Len(t, details, 2)
	require.Equal(t, `Query "two" token=[REDACTED]`, details[1]["name"])
	require.Equal(t, details[1]["name"], record["db.queries.slowest.name"])
	assertDecodedField(t, record, "db.queries.duration_ms_max", 0)
}

func TestHTTPDetailsScrubBeforeEncoding(t *testing.T) {
	var buf bytes.Buffer
	ctx, event := Start(WithLogger(t.Context(), testLogger(&buf)), "test.event")
	AttachHTTPRequest(ctx, HTTPRequestTraceRecord{
		Method: "GET", Host: "example.org", Path: "/v1/messages?token=private",
		Error: "dial failed: password=private",
	})
	event.Done(ctx)

	require.NotContains(t, buf.String(), "private")
	record := oneRecord(t, &buf)
	requests := traceDetails(t, record, "http.subrequests.details")
	require.Len(t, requests, 1)
	require.Equal(t, "/v1/messages", requests[0]["path"])
	require.Equal(t, "dial failed: password=[REDACTED]", requests[0]["error"])
	assertDecodedField(t, record, "http.subrequests.error_count", 1)
}

func TestTracingNoopWithoutEvent(t *testing.T) {
	ctx := context.Background()
	AttachDBQuery(ctx, DBQueryTraceRecord{Name: "NoEvent", Duration: time.Millisecond})

	var buf bytes.Buffer
	ctx = WithLogger(context.Background(), testLogger(&buf))
	event := NewEvent(ctx, "test.event")
	ctx = WithEvent(ctx, event)

	AttachHTTPRequest(ctx, HTTPRequestTraceRecord{Host: "a", Duration: time.Millisecond})
	AttachHTTPRequest(ctx, HTTPRequestTraceRecord{Host: "b", Duration: 2 * time.Millisecond})

	event.Done(context.Background())
	record := oneRecord(t, &buf)
	assertDecodedField(t, record, "http.subrequests.count", 2)
	assertDecodedField(t, record, "http.subrequests.total_ms_sum", int64(3))
}

func TestTracingNoFieldsWhenNoRecords(t *testing.T) {
	var buf bytes.Buffer
	ctx := WithLogger(context.Background(), testLogger(&buf))
	event := NewEvent(ctx, "test.event")

	event.Done(context.Background())
	record := oneRecord(t, &buf)
	for _, key := range []string{
		"db.queries.count", "db.queries.details", "db.queries.slowest.name",
		"http.subrequests.count", "http.subrequests.details",
	} {
		_, ok := record[key]
		require.False(t, ok, "expected no %s field when no records attached; got %+v", key, record)
	}
}

func assertDecodedField(t *testing.T, record map[string]any, key string, want any) {
	t.Helper()
	got, ok := record[key]
	require.True(t, ok, "missing field %q in record: %+v", key, record)
	switch w := want.(type) {
	case int:
		if g, ok := got.(float64); !ok || int(g) != w {
			t.Fatalf("field %q = %v (%T), want %d", key, got, got, w)
		}
	case int64:
		if g, ok := got.(float64); !ok || int64(g) != w {
			t.Fatalf("field %q = %v (%T), want %d", key, got, got, w)
		}
	default:
		if got != want {
			t.Fatalf("field %q = %v, want %v", key, got, want)
		}
	}
}

func TestDBTracingPrioritizesFailuresWithinCap(t *testing.T) {
	const successCount = maxDBTraceRecords + 5
	for _, failureCount := range []int{1, 3, maxDBTraceRecords + 1} {
		t.Run(fmt.Sprint(failureCount), func(t *testing.T) {
			var buf bytes.Buffer
			ctx := WithLogger(t.Context(), testLogger(&buf))
			event := NewEvent(ctx, "test.event")
			ctx = WithEvent(ctx, event)
			for i := range successCount + failureCount {
				record := DBQueryTraceRecord{Name: fmt.Sprintf("Query%d", i), Duration: time.Millisecond}
				if i >= successCount {
					record.Failed = true
					record.ErrorKind = "postgres"
					record.SQLState = "23505"
				}
				AttachDBQuery(ctx, record)
			}
			event.Done(ctx)
			record := oneRecord(t, &buf)
			assertDecodedField(t, record, "db.queries.count", successCount+failureCount)
			assertDecodedField(t, record, "db.queries.error_count", failureCount)
			assertDecodedField(t, record, "db.queries.truncated_count", 5+failureCount)
			assertDecodedField(t, record, "db.queries.duration_ms_sum", int64(successCount+failureCount))
			successes := maxDBTraceRecords - min(failureCount, maxDBTraceRecords)
			details := traceDetails(t, record, "db.queries.details")
			require.Len(t, details, maxDBTraceRecords)
			for i, detail := range details {
				query := i
				if i >= successes {
					query = successCount + i - successes
					require.Equal(t, "23505", detail["sqlstate"])
				}
				require.Equal(t, fmt.Sprintf("Query%d", query), detail["name"])
			}
		})
	}
}

func TestDBCancellationSource(t *testing.T) {
	for _, tt := range []struct {
		cause error
		want  string
	}{
		{ErrSSEShutdown, "sse_shutdown"},
		{ErrSocketClosed, "socket_closed"},
		{ErrSocketFailure, "socket_failure"},
		{ErrSocketTimeout, "socket_timeout"},
		{context.DeadlineExceeded, "context_deadline"},
		{context.Canceled, "unknown"},
		{errors.New("private cause"), "unknown"},
	} {
		t.Run(tt.want, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			cancel(tt.cause)
			require.Equal(t, tt.want, DBCancellationSource(ctx), "source")
			require.Equal(t, "unknown", DBCancellationSource(context.WithoutCancel(ctx)), "detached source")
		})
	}
}

func TestDBQueryName(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want string
	}{
		{name: "sqlc query", sql: "-- name: GetAgent :one\nSELECT id FROM agents", want: "GetAgent"},
		{name: "leading whitespace", sql: "\n\t-- name: InsertAgent :one\nINSERT INTO agents", want: "InsertAgent"},
		{name: "plain sql", sql: "SELECT 1", want: "unknown"},
		{name: "begin with options", sql: "begin isolation level serializable read write", want: "begin"},
		{name: "commit", sql: "COMMIT", want: "commit"},
		{name: "rollback to savepoint", sql: "rollback to savepoint sp_1", want: "rollback"},
		{name: "savepoint", sql: "savepoint sp_1", want: "savepoint"},
		{name: "release savepoint", sql: "release savepoint sp_1", want: "release"},
		{name: "set", sql: "SET LOCAL statement_timeout = '3s'", want: "unknown"},
		{name: "empty", sql: "", want: "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, DBQueryName(tt.sql), "DBQueryName()")
		})
	}
}

func TestTracingBuffersAtMostCapRecords(t *testing.T) {
	var buf bytes.Buffer
	ctx := WithLogger(t.Context(), testLogger(&buf))
	ctx, event := Start(ctx, "test.event")
	for i := range 1000 {
		AttachDBQuery(ctx, DBQueryTraceRecord{Name: fmt.Sprintf("Query%d", i), Rows: 1, Failed: i%100 == 99})
		AttachHTTPRequest(ctx, HTTPRequestTraceRecord{
			Method: "GET", Path: fmt.Sprintf("/%d", i), Duration: time.Duration(i) * time.Millisecond,
		})
	}
	require.Len(t, event.dbQueries, maxDBTraceRecords, "kept db")
	require.Len(t, event.httpReqs, maxHTTPTraceRecords, "kept http")

	event.Done(ctx)

	record := oneRecord(t, &buf)
	assertDecodedField(t, record, "db.queries.count", 1000)
	assertDecodedField(t, record, "db.queries.error_count", 10)
	assertDecodedField(t, record, "db.queries.rows_sum", int64(1000))
	details := traceDetails(t, record, "db.queries.details")
	require.Len(t, details, maxDBTraceRecords)
	require.Equal(t, "Query999", details[maxDBTraceRecords-1]["name"])
	assertDecodedField(t, record, "http.subrequests.count", 1000)
	assertDecodedField(t, record, "http.subrequests.truncated_count", 1000-maxHTTPTraceRecords)
	assertDecodedField(t, record, "http.subrequests.total_ms_max", 999)
	requests := traceDetails(t, record, "http.subrequests.details")
	require.Len(t, requests, 25)
	require.Equal(t, "/24", requests[24]["path"])
	for key := range record {
		require.NotRegexp(t, `^(db\.queries|http\.subrequests)\.\d+\.`, key)
	}
}
