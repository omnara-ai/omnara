//go:build !race

package cronschedule

import (
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestNextIsStrictlyMonotonicAroundTransitions(t *testing.T) {
	exprs := []string{"0 0 * * *", "0 3 * * *", "30 2 * * *", "15 2 * * *", "0 12 * * *", "*/15 * * * *", "0 * * * *"}
	for _, zone := range sweepZones {
		loc, err := time.LoadLocation(zone)
		require.NoError(t, err, "load %s", zone)
		for _, transition := range transitionsIn(loc, 2026) {
			for _, expr := range exprs {
				after := transition.Add(-12 * time.Hour)
				for after.Before(transition.Add(12 * time.Hour)) {
					next, err := Next(expr, zone, after)
					require.NoError(t, err, "%s %s", zone, expr)
					require.True(t, next.After(after), "%s %s: Next(%v) = %v is not after its input", zone, expr, after, next)
					after = after.Add(time.Minute)
				}
			}
		}
	}
}

func TestNextMatchesRobfigForWildcardHourSchedules(t *testing.T) {
	zones := []string{
		"UTC", "America/New_York", "America/Chicago", "America/Los_Angeles",
		"Europe/London", "Europe/Berlin", "Australia/Sydney", "America/Santiago", "Asia/Tehran",
	}
	exprs := []string{
		"0 * * * *", "*/15 * * * *", "*/30 * * * *", "17 * * * *",
		"*/5 * * * *", "30 * * * *", "0 */2 * * *",
	}
	for _, zone := range zones {
		loc, err := time.LoadLocation(zone)
		require.NoError(t, err, "load %s", zone)
		transitions := transitionsIn(loc, 2026)
		for _, expr := range exprs {
			schedule, err := parser.Parse(expr)
			require.NoError(t, err, "parse %q", expr)
			check := func(after time.Time) {
				got, err := Next(expr, zone, after)
				require.NoError(t, err, "%s %s", zone, expr)
				want := schedule.Next(after.In(loc)).UTC()
				require.True(t, got.Equal(want), "%s %s after %v: got %v, robfig/cron %v", zone, expr, after, got, want)
			}
			for _, transition := range transitions {
				after := transition.Add(-6 * time.Hour)
				for after.Before(transition.Add(6 * time.Hour)) {
					check(after)
					after = after.Add(time.Minute)
				}
			}
			after := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
			for range 1500 {
				got, err := Next(expr, zone, after)
				require.NoError(t, err, "%s %s", zone, expr)
				want := schedule.Next(after.In(loc)).UTC()
				require.True(t, got.Equal(want), "%s %s after %v: got %v, robfig/cron %v", zone, expr, after, got, want)
				after = got
			}
		}
	}
}
