package maintenance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/observability/metrics"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

func TestJitteredMaintenanceDelayStaysWithinTenPercent(t *testing.T) {
	interval := 10 * time.Second
	var first time.Duration
	var varied bool
	for range 1000 {
		delay := jitteredMaintenanceDelay(interval)
		if delay < 9*time.Second || delay > 11*time.Second {
			t.Fatalf("jittered delay = %s, want between 9s and 11s", delay)
		}
		if first == 0 {
			first = delay
		} else if delay != first {
			varied = true
		}
	}
	require.True(t, varied, "1000 jitter samples were all %s", first)
}

func TestMaintenanceJobDoesNotOverlapItself(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		release := make(chan struct{})
		var calls atomic.Int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			runMaintenanceJob(ctx, time.Second, nil, maintenanceJob{
				"test", time.Second, time.Second, func(context.Context) maintenanceResult {
					if calls.Add(1) == 1 {
						<-release
					}
					return maintenanceResult{}
				},
			})
		}()
		time.Sleep(time.Hour) //nolint:omnaralint // Advance synctest's virtual clock.
		require.EqualValues(t, 1, calls.Load(), "a blocked run must not start another")
		close(release)
		time.Sleep(1500 * time.Millisecond) //nolint:omnaralint // Advance synctest's virtual clock.
		cancel()
		<-done
		require.EqualValues(t, 2, calls.Load())
	})
}

func TestMaintenanceJobRecoversAndContinuesAfterPanic(t *testing.T) {
	var output bytes.Buffer
	ctx, cancel := context.WithCancel(logpkg.WithLogger(t.Context(), slog.New(slog.NewJSONHandler(&output, nil))))
	set := metrics.New()
	var calls atomic.Int32
	runMaintenanceJob(ctx, time.Millisecond, metrics.NewJobRecorder(set, metrics.SubsystemMaintenance), maintenanceJob{
		"test", time.Millisecond, time.Millisecond, func(context.Context) maintenanceResult {
			if calls.Add(1) == 1 {
				panic("test panic")
			}
			cancel()
			return maintenanceResult{}
		},
	})
	require.EqualValues(t, 2, calls.Load())
	require.Contains(t, output.String(), `"maintenance.job.name":"test"`)
	require.Contains(t, output.String(), "maintenance job panicked: test panic")
	require.Contains(t, output.String(), `"error.stack"`)
	response := httptest.NewRecorder()
	set.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Contains(t, response.Body.String(), `omnara_maintenance_job_runs_total{job="test",result="error"} 1`)
	require.Contains(t, response.Body.String(), `omnara_maintenance_job_runs_total{job="test",result="canceled"} 1`)
}

func TestMaintenanceJobRerunsWhileBehindThenWaitsItsInterval(t *testing.T) {
	for _, test := range []struct {
		name      string
		moreDelay time.Duration
		want      []time.Duration
	}{
		{name: "paced", moreDelay: time.Second, want: []time.Duration{0, time.Second, 2 * time.Second}},
		{name: "back to back", moreDelay: 0, want: []time.Duration{0, 0, 0}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				start := time.Now()
				var runs []time.Duration
				done := make(chan struct{})
				go func() {
					defer close(done)
					runMaintenanceJob(ctx, time.Second, nil, maintenanceJob{
						"test", time.Hour, test.moreDelay, func(context.Context) maintenanceResult {
							runs = append(runs, time.Since(start))
							return maintenanceResult{more: len(runs) < 3}
						},
					})
				}()
				time.Sleep(67 * time.Minute) //nolint:omnaralint // Advance synctest's virtual clock.
				cancel()
				<-done
				require.Len(t, runs, 4)
				require.Equal(t, test.want, runs[:3])
				require.GreaterOrEqual(t, runs[3]-runs[2], 54*time.Minute)
				require.LessOrEqual(t, runs[3]-runs[2], 66*time.Minute)
			})
		})
	}
}

