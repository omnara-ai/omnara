package cronschedule

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestValidateRejectsTimezonePrefixes(t *testing.T) {
	for _, expression := range []string{
		"TZ=UTC 0 9 * * *",
		"CRON_TZ=America/New_York 0 9 * * *",
		"  TZ=UTC 0 9 * * *",
	} {
		require.Error(t, Validate(expression, "UTC"), "expected %q to be rejected", expression)
	}
	require.NoError(t, Validate("0 9 * * *", "America/New_York"), "valid expression rejected")
}

func TestNextRejectsTimezonePrefixes(t *testing.T) {
	after := time.Date(2026, time.August, 17, 12, 0, 0, 0, time.UTC)
	_, err := Next("CRON_TZ=UTC 0 9 * * *", "UTC", after)
	require.Error(t, err, "expected timezone prefix to be rejected")
	next, err := Next("0 9 * * *", "UTC", after)
	require.NoError(t, err, "valid expression rejected")
	want := time.Date(2026, time.August, 18, 9, 0, 0, 0, time.UTC)
	require.True(t, next.Equal(want), "next fire = %v, want %v", next, want)
}

func TestNextFiresFixedTimesOncePerLocalDayAcrossDSTChanges(t *testing.T) {
	utc := func(month time.Month, day, hour, minute int) time.Time {
		return time.Date(2026, month, day, hour, minute, 0, 0, time.UTC)
	}
	tests := []struct {
		name       string
		expression string
		timezone   string
		from, to   time.Time
		want       []time.Time
	}{
		{
			name:       "fall back runs a fixed time in the repeated hour once",
			expression: "30 1 * * *",
			timezone:   "America/New_York",
			from:       utc(time.October, 31, 12, 0),
			to:         utc(time.November, 2, 12, 0),
			want:       []time.Time{utc(time.November, 1, 5, 30), utc(time.November, 2, 6, 30)},
		},
		{
			name:       "fall back in Europe runs a fixed time in the repeated hour once",
			expression: "30 2 * * *",
			timezone:   "Europe/Berlin",
			from:       utc(time.October, 24, 12, 0),
			to:         utc(time.October, 26, 12, 0),
			want:       []time.Time{utc(time.October, 25, 0, 30), utc(time.October, 26, 1, 30)},
		},
		{
			name:       "fall back keeps interval schedules running through the repeated hour",
			expression: "*/30 * * * *",
			timezone:   "America/New_York",
			from:       utc(time.November, 1, 4, 10),
			to:         utc(time.November, 1, 7, 10),
			want: []time.Time{
				utc(time.November, 1, 4, 30), utc(time.November, 1, 5, 0), utc(time.November, 1, 5, 30),
				utc(time.November, 1, 6, 0), utc(time.November, 1, 6, 30), utc(time.November, 1, 7, 0),
			},
		},
		{
			name:       "spring forward runs a skipped fixed time when the clocks change",
			expression: "30 2 * * *",
			timezone:   "America/New_York",
			from:       utc(time.March, 7, 12, 0),
			to:         utc(time.March, 9, 12, 0),
			want:       []time.Time{utc(time.March, 8, 7, 0), utc(time.March, 9, 6, 30)},
		},
		{
			name:       "spring forward at midnight still runs a daily midnight schedule",
			expression: "0 0 * * *",
			timezone:   "America/Santiago",
			from:       utc(time.September, 4, 12, 0),
			to:         utc(time.September, 7, 12, 0),
			want: []time.Time{
				utc(time.September, 5, 4, 0), utc(time.September, 6, 4, 0), utc(time.September, 7, 3, 0),
			},
		},
		{
			name:       "spring forward leaves fixed times outside the skipped hour alone",
			expression: "30 3 * * *",
			timezone:   "America/New_York",
			from:       utc(time.March, 7, 12, 0),
			to:         utc(time.March, 9, 12, 0),
			want:       []time.Time{utc(time.March, 8, 7, 30), utc(time.March, 9, 7, 30)},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Mirror the store: each completed firing schedules the next run from
			// the time it completed, shortly after the run was due.
			var fired []time.Time
			after := test.from
			for {
				next, err := Next(test.expression, test.timezone, after)
				require.NoError(t, err)
				if next.After(test.to) {
					break
				}
				fired = append(fired, next)
				after = next.Add(time.Minute)
			}
			require.True(t, slices.EqualFunc(fired, test.want, time.Time.Equal), "fired at %v, want %v", fired, test.want)
		})
	}
}

