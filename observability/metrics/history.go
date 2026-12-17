package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type HistoryRejection string

const (
	HistoryOrganizationLimit HistoryRejection = "organization"
	HistoryMemoryLimit       HistoryRejection = "memory"
	HistoryCapacityLimit     HistoryRejection = "capacity"
	HistoryQueueTimeout      HistoryRejection = "timeout"
	HistoryBuildTimeout      HistoryRejection = "build_timeout"
)

type HistoryRecorder struct {
	rejections    *prometheus.CounterVec
	queueWait     prometheus.Observer
	encoderWait   prometheus.Observer
	delivering    prometheus.Gauge
	deliveryBytes prometheus.Gauge
}

func NewHistoryRecorder(set *Set, class string, counts func() (reserved, active int)) *HistoryRecorder {
	const subsystem = "api_history"
	labels := prometheus.Labels{"class": class}
	wait := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: set.namespace, Subsystem: subsystem, Name: "wait_seconds", ConstLabels: labels,
		Help:    "Wait per history page or replay batch, including immediate grants and unsuccessful waits.",
		Buckets: []float64{0.001, 0.005, 0.025, 0.1, 0.25, 0.6, 1, 2.5, 5, 10},
	}, []string{"stage"})
	m := &HistoryRecorder{
		queueWait:   wait.WithLabelValues("queue"),
		encoderWait: wait.WithLabelValues("encoder"),
		rejections: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: set.namespace, Subsystem: subsystem, Name: "rejections_total", ConstLabels: labels,
			Help: "History reads rejected during admission or preparation, including stream replay.",
		}, []string{"reason"}),
		deliveryBytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: set.namespace, Subsystem: subsystem, Name: "delivery_bytes", ConstLabels: labels,
			Help: "Encoded history bytes in delivery, excluding transport and MCP framing.",
		}),
		delivering: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: set.namespace, Subsystem: subsystem, Name: "delivering", ConstLabels: labels,
			Help: "History reservations held for delivery, including results held by an MCP response.",
		}),
	}
	for _, reason := range []HistoryRejection{
		HistoryOrganizationLimit, HistoryCapacityLimit, HistoryMemoryLimit, HistoryQueueTimeout, HistoryBuildTimeout,
	} {
		m.rejections.WithLabelValues(string(reason))
	}
	set.MustRegister(m.rejections, wait, m.delivering, m.deliveryBytes,
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: set.namespace, Subsystem: subsystem, Name: "reservations", ConstLabels: labels,
			Help: "History reads holding a reservation on this API replica, including waiting and delivery.",
		}, func() float64 {
			reserved, _ := counts()
			return float64(reserved)
		}),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: set.namespace, Subsystem: subsystem, Name: "active_builds", ConstLabels: labels,
			Help: "History reads occupying a build slot on this API replica.",
		}, func() float64 {
			_, active := counts()
			return float64(active)
		}),
	)
	return m
}

func (m *HistoryRecorder) Reject(reason HistoryRejection) {
	if m != nil {
		m.rejections.WithLabelValues(string(reason)).Inc()
	}
}

func (m *HistoryRecorder) RecordQueueWait(wait time.Duration) {
	if m != nil {
		m.queueWait.Observe(wait.Seconds())
	}
}

func (m *HistoryRecorder) RecordEncoderWait(wait time.Duration) {
	if m != nil {
		m.encoderWait.Observe(wait.Seconds())
	}
}

func (m *HistoryRecorder) StartDelivery(size int) {
	if m != nil {
		m.delivering.Inc()
		m.deliveryBytes.Add(float64(size))
	}
}

func (m *HistoryRecorder) FinishDelivery(size int) {
	if m != nil {
		m.delivering.Dec()
		m.deliveryBytes.Sub(float64(size))
	}
}