func TestMaintenanceJobBacksOffAfterFailuresThenWaitsItsInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(logpkg.WithLogger(t.Context(), slog.New(slog.DiscardHandler)))
		start := time.Now()
		var runs []time.Duration
		done := make(chan struct{})
		go func() {
			defer close(done)
			runMaintenanceJob(ctx, time.Second, nil, maintenanceJob{
				"test", time.Hour, time.Second, func(context.Context) maintenanceResult {
					runs = append(runs, time.Since(start))
					if len(runs) < 5 || len(runs) == 6 {
						return maintenanceResult{err: errors.New("store failed")}
					}
					return maintenanceResult{}
				},
			})
		}()
		time.Sleep(67 * time.Minute) //nolint:omnaralint // Advance synctest's virtual clock.
		cancel()
		<-done
		require.Len(t, runs, 7)
		for i, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second} {
			require.GreaterOrEqual(t, runs[i+1]-runs[i], want*9/10)
			require.LessOrEqual(t, runs[i+1]-runs[i], want*11/10)
		}
		require.GreaterOrEqual(t, runs[5]-runs[4], 54*time.Minute)
		require.LessOrEqual(t, runs[5]-runs[4], 66*time.Minute)
		require.LessOrEqual(t, runs[6]-runs[5], 1100*time.Millisecond, "a success must reset the backoff")
	})
}

func TestMaintenanceJobScheduledFailureSkipsTheErrorRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(logpkg.WithLogger(t.Context(), slog.New(slog.DiscardHandler)))
		start := time.Now()
		var runs []time.Duration
		done := make(chan struct{})
		go func() {
			defer close(done)
			runMaintenanceJob(ctx, time.Second, nil, maintenanceJob{
				"test", time.Hour, time.Second, func(context.Context) maintenanceResult {
					runs = append(runs, time.Since(start))
					return maintenanceResult{err: errors.New("provider failed"), retryScheduled: true, more: len(runs) == 1}
				},
			})
		}()
		time.Sleep(67 * time.Minute) //nolint:omnaralint // Advance synctest's virtual clock.
		cancel()
		<-done
		require.Len(t, runs, 3)
		require.Equal(t, time.Second, runs[1], "a scheduled failure still catches up")
		require.GreaterOrEqual(t, runs[2]-runs[1], 54*time.Minute, "a scheduled failure waits its interval")
	})
}

func TestMaintenanceJobBehindNeverWaitsLongerThanItsInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var calls atomic.Int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			runMaintenanceJob(ctx, time.Hour, nil, maintenanceJob{
				"test", time.Second, time.Hour, func(context.Context) maintenanceResult { calls.Add(1); return maintenanceResult{more: true} },
			})
		}()
		time.Sleep(10 * time.Second) //nolint:omnaralint // Advance synctest's virtual clock.
		cancel()
		<-done
		require.GreaterOrEqual(t, calls.Load(), int32(10), "behind must never wait longer than the job's interval")
	})
}

func TestMaintenanceJobsDoNotWaitOnEachOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		release := make(chan struct{})
		var fastCalls atomic.Int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			runMaintenanceJobs(ctx, time.Second, nil, []maintenanceJob{
				{"blocked", time.Second, time.Second, func(context.Context) maintenanceResult {
					<-release
					return maintenanceResult{}
				}},
				{"fast", time.Second, time.Second, func(context.Context) maintenanceResult {
					fastCalls.Add(1)
					return maintenanceResult{}
				}},
			})
		}()
		time.Sleep(10 * time.Second) //nolint:omnaralint // Advance synctest's virtual clock.
		require.GreaterOrEqual(t, fastCalls.Load(), int32(9), "a blocked job must not hold up another")
		cancel()
		close(release)
		<-done
	})
}

func TestMaintenanceJobsReturnWithoutRunningWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	runMaintenanceJobs(ctx, time.Millisecond, nil, []maintenanceJob{
		{"never", time.Millisecond, time.Millisecond, func(context.Context) maintenanceResult {
			t.Error("canceled maintenance ran a job")
			return maintenanceResult{}
		}},
	})
}

func TestCompletedMaintenanceOutcome(t *testing.T) {
	failure := errors.New("provider failed")
	tests := []struct {
		name            string
		canceled        bool
		err             error
		wantInterrupted bool
		wantErr         error
	}{
		{name: "success"},
		{name: "live cancellation is a failure", err: context.Canceled, wantErr: context.Canceled},
		{name: "shutdown without operation error", canceled: true, wantInterrupted: true},
		{name: "shutdown cancellation", canceled: true, err: context.Canceled, wantInterrupted: true},
		{
			name:            "wrapped shutdown cancellation",
			canceled:        true,
			err:             fmt.Errorf("query: %w", context.Canceled),
			wantInterrupted: true,
		},
		{name: "shutdown failure", canceled: true, err: failure, wantInterrupted: true, wantErr: failure},
		{
			name:            "shutdown mixed error",
			canceled:        true,
			err:             errors.Join(context.Canceled, failure),
			wantInterrupted: true,
			wantErr:         failure,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.canceled {
				cancel()
			}
			outcome := completedMaintenanceOutcome(ctx, test.err)
			require.Equal(t, test.wantInterrupted, outcome.interrupted, "interrupted")
			if test.wantErr == nil && outcome.err != nil {
				t.Fatalf("err = %v, want nil", outcome.err)
			}
			if test.wantErr != nil && !errors.Is(outcome.err, test.wantErr) {
				t.Fatalf("err = %v, want %v", outcome.err, test.wantErr)
			}
		})
	}
}

