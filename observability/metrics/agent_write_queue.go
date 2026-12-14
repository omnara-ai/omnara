package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// AgentWriteQueueRecorder deliberately aggregates across agents and projects.
type AgentWriteQueueRecorder struct {
	waiting prometheus.Gauge
	wait    *prometheus.HistogramVec
}

func NewAgentWriteQueueRecorder(set *Set) *AgentWriteQueueRecorder {
	m := &AgentWriteQueueRecorder{
		waiting: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: set.Namespace(), Subsystem: "agent_write_queue", Name: "waiting",
			Help: "Input and tool result writes currently waiting for another local writer.",
		}),
		wait: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: set.Namespace(), Subsystem: "agent_write_queue", Name: "wait_seconds",
			Help:    "Time spent waiting for local agent write admission before opening a transaction.",
			Buckets: []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
		}, []string{"outcome"}),
	}
	set.MustRegister(m.waiting, m.wait)
	return m
}

func (m *AgentWriteQueueRecorder) StartWaiting() {
	if m != nil {
		m.waiting.Inc()
	}
}

func (m *AgentWriteQueueRecorder) StopWaiting() {
	if m != nil {
		m.waiting.Dec()
	}
}

func (m *AgentWriteQueueRecorder) Record(outcome string, elapsed time.Duration) {
	if m != nil {
		m.wait.WithLabelValues(outcome).Observe(elapsed.Seconds())
	}
}
