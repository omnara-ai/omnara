package metrics

import (
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMergeBacklogDistinguishesEmptyFailedAndStaleSamples(t *testing.T) {
	for subsystem, newRecorder := range map[string]func(*Set, int64) *MergeBacklogRecorder{
		"model_cost":    NewModelCostBacklogRecorder,
		"machine_usage": NewMachineUsageBacklogRecorder,
	} {
		t.Run(subsystem, func(t *testing.T) {
			set := New()
			m := newRecorder(set, 100)
			value := func(name string) (float64, string) {
				t.Helper()
				families, err := set.registry.Gather()
				require.NoError(t, err)
				for _, family := range families {
					if family.GetName() == "omnara_"+subsystem+"_"+name {
						require.Len(t, family.Metric, 1)
						return family.Metric[0].GetGauge().GetValue(), family.GetHelp()
					}
				}
				t.Fatalf("missing metric %s", name)
				return 0, ""
			}
			pending, help := value("merge_backlog")
			require.True(t, math.IsNaN(pending))
			require.Contains(t, help, "up to 100.", help)
			lastSuccess, _ := value("merge_backlog_sample_last_success_timestamp_seconds")
			require.Zero(t, lastSuccess)

			m.Record(7, nil)
			pending, _ = value("merge_backlog")
			require.Equal(t, 7.0, pending)
			lastSuccess, _ = value("merge_backlog_sample_last_success_timestamp_seconds")
			require.Positive(t, lastSuccess)

			m.Record(0, errors.New("database unavailable"))
			pending, _ = value("merge_backlog")
			require.True(t, math.IsNaN(pending))
			stale, _ := value("merge_backlog_sample_last_success_timestamp_seconds")
			require.Equal(t, lastSuccess, stale)

			m.Record(0, nil)
			pending, _ = value("merge_backlog")
			require.Zero(t, pending)
		})
	}
}
