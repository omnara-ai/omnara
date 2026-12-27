package metrics

import (
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	maxLabelBytes   = 512
	maxDynamicPairs = 256
	overflowLabel   = "__overflow__"
)

type labelBudget struct {
	mu        sync.Mutex
	pairs     map[[2]string][2]string
	overflows *prometheus.CounterVec
}

func newLabelBudget(set *Set, subsystem string) *labelBudget {
	overflows := prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: set.namespace, Subsystem: subsystem, Name: "label_overflows_total",
		Help: "Metric labels replaced because a value was invalid or a label budget was exceeded.",
	}, []string{"field", "reason"})
	set.MustRegister(overflows)
	return &labelBudget{pairs: make(map[[2]string][2]string), overflows: overflows}
}

func (b *labelBudget) value(field, value string) string {
	switch {
	case len(value) > maxLabelBytes:
		b.overflows.WithLabelValues(field, "size").Inc()
	case !utf8.ValidString(value):
		b.overflows.WithLabelValues(field, "encoding").Inc()
	default:
		return value
	}
	return overflowLabel
}

func (b *labelBudget) dynamicPair(first, second string) (string, string) {
	if first == overflowLabel && second == overflowLabel {
		return first, second
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if pair, ok := b.pairs[[2]string{first, second}]; ok {
		return pair[0], pair[1]
	}
	if len(b.pairs) >= maxDynamicPairs {
		b.overflows.WithLabelValues("pair", "cardinality").Inc()
		return overflowLabel, overflowLabel
	}
	pair := [2]string{strings.Clone(first), strings.Clone(second)}
	b.pairs[pair] = pair
	return pair[0], pair[1]
}
