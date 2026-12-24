package metrics

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type StreamKind string

const (
	AgentSSE        StreamKind = "agent_sse"
	DaemonWebSocket StreamKind = "daemon_websocket"
	MCPSubscription StreamKind = "mcp_subscription"
)

type APIRequestRecorder struct {
	finite  *prometheus.HistogramVec
	streams map[StreamKind]*streamMetrics
}

type streamMetrics struct {
	setup, lifetime prometheus.Observer
	active          prometheus.Gauge
	unopened        prometheus.Counter
}

func NewAPIRequestRecorder(set *Set) *APIRequestRecorder {
	histogram := func(name, help string, buckets []float64, labels ...string) *prometheus.HistogramVec {
		return prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: set.Namespace(), Subsystem: SubsystemAPI, Name: name, Help: help, Buckets: buckets,
		}, labels)
	}
	short := []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300}
	finite := histogram("non_stream_request_duration_seconds",
		"Duration of external API requests that did not open a stream, excluding internal tool dispatches.",
		short, "kind", "status_class")
	setup := histogram("stream_setup_duration_seconds", "Time from request arrival to stream opening.", short, "kind")
	lifetime := histogram("stream_lifetime_seconds", "Time from stream opening to closure.",
		append(prometheus.ExponentialBuckets(0.1, 1.1, 164), 7*24*60*60), "kind")
	active := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: set.Namespace(), Subsystem: SubsystemAPI, Name: "streams_active",
		Help: "Currently open streams.",
	}, []string{"kind"})
	unopened := prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: set.Namespace(), Subsystem: SubsystemAPI, Name: "stream_unopened_total",
		Help: "Stream setup attempts that ended without opening a stream.",
	}, []string{"kind"})
	set.MustRegister(finite, setup, lifetime, active, unopened)
	m := &APIRequestRecorder{
		finite:  finite,
		streams: make(map[StreamKind]*streamMetrics),
	}
	for _, kind := range []string{"http", "mcp"} {
		for _, class := range []string{"2xx", "3xx", "4xx", "5xx", "other"} {
			finite.WithLabelValues(kind, class)
		}
	}
	for _, kind := range []StreamKind{AgentSSE, DaemonWebSocket, MCPSubscription} {
		m.streams[kind] = &streamMetrics{
			setup:    setup.WithLabelValues(string(kind)),
			lifetime: lifetime.WithLabelValues(string(kind)),
			active:   active.WithLabelValues(string(kind)),
			unopened: unopened.WithLabelValues(string(kind)),
		}
	}
	return m
}

type APIRequestTimer struct {
	mu              sync.Mutex
	recorder        *APIRequestRecorder
	kind            string
	stream          *streamMetrics
	started, opened time.Time
	done            bool
}

func (m *APIRequestRecorder) Start(isMCP bool) *APIRequestTimer {
	if m == nil {
		return nil
	}
	kind := "http"
	if isMCP {
		kind = "mcp"
	}
	return &APIRequestTimer{recorder: m, kind: kind, started: time.Now()}
}

func (t *APIRequestTimer) Attempt(kind StreamKind) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.done && t.stream == nil {
		t.stream = t.recorder.streams[kind]
	}
}

func (t *APIRequestTimer) Open() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done || t.stream == nil || !t.opened.IsZero() {
		return
	}
	t.opened = time.Now()
	t.stream.setup.Observe(t.opened.Sub(t.started).Seconds())
	t.stream.active.Inc()
}

func (t *APIRequestTimer) Finish(status int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done {
		return
	}
	t.done = true
	if t.opened.IsZero() {
		t.recorder.finite.WithLabelValues(t.kind, statusClass(status)).Observe(time.Since(t.started).Seconds())
		if t.stream != nil {
			t.stream.unopened.Inc()
		}
		return
	}
	t.stream.active.Dec()
	t.stream.lifetime.Observe(time.Since(t.opened).Seconds())
}

func statusClass(status int) string {
	switch status / 100 {
	case 2:
		return "2xx"
	case 3:
		return "3xx"
	case 4:
		return "4xx"
	case 5:
		return "5xx"
	default:
		return "other"
	}
}