func TestRenderMessageFillsPlaceholders(t *testing.T) {
	firedAt := time.Date(2026, time.August, 17, 9, 0, 0, 0, time.UTC)
	lastFiredAt := firedAt.AddDate(0, 0, -1)
	data := MessageData("{{.trigger.fired_at}} 🚀", firedAt, &lastFiredAt)
	for _, test := range []struct{ template, want string }{
		{template: "no placeholders { } }}", want: "no placeholders { } }}"},
		{template: "{{.trigger.name}}", want: "{{.trigger.fired_at}} 🚀"},
		{template: "{{ .trigger.fired_at }}", want: "2026-08-17T09:00:00Z"},
		{template: "[{{\t.trigger.last_fired_at\n}}]", want: "[2026-08-16T09:00:00Z]"},
		{template: "{{.trigger.local_date}}{{.trigger.local_date}}", want: "2026-08-172026-08-17"},
		{template: `{{"{{"}}.trigger.name}}`, want: "{{.trigger.name}}"},
	} {
		got, err := RenderMessage(test.template, data)
		require.NoError(t, err, "template %q", test.template)
		require.Equal(t, test.want, got, "template %q", test.template)
	}
}

func TestValidateMessageTemplateRejectsUnsupportedPlaceholders(t *testing.T) {
	for _, messageTemplate := range []string{
		"{{", "{{.trigger.name", "{{}}", "{{.}}", "{{.trigger}}", "{{.trigger.}}", "{{.trigger.missing}}", "{{.missing}}",
		`{{printf "%s" .trigger.name}}`,
		`{{.trigger.name | html}}`,
		`{{range 1000000000000000}}{{end}}`,
		`{{if .trigger.last_fired_at}}{{range 1000000000000000}}{{end}}{{end}}`,
		`{{define "loop"}}{{template "loop"}}{{end}}{{template "loop"}}`,
	} {
		require.ErrorContains(t, ValidateMessageTemplate(messageTemplate), "unsupported placeholder",
			"template %q", messageTemplate)
	}
	require.Error(t, ValidateMessageTemplate("\xc3{{.trigger.last_fired_at}}\xa9"),
		"text must be valid before empty placeholders join it")
	err := ValidateMessageTemplate("{{.trigger.name}}\n{{printf \"Prepare the report for %s\" .trigger.name}}")
	require.EqualError(t, err, "invalid message template: unsupported placeholder on line 2",
		"message text must stay out of the error")
}

func TestRenderMessageRejectsDatabaseUnsafeOutput(t *testing.T) {
	for _, test := range []struct{ name, template, trigger string }{
		{name: "literal NUL", template: "before\x00after", trigger: "sample"},
		{name: "NUL from data", template: `Run {{ .trigger.name }}`, trigger: "before\x00after"},
		{name: "non-UTF-8 from data", template: `Run {{ .trigger.name }}`, trigger: "\xff"},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := MessageData(test.trigger, time.Time{}, nil)
			_, err := RenderMessage(test.template, data)
			require.Error(t, err, "expected database-unsafe rendered text to be rejected")
		})
	}
}

func TestRenderMessageRejectsOversizedSource(t *testing.T) {
	data := MessageData("sample", time.Time{}, nil)
	_, err := RenderMessage(strings.Repeat("a", MaxMessageTemplateBytes+1), data)
	require.Error(t, err, "expected oversized template source to be rejected")
}

func TestRenderMessageRejectsOversizedOutput(t *testing.T) {
	data := MessageData(strings.Repeat("a", maxRenderedMessageBytes/2), time.Time{}, nil)
	_, err := RenderMessage("{{.trigger.name}}{{.trigger.name}}", data)
	require.NoError(t, err, "output at the limit")
	_, err = RenderMessage("{{.trigger.name}}{{.trigger.name}}a", data)
	require.Error(t, err, "expected oversized rendered output to be rejected")
}
