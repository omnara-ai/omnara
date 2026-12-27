package cronschedule

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var sweepZones = []string{
	"UTC",
	"America/New_York",
	"America/Chicago",
	"America/Denver",
	"America/Los_Angeles",
	"Europe/London",
	"Europe/Berlin",
	"Europe/Dublin",
	"Australia/Sydney",
	"Australia/Lord_Howe",
	"Pacific/Chatham",
	"America/Santiago",
	"America/Havana",
	"Asia/Tehran",
}

var fixedDailySchedules = []string{"0 0 * * *", "0 12 * * *", "30 2 * * *", "15 2 * * *", "0 3 * * *"}

func TestNextFiresFixedSchedulesOncePerLocalDayAcrossTransitions(t *testing.T) {
	for _, zone := range sweepZones {
		loc, err := time.LoadLocation(zone)
		require.NoError(t, err, "load %s", zone)
		from := time.Date(2026, 1, 1, 0, 0, 0, 0, loc).Add(-time.Minute)
		to := time.Date(2027, 1, 1, 0, 0, 0, 0, loc)
		for _, expr := range fixedDailySchedules {
			dates := firedLocalDates(t, expr, zone, loc, from, to)
			require.Len(t, dates, 365, "%s %s: local days fired in 2026", zone, expr)
			for i, date := range dates {
				if i == 0 {
					continue
				}
				gap := int(date.Sub(dates[i-1]).Hours() / 24)
				if gap == 0 {
					t.Fatalf("%s %s: fired twice on %s", zone, expr, date.Format("2006-01-02"))
				}
				if gap > 1 {
					t.Fatalf("%s %s: skipped a day between %s and %s",
						zone, expr, dates[i-1].Format("2006-01-02"), date.Format("2006-01-02"))
				}
			}
		}
	}
}

func TestNextFiresFixedWeeklyScheduleOncePerWeekAcrossTransitions(t *testing.T) {
	const expr = "0 3 * * 1"
	for _, zone := range sweepZones {
		loc, err := time.LoadLocation(zone)
		require.NoError(t, err, "load %s", zone)
		dates := firedLocalDates(t, expr, zone, loc, time.Date(2026, 1, 1, 0, 0, 0, 0, loc).Add(-time.Minute),
			time.Date(2027, 1, 1, 0, 0, 0, 0, loc))
		require.Len(t, dates, 52, "%s %s: Mondays fired in 2026", zone, expr)
		for i, date := range dates {
			require.Equal(t, time.Monday, date.Weekday(), "%s %s", zone, expr)
			if i == 0 {
				continue
			}
			if days := int(date.Sub(dates[i-1]).Hours() / 24); days != 7 {
				t.Fatalf("%s %s: %d days between %s and %s", zone, expr, days,
					dates[i-1].Format("2006-01-02"), date.Format("2006-01-02"))
			}
		}
	}
}

func TestNextHandlesSubHourOffsetZones(t *testing.T) {
	fired := firedInstants(t, "0 12 * * *", "Australia/Lord_Howe",
		time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC), time.Date(2026, 4, 8, 0, 0, 0, 0, time.UTC))
	got := make([]time.Time, 0, len(fired))
	for _, instant := range fired {
		got = append(got, instant.UTC())
	}
	require.Equal(t, []time.Time{
		time.Date(2026, 4, 3, 1, 0, 0, 0, time.UTC),
		time.Date(2026, 4, 4, 1, 0, 0, 0, time.UTC),
		time.Date(2026, 4, 5, 1, 30, 0, 0, time.UTC),
		time.Date(2026, 4, 6, 1, 30, 0, 0, time.UTC),
		time.Date(2026, 4, 7, 1, 30, 0, 0, time.UTC),
	}, got, "Lord Howe noon fires across the half-hour fall-back")
}

func firedLocalDates(t *testing.T, expr, zone string, loc *time.Location, from, to time.Time) []time.Time {
	t.Helper()
	var dates []time.Time
	for _, inst := range firedInstants(t, expr, zone, from, to) {
		local := inst.In(loc)
		dates = append(dates, time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC))
	}
	return dates
}

func firedInstants(t *testing.T, expr, zone string, from, to time.Time) []time.Time {
	t.Helper()
	var fired []time.Time
	after := from
	for {
		next, err := Next(expr, zone, after)
		require.NoError(t, err, "%s %s", zone, expr)
		require.True(t, next.After(after), "%s %s: Next(%v) = %v is not after its input", zone, expr, after, next)
		if !next.Before(to) {
			return fired
		}
		fired = append(fired, next)
		after = next.Add(time.Minute)
	}
}

func transitionsIn(loc *time.Location, year int) []time.Time {
	var out []time.Time
	t := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(year+1, 1, 1, 0, 0, 0, 0, time.UTC)
	prev := offsetAt(loc, t)
	for t.Before(end) {
		next := t.Add(time.Hour)
		if off := offsetAt(loc, next); off != prev {
			for m := t; !m.After(next); m = m.Add(time.Minute) {
				if offsetAt(loc, m) != prev {
					out = append(out, m)
					break
				}
			}
			prev = off
		}
		t = next
	}
	return out
}
