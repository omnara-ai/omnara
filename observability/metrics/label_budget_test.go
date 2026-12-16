package metrics

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
)

func TestMetricLabelBytes(t *testing.T) {
	set := New()
	models := NewModelCallRecorder(set)
	exact := strings.Repeat("ü", maxLabelBytes/2)
	ttft := time.Second
	models.Observe(ModelCallSample{Model: exact, EndpointHost: exact})
	for i := range 1000 {
		models.Observe(ModelCallSample{
			Model: exact + strconv.Itoa(i), EndpointHost: strings.Repeat("x", 7500), TTFT: &ttft,
			UsageReported: true, InputTokens: 3,
		})
	}
	client := NewHTTPClientRecorder(set, SubsystemHTTPClient)
	client.RecordRequest(HTTPRequestData{Host: exact + "x", Path: "/\xff", Method: http.MethodGet, StatusCode: 200})

	body := scrapeMetrics(t, set)
	require.Contains(t, body, `endpoint_host="`+exact+`",model="`+exact+`"`)
	require.NotContains(t, body, exact+"0")
	require.Equal(t, 2, strings.Count(body, "omnara_model_call_attempts_total{"))
	for _, sample := range []string{
		`omnara_model_call_label_overflows_total{field="model",reason="size"} 1000`,
		`omnara_model_call_label_overflows_total{field="endpoint_host",reason="size"} 1000`,
		`omnara_http_client_label_overflows_total{field="host",reason="size"} 1`,
		`omnara_http_client_label_overflows_total{field="path",reason="encoding"} 1`,
		`omnara_model_call_input_tokens_total{api_format="unknown",api_variant="unknown",` +
			`endpoint_host="__overflow__",model="__overflow__"} 3000`,
	} {
		requireSample(t, body, sample)
	}
}

func TestDynamicPairDetachesAndReusesLabelStorage(t *testing.T) {
	budget := newLabelBudget(New(), SubsystemHTTPClient)
	raw := "example.org/models" + strings.Repeat("x", 7500)
	host, path := raw[:len("example.org")], raw[len("example.org"):len("example.org/models")]
	h, p := budget.dynamicPair(host, path)
	require.Equal(t, host, h)
	require.Equal(t, path, p)
	require.NotSame(t, unsafe.StringData(host), unsafe.StringData(h))
	require.NotSame(t, unsafe.StringData(path), unsafe.StringData(p))

	nextHost, nextPath := budget.dynamicPair(strings.Clone(host), strings.Clone(path))
	require.Same(t, unsafe.StringData(h), unsafe.StringData(nextHost))
	require.Same(t, unsafe.StringData(p), unsafe.StringData(nextPath))
	require.Len(t, budget.pairs, 1)
	for key := range budget.pairs {
		require.Same(t, unsafe.StringData(h), unsafe.StringData(key[0]))
		require.Same(t, unsafe.StringData(p), unsafe.StringData(key[1]))
	}
}

func TestDynamicMetricPairs(t *testing.T) {
	set := New()
	client := NewHTTPClientRecorder(set, SubsystemHTTPClient)
	models := NewModelCallRecorder(set)
	transport := NewObservedHTTPTransport(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}), client, WithDynamicHTTPClientLabels())
	record := func(i int) {
		host := "provider" + strconv.Itoa(i) + ".example"
		models.Observe(ModelCallSample{Model: "demo", EndpointHost: host})
		resp, err := transport.RoundTrip(httptest.NewRequest(http.MethodPost, "https://"+host, nil))
		if err != nil {
			t.Errorf("round trip: %v", err)
			return
		}
		_ = resp.Body.Close()
	}
	record(0)
	start := make(chan struct{})
	var wg sync.WaitGroup
	const workers = 8
	for worker := range workers {
		wg.Go(func() {
			<-start
			for i := worker; i < maxDynamicPairs+1000; i += workers {
				record(i)
			}
		})
	}
	close(start)
	wg.Wait()
	record(0)
	client.RecordRequest(HTTPRequestData{Host: "event_webhook", Path: "/*", Method: http.MethodPost})
	body := scrapeMetrics(t, set)
	require.Equal(t, maxDynamicPairs+1, strings.Count(body, "omnara_model_call_attempts_total{"))
	require.Equal(t, maxDynamicPairs+2, strings.Count(body, "omnara_http_client_requests_total{"))
	require.Contains(t, body, `host="event_webhook"`)
	requireSample(t, body, `omnara_http_client_requests_total{code="200",error_kind="none",`+
		`host="provider0.example",method="POST",path="/*",result="success"} 3`)
	for _, family := range []string{"model_call", "http_client"} {
		requireSample(t, body, "omnara_"+family+`_label_overflows_total{field="pair",reason="cardinality"} 1000`)
	}
}

func TestHTTPLabelBudgetLeavesRequestIntact(t *testing.T) {
	set := New()
	path := "/" + strings.Repeat("a", 7500)
	req := httptest.NewRequest(http.MethodPost, "https://example.org"+path+"?a=b", nil)
	req.Header.Set("Authorization", "example-signature")
	transport := NewObservedHTTPTransport(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, path+"?a=b", r.URL.RequestURI())
		require.Equal(t, "example-signature", r.Header.Get("Authorization"))
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}), NewHTTPClientRecorder(set, SubsystemHTTPClient), WithHTTPClientPathLabel(path), WithDynamicHTTPClientLabels())
	res, err := transport.RoundTrip(req)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	body := scrapeMetrics(t, set)
	require.NotContains(t, body, path)
	require.Contains(t, body, `host="example.org",method="POST",path="__overflow__"`)
}
