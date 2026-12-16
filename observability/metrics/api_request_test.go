package metrics

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAPIRequestTiming(t *testing.T) {
	set := New()
	recorder := NewAPIRequestRecorder(set)
	synctest.Test(t, func(t *testing.T) {
		request := recorder.Start(false)
		request.Attempt(AgentSSE)
		<-time.After(25 * time.Millisecond)
		request.Open()
		<-time.After(25 * time.Hour)
		request.Open()
		request.Finish(http.StatusOK)
		request.Finish(http.StatusOK)

		request = recorder.Start(false)
		request.Attempt(AgentSSE)
		request.Open()
		<-time.After(8 * 24 * time.Hour)
		request.Finish(http.StatusOK)

		failed := recorder.Start(true)
		failed.Attempt(MCPSubscription)
		failed.Finish(http.StatusBadRequest)
		failed.Open()
		recorder.Start(false).Finish(http.StatusOK)
	})

	body := scrapeMetrics(t, set)
	for _, sample := range []string{
		`omnara_api_stream_setup_duration_seconds_count{kind="agent_sse"} 2`,
		`omnara_api_stream_setup_duration_seconds_sum{kind="agent_sse"} 0.025`,
		`omnara_api_stream_lifetime_seconds_bucket{kind="agent_sse",le="604800"} 1`,
		`omnara_api_stream_lifetime_seconds_bucket{kind="agent_sse",le="+Inf"} 2`,
		`omnara_api_stream_lifetime_seconds_sum{kind="agent_sse"} 781200`,
		`omnara_api_streams_active{kind="agent_sse"} 0`,
		`omnara_api_stream_unopened_total{kind="mcp_subscription"} 1`,
		`omnara_api_stream_lifetime_seconds_count{kind="mcp_subscription"} 0`,
		`omnara_api_non_stream_request_duration_seconds_count{kind="mcp",status_class="4xx"} 1`,
		`omnara_api_non_stream_request_duration_seconds_count{kind="http",status_class="2xx"} 1`,
	} {
		requireSample(t, body, sample)
	}
	require.Equal(t, 166, strings.Count(body, `omnara_api_stream_lifetime_seconds_bucket{kind="agent_sse"`))
}

func TestAPIStreamClosesOnce(t *testing.T) {
	set := New()
	recorder := NewAPIRequestRecorder(set)
	request := recorder.Start(false)
	request.Attempt(DaemonWebSocket)
	request.Open()
	requireSample(t, scrapeMetrics(t, set), `omnara_api_streams_active{kind="daemon_websocket"} 1`)

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(request.Open)
		wg.Go(func() { request.Finish(http.StatusSwitchingProtocols) })
	}
	wg.Wait()
	body := scrapeMetrics(t, set)
	requireSample(t, body, `omnara_api_streams_active{kind="daemon_websocket"} 0`)
	requireSample(t, body, `omnara_api_stream_lifetime_seconds_count{kind="daemon_websocket"} 1`)
	requireSample(t, body, `omnara_api_non_stream_request_duration_seconds_count{kind="http",status_class="other"} 0`)
}
