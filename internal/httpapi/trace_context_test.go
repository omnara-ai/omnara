package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDropRepeatedTraceParent(t *testing.T) {
	const traceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	for name, test := range map[string]struct {
		parents, want []string
	}{
		"absent":              {},
		"single value passes": {[]string{traceParent}, []string{traceParent}},
		"repeated is ignored": {[]string{traceParent, traceParent}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/", nil)
			for _, value := range test.parents {
				request.Header.Add(traceParentHeader, value)
			}
			var seen http.Header
			dropRepeatedTraceParent(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				seen = r.Header
			})).ServeHTTP(httptest.NewRecorder(), request)
			require.Equal(t, test.want, seen.Values(traceParentHeader))
		})
	}
}
