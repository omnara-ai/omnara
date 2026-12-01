package httpapi

import "net/http"

const traceParentHeader = "Traceparent"

// dropRepeatedTraceParent removes a traceparent sent as several fields before
// the generated binding reads it, since the binding rejects a repeated header.
// Such a traceparent is malformed, and the specification has it ignored
// rather than failing the request.
func dropRepeatedTraceParent(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header[traceParentHeader]) > 1 {
			r.Header.Del(traceParentHeader)
		}
		next.ServeHTTP(w, r)
	})
}
