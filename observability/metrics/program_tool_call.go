package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const SubsystemProgramToolCall = "program_tool_call"

// ProgramToolCallGauges reads the API's code-mode execution capacity when metrics are scraped.
type ProgramToolCallGauges struct {
	Capacity     int
	Running      func() int
	PendingLimit int
	Pending      func() int
}

// ProgramToolCallRecorder measures tool calls that commands make through omnarad call. The
// tool label is a built-in tool's name, or a class (mcp, integration, other) for tools whose
// names come from configuration, so it stays bounded.
type ProgramToolCallRecorder struct {
	offersTotal       *prometheus.CounterVec
	executionsTotal   *prometheus.CounterVec
	executionDuration *prometheus.HistogramVec
	startDelay        prometheus.Histogram
	callDuration      *prometheus.HistogramVec
	waiting           prometheus.Gauge
}

func NewProgramToolCallRecorder(set *Set, gauges ProgramToolCallGauges) *ProgramToolCallRecorder {
	buckets := []float64{0.005, 0.025, 0.1, 0.25, 1, 2.5, 5, 15, 30, 60, 120, 300, 600}
	namespace := set.namespace
	m := &ProgramToolCallRecorder{
		offersTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Subsystem: SubsystemProgramToolCall, Name: "offers_total",
			Help: "Tool calls offered by daemons for commands, by tool and how the server answered the offer.",
		}, []string{"tool", "result"}),
		executionsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Subsystem: SubsystemProgramToolCall, Name: "executions_total",
			Help: "Claimed authorize and execute phases run by this API, by tool and the call's state afterwards.",
		}, []string{"tool", "phase", "result"}),
		executionDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Subsystem: SubsystemProgramToolCall, Name: "execution_duration_seconds",
			Help:    "Time a claimed phase held an execution slot, from claim to the tool's result or hand-off.",
			Buckets: buckets,
		}, []string{"tool_type", "phase"}),
		startDelay: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace, Subsystem: SubsystemProgramToolCall, Name: "start_delay_seconds",
			Help:    "Time an offered call waited for an execution slot on this API before claiming it.",
			Buckets: buckets,
		}),
		callDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Subsystem: SubsystemProgramToolCall, Name: "call_duration_seconds",
			Help:    "Time from a call's creation to its result, including approval and slot waits.",
			Buckets: buckets,
		}, []string{"tool_type", "outcome"}),
		waiting: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Subsystem: SubsystemProgramToolCall, Name: "waiting_runs",
			Help: "Runs on this API waiting for an execution slot.",
		}),
	}
	set.MustRegister(m.offersTotal, m.executionsTotal, m.executionDuration, m.startDelay, m.callDuration, m.waiting)
	if gauges.Running != nil {
		set.MustRegister(
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{
				Namespace: namespace, Subsystem: SubsystemProgramToolCall, Name: "running_runs",
				Help: "Execution slots in use on this API.",
			}, func() float64 { return float64(gauges.Running()) }),
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{
				Namespace: namespace, Subsystem: SubsystemProgramToolCall, Name: "run_capacity",
				Help: "Execution slots on this API.",
			}, func() float64 { return float64(gauges.Capacity) }),
		)
	}
	if gauges.Pending != nil {
		set.MustRegister(
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{
				Namespace: namespace, Subsystem: SubsystemProgramToolCall, Name: "pending_offers",
				Help: "Offers this API is serving, from admission until their result is reported or the waiter leaves.",
			}, func() float64 { return float64(gauges.Pending()) }),
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{
				Namespace: namespace, Subsystem: SubsystemProgramToolCall, Name: "pending_offer_limit",
				Help: "Offers this API serves at once before rejecting new ones.",
			}, func() float64 { return float64(gauges.PendingLimit) }),
		)
	}
	return m
}

// RecordOffer counts one offer's answer: created, resumed, listed, or a rejection reason.
func (m *ProgramToolCallRecorder) RecordOffer(tool, result string) {
	if m != nil {
		m.offersTotal.WithLabelValues(tool, result).Inc()
	}
}

func (m *ProgramToolCallRecorder) StartWaiting() {
	if m != nil {
		m.waiting.Inc()
	}
}

// RecordStartDelay ends a wait that got an execution slot.
func (m *ProgramToolCallRecorder) RecordStartDelay(delay time.Duration) {
	if m != nil {
		m.waiting.Dec()
		m.startDelay.Observe(delay.Seconds())
	}
}

// StopWaiting ends a wait for an execution slot that never got one.
func (m *ProgramToolCallRecorder) StopWaiting() {
	if m != nil {
		m.waiting.Dec()
	}
}

func (m *ProgramToolCallRecorder) RecordExecution(tool, toolType, phase, result string, duration time.Duration) {
	if m != nil {
		m.executionsTotal.WithLabelValues(tool, phase, result).Inc()
		m.executionDuration.WithLabelValues(toolType, phase).Observe(duration.Seconds())
	}
}

func (m *ProgramToolCallRecorder) RecordCallCompleted(toolType, outcome string, duration time.Duration) {
	if m != nil {
		m.callDuration.WithLabelValues(toolType, outcome).Observe(max(duration, 0).Seconds())
	}
}
