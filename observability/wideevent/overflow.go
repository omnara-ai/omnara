package wideevent

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"maps"
	"slices"
	"strings"
)

const (
	maxLogFields     = 200
	overflowKey      = "event.overflow"
	overflowCountKey = "event.overflow_count"
)

// slog.JSONHandler sends one complete, scrubbed event per Write.
type fieldLimitWriter struct{ dst io.Writer }

func (w fieldLimitWriter) Write(line []byte) (int, error) {
	if bytes.Count(line, []byte(",")) < maxLogFields || fieldCount(line) <= maxLogFields {
		return w.dst.Write(line)
	}
	limited, err := packOverflow(line)
	if err != nil {
		return w.dst.Write(line)
	}
	n, err := w.dst.Write(limited)
	if err != nil {
		return 0, err
	}
	if n != len(limited) {
		return 0, io.ErrShortWrite
	}
	return len(line), nil
}

// Each comma outside a JSON string adds one leaf. Empty containers count as one.
func fieldCount(value []byte) int {
	count := 1
	inString := false
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '\\':
			i++
		case '"':
			inString = !inString
		case ',':
			if !inString {
				count++
			}
		}
	}
	return count
}

func packOverflow(line []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(line, &fields); err != nil {
		return nil, err
	}
	keys := slices.SortedFunc(maps.Keys(fields), func(a, b string) int {
		return cmp.Or(cmp.Compare(fieldPriority(a), fieldPriority(b)), strings.Compare(a, b))
	})

	remaining := maxLogFields - 2
	kept := make(map[string]any, maxLogFields)
	overflow := make(map[string]json.RawMessage)
	moved := 0
	for _, key := range keys {
		value := fields[key]
		width := fieldCount(value)
		if width <= remaining && key != overflowKey && key != overflowCountKey {
			kept[key] = value
			remaining -= width
		} else {
			overflow[key] = value
			moved += width
		}
	}
	extra, err := json.Marshal(overflow)
	if err != nil {
		return nil, err
	}
	kept[overflowKey] = string(extra)
	kept[overflowCountKey] = moved
	packed, err := json.Marshal(kept)
	if err != nil {
		return nil, err
	}
	return append(packed, '\n'), nil
}

func fieldPriority(key string) int {
	switch key {
	case "time", "level", "message", "source", "event.id", "event.name", "event.started_at", "event.duration",
		"parent.event.id", "parent.event.name", "agent.id", "org.id", "project.id", "request.id", "trace.id",
		"agent_id", "error", "error.message", "error.stack", "error.kind", "error.code":
		return 0
	case "http.status_code", "http.method", "http.path", "http.route", "db.queries.details", "http.subrequests.details":
		return 1
	}
	if strings.HasPrefix(key, "db.queries.") || strings.HasPrefix(key, "http.subrequests.") ||
		strings.HasPrefix(key, "error.") || strings.HasSuffix(key, ".error") {
		return 2
	}
	return 3
}
