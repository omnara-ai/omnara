package metrics

import (
	"math"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
)

type ModelCostBacklogRecorder = MergeBacklogRecorder

type MergeBacklogRecorder struct {
	pending     prometheus.Gauge
	lastSuccess prometheus.Gauge
}

func NewModelCostBacklogRecorder(set *Set, ceiling int64) *MergeBacklogRecorder {
	return newMergeBacklogRecorder(set, "model_cost", "model cost",
		"Finished model calls whose cost is not yet merged into hourly usage totals", ceiling)
}

func NewMachineUsageBacklogRecorder(set *Set, ceiling int64) *MergeBacklogRecorder {
	return newMergeBacklogRecorder(set, "machine_usage", "machine usage",
		"Finished machine active and asleep periods not yet merged into hourly usage totals", ceiling)
}

func newMergeBacklogRecorder(set *Set, subsystem, label, pendingHelp string, ceiling int64) *MergeBacklogRecorder {
	namespace := set.Namespace()
	m := &MergeBacklogRecorder{
		pending: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Subsystem: subsystem, Name: "merge_backlog",
			Help: pendingHelp + ", counted up to " + strconv.FormatInt(ceiling, 10) +
				". Sampled by maintenance; use max across replicas, never sum. NaN before a sample or on failure.",
		}),
		lastSuccess: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Subsystem: subsystem, Name: "merge_backlog_sample_last_success_timestamp_seconds",
			Help: "Unix time of the last successful " + label + " merge backlog sample; zero before success.",
		}),
	}
	m.pending.Set(math.NaN())
	set.MustRegister(m.pending, m.lastSuccess)
	return m
}

func (m *MergeBacklogRecorder) Record(pending int64, err error) {
	if m == nil {
		return
	}
	if err != nil {
		m.pending.Set(math.NaN())
		return
	}
	m.pending.Set(float64(pending))
	m.lastSuccess.SetToCurrentTime()
}
