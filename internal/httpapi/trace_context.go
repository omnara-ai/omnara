package httpapi

import (
	"net/http"
	"strings"
)

const (
	traceParentHeader = "Traceparent"
	traceStateHeader  = "Tracestate"
)

// normalizeTraceContextHeaders gives each W3C Trace Context header at most
// one value before the generated binding reads it, since the binding rejects
// a header sent as several fields. The specification lets a tracestate be
// split across fields, to be combined in order. A traceparent sent more than
// once is malformed, and is ignored together with its tracestate rather than
// failing the request.
func normalizeTraceContextHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch states := r.Header[traceStateHeader]; {
		case len(r.Header[traceParentHeader]) > 1:
			r.Header.Del(traceParentHeader)
			r.Header.Del(traceStateHeader)
		case len(states) > 1:
			r.Header.Set(traceStateHeader, strings.Join(states, ","))
		}
		next.ServeHTTP(w, r)
	})
}