func TestSamplingJobsReturnSampleFailureButNotShutdown(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	for name, run := range map[string]func(context.Context, error) maintenanceResult{
		"agent_backlog": func(ctx context.Context, err error) maintenanceResult {
			return recordAgentBacklog(log, func(context.Context) (executionstore.ReadyAgentBacklog, error) {
				return executionstore.ReadyAgentBacklog{}, err
			}, nil)(ctx)
		},
		"event_webhook_backlog": func(ctx context.Context, err error) maintenanceResult {
			return recordEventWebhookBacklog(log, func(context.Context) (executionstore.EventWebhookBacklog, error) {
				return executionstore.EventWebhookBacklog{}, err
			}, nil)(ctx)
		},
		"discord_runtime_demand": func(ctx context.Context, err error) maintenanceResult {
			return recordDiscordRuntimeDemand(log, func(context.Context) (int64, error) { return 0, err }, nil)(ctx)
		},
		"model_cost_backlog": func(ctx context.Context, err error) maintenanceResult {
			return recordModelCostBacklog(log, func(context.Context, int32) (int64, error) { return 0, err }, nil)(ctx)
		},
	} {
		t.Run(name, func(t *testing.T) {
			failure := errors.New("store failed")
			require.NoError(t, run(t.Context(), nil).err, "successful sample returned")
			require.ErrorIs(t, run(t.Context(), failure).err, failure, "failed sample returned")
			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			require.NoError(t, run(canceled, context.Canceled).err, "shutdown returned")
		})
	}
}

func TestBacklogSamplersRecoverAndCancelSample(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	for _, tc := range []struct {
		name   string
		sample func(*testing.T, func(context.Context) int64) (int64, error)
	}{
		{"agent_backlog", func(t *testing.T, count func(context.Context) int64) (int64, error) {
			backlog, err := sampleAgentBacklog(t.Context(), log,
				func(ctx context.Context) (executionstore.ReadyAgentBacklog, error) {
					return executionstore.ReadyAgentBacklog{Ready: count(ctx)}, nil
				})
			return backlog.Ready, err
		}},
		{"event_webhook_backlog", func(t *testing.T, count func(context.Context) int64) (int64, error) {
			backlog, err := sampleEventWebhookBacklog(t.Context(), log,
				func(ctx context.Context) (executionstore.EventWebhookBacklog, error) {
					return executionstore.EventWebhookBacklog{Due: count(ctx)}, nil
				})
			return backlog.Due, err
		}},
		{"discord_runtime_demand", func(t *testing.T, count func(context.Context) int64) (int64, error) {
			return sampleDiscordRuntimeDemand(t.Context(), log, func(ctx context.Context) (int64, error) {
				return count(ctx), nil
			})
		}},
		{"model_cost_backlog", func(t *testing.T, count func(context.Context) int64) (int64, error) {
			return sampleModelCostBacklog(t.Context(), log, func(ctx context.Context, limit int32) (int64, error) {
				require.Equal(t, int32(modelCostBacklogCeiling), limit, "limit")
				return count(ctx), nil
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sampleDone <-chan struct{}
			_, err := tc.sample(t, func(ctx context.Context) int64 {
				sampleDone = ctx.Done()
				_, ok := ctx.Deadline()
				require.True(t, ok, "sample requires a deadline")
				panic("test failure")
			})
			require.ErrorContains(t, err, "test failure", "panic was not returned as a failed sample")
			select {
			case <-sampleDone:
			default:
				t.Fatal("sample context was not canceled after panic")
			}
			got, err := tc.sample(t, func(context.Context) int64 { return 3 })
			require.NoError(t, err, "next sample failed after recovery")
			require.Equal(t, int64(3), got, "next sample failed after recovery")
		})
	}
}
