package wideevent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestJSONHandlerFieldLimit(t *testing.T) {
	for _, total := range []int{199, 200, 201} {
		t.Run(fmt.Sprint(total), func(t *testing.T) {
			var buf bytes.Buffer
			logger := slog.New(NewJSONHandler(&buf, nil)).With("agent.id", "agent")
			// Count time, level, message and the attribute added by With.
			attrs := make([]slog.Attr, total-4)
			for i := range attrs {
				attrs[i] = slog.Int(fmt.Sprintf("field%03d", len(attrs)-1-i), i)
			}
			logger.LogAttrs(t.Context(), slog.LevelInfo, strings.Repeat(`"a,b"\`, 250), attrs...)

			record := oneRecord(t, &buf)
			require.Len(t, record, min(total, 200))
			require.Equal(t, "agent", record["agent.id"])
			if total <= 200 {
				require.NotContains(t, record, "event.overflow")
				require.NotContains(t, record, "event.overflow_count")
				return
			}
			require.Equal(t, float64(3), record["event.overflow_count"])
			// Selection is stable by name even when the logger receives fields in reverse order.
			require.Equal(t, float64(3), record["field193"])
			require.Equal(t, `{"field194":2,"field195":1,"field196":0}`, record["event.overflow"])
		})
	}
}

func TestFieldLimitPreservesIdentityAndTraceDetails(t *testing.T) {
	var buf bytes.Buffer
	ctx, event := Start(WithLogger(t.Context(), testLogger(&buf)), "worker.loop", Fields{
		"agent.id": "agent", "org.id": "org", "project.id": "project", "http.status_code": 500,
	})
	extra := Fields{}
	for i := range 250 {
		extra[fmt.Sprintf("a.%03d", i)] = i
	}
	event.Attach(extra)
	event.Error(errors.New("failed"))
	for i := range maxDBTraceRecords {
		AttachDBQuery(ctx, DBQueryTraceRecord{Name: "ListAgents", Duration: time.Duration(i) * time.Millisecond})
	}
	for range maxHTTPTraceRecords {
		AttachHTTPRequest(ctx, HTTPRequestTraceRecord{Method: "GET", Host: "example.org"})
	}
	event.Done(ctx)

	record := oneRecord(t, &buf)
	require.Len(t, record, 200)
	for _, key := range []string{
		"time", "level", "message", "event.id", "event.name", "event.started_at", "event.duration",
		"agent.id", "org.id", "project.id", "error.message", "http.status_code",
		"db.queries.count", "db.queries.duration_ms_max", "db.queries.slowest.name", "http.subrequests.count",
	} {
		require.Contains(t, record, key)
	}
	require.Len(t, traceDetails(t, record, "db.queries.details"), maxDBTraceRecords)
	require.Len(t, traceDetails(t, record, "http.subrequests.details"), maxHTTPTraceRecords)

	encoded, ok := record["event.overflow"].(string)
	require.True(t, ok)
	var overflow Fields
	require.NoError(t, json.Unmarshal([]byte(encoded), &overflow))
	require.Equal(t, float64(len(overflow)), record["event.overflow_count"])
	for key, value := range extra {
		got, kept := record[key]
		moved, spilled := overflow[key]
		require.NotEqual(t, kept, spilled, key)
		if spilled {
			got = moved
		}
		require.EqualValues(t, value, got, key)
	}
}

func TestFieldLimitCountsNestedValuesAndPreservesGroups(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(NewJSONHandler(&buf, nil))
	// A three-field header and 197 nested leaves fit exactly.
	logger.InfoContext(t.Context(), "fits", slog.Group("data", "items", make([]int, 196), "ok", true))
	require.NotContains(t, oneRecord(t, &buf), "event.overflow")

	buf.Reset()
	logger.WithGroup("data").InfoContext(t.Context(), "wide",
		"items", make([]int, 196), "ok", true, "id", uint64(9007199254740993))
	record := oneRecord(t, &buf)
	require.NotContains(t, record, "data")
	require.Equal(t, float64(198), record["event.overflow_count"])
	raw, ok := record["event.overflow"].(string)
	require.True(t, ok)
	var overflow struct {
		Data struct {
			Items []int
			OK    bool
			ID    uint64
		}
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &overflow))
	require.Len(t, overflow.Data.Items, 196)
	require.True(t, overflow.Data.OK)
	require.Equal(t, uint64(9007199254740993), overflow.Data.ID)
}

func TestFieldLimitPreservesReservedKeysAndScrubsBeforePacking(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(NewJSONHandler(&buf, nil))
	attrs := []slog.Attr{
		slog.String("event.overflow", "original"),
		slog.Int("event.overflow_count", 42),
		slog.String("z.detail", "password=private"),
	}
	for i := range 195 {
		attrs = append(attrs, slog.Int(fmt.Sprintf("field%03d", i), i))
	}
	logger.LogAttrs(t.Context(), slog.LevelInfo, "test", attrs...)
	require.NotContains(t, buf.String(), "private")
	record := oneRecord(t, &buf)
	require.Len(t, record, 200)
	require.Equal(t, float64(3), record["event.overflow_count"])
	require.Equal(t, `{"event.overflow":"original","event.overflow_count":42,"z.detail":"password=[REDACTED]"}`,
		record["event.overflow"])
}
