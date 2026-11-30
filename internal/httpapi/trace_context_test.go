package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNormalizeTraceContextHeaders(t *testing.T) {
	const traceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	for name, test := range map[string]struct {
		parents, states         []string
		wantParents, wantStates []string
	}{
		"absent":             {},
		"single values pass": {[]string{traceParent}, []string{"a=1"}, []string{traceParent}, []string{"a=1"}},
		"tracestate fields combine in order": {
			[]string{traceParent}, []string{"a=1", "b=2,c=3"}, []string{traceParent}, []string{"a=1,b=2,c=3"},
		},
		"repeated traceparent is ignored with its tracestate": {
			[]string{traceParent, traceParent}, []string{"a=1"}, nil, nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/", nil)
			for _, value := range test.parents {
				request.Header.Add(traceParentHeader, value)
			}
			for _, value := range test.states {
				request.Header.Add(traceStateHeader, value)
			}
			var seen http.Header
			normalizeTraceContextHeaders(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				seen = r.Header
			})).ServeHTTP(httptest.NewRecorder(), request)
			require.Equal(t, test.wantParents, seen.Values(traceParentHeader))
			require.Equal(t, test.wantStates, seen.Values(traceStateHeader))
		})
	}
}
