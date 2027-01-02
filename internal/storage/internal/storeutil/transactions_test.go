package storeutil_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	log "github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/require"
)

func TestRetryTransactionRetriesPostgresTransactionConflicts(t *testing.T) {
	for _, code := range []string{"40P01", "40001"} {
		t.Run(code, func(t *testing.T) {
			attempts := 0
			result, err := storeutil.RetryTransaction(context.Background(), "test", func() (string, error) {
				attempts++
				if attempts < 3 {
					return "uncommitted", fmt.Errorf("attempt failed: %w", &pgconn.PgError{Code: code})
				}
				return "committed", nil
			})
			require.NoError(t, err, "RetryTransaction() error")
			require.Equal(t, "committed", result, "result")
			require.Equal(t, 3, attempts, "attempts")
		})
	}
}

func TestRetryTransactionStopsOnNonRetryableError(t *testing.T) {
	for _, wantErr := range []error{
		errors.New("invalid input"), &pgconn.PgError{Code: "23505"}, &pgconn.PgError{Code: "08006"},
	} {
		attempts := 0
		_, err := storeutil.RetryTransaction(context.Background(), "test", func() (struct{}, error) {
			attempts++
			return struct{}{}, wantErr
		})
		require.ErrorIs(t, err, wantErr, "error")
		require.Equal(t, 1, attempts, "attempts")
	}
}

func TestRetryTransactionExhaustionDiscardsUncommittedResult(t *testing.T) {
	wantErr := &pgconn.PgError{Code: "40001"}
	attempts := 0
	result, err := storeutil.RetryTransaction(context.Background(), "test", func() (string, error) {
		attempts++
		return "uncommitted", wantErr
	})
	if !errors.Is(err, wantErr) || attempts != 3 || result != "" {
		t.Fatalf("result=%q error=%v attempts=%d", result, err, attempts)
	}
}

func TestRetryTransactionHonorsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempts := 0
	_, err := storeutil.RetryTransaction(ctx, "test", func() (struct{}, error) {
		attempts++
		cancel()
		return struct{}{}, &pgconn.PgError{Code: "40P01"}
	})
	require.ErrorIs(t, err, context.Canceled, "error")
	require.Equal(t, 1, attempts, "attempts")
}

func TestRetryTransactionDoesNotLogSuccessOnPanic(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	ctx := log.WithLogger(context.Background(), slog.New(slog.NewJSONHandler(&output, nil)))
	attempts := 0
	func() {
		defer func() {
			if got := recover(); got != "test panic" {
				t.Fatalf("panic = %v, want original panic", got)
			}
		}()
		_, _ = storeutil.RetryTransaction(ctx, "test", func() (struct{}, error) {
			attempts++
			if attempts == 1 {
				return struct{}{}, &pgconn.PgError{Code: "40P01"}
			}
			panic("test panic")
		})
	}()
	var summary struct {
		Attempts int    `json:"db.transaction.attempts"`
		Outcome  string `json:"db.transaction.outcome"`
	}
	require.NoError(t, json.Unmarshal(output.Bytes(), &summary), "decode retry summary")
	require.Equal(t, 2, summary.Attempts, "panic retry summary = %+v, want two attempts and error", summary)
	require.Equal(t, "error", summary.Outcome, "panic retry summary = %+v, want two attempts and error", summary)
}

func TestRetryTransactionLogsOneBoundedSummary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		codes        []string
		cancelOnLast bool
		outcome      string
	}{
		{"ordinary success", []string{""}, false, ""},
		{"ordinary error", []string{"23505"}, false, ""},
		{"recovery", []string{"40P01", "40001", ""}, false, "success"},
		{"exhaustion", []string{"40P01", "40P01", "40P01"}, false, "exhausted"},
		{"terminal error", []string{"40001", "23505"}, false, "error"},
		{"canceled backoff", []string{"40P01"}, true, "canceled"},
		{"success then canceled", []string{"40P01", ""}, true, "success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var output bytes.Buffer
			ctx, cancel := context.WithCancel(log.WithLogger(context.Background(),
				slog.New(slog.NewJSONHandler(&output, nil))))
			defer cancel()
			parent := log.NewEvent(ctx, "parent")
			ctx = log.WithEvent(ctx, parent)
			attempts := 0
			_, _ = storeutil.RetryTransaction(ctx, "begin_machine_wake", func() (struct{}, error) {
				code := tc.codes[attempts]
				attempts++
				if tc.cancelOnLast && attempts == len(tc.codes) {
					cancel()
				}
				if code == "" {
					return struct{}{}, nil
				}
				return struct{}{}, &pgconn.PgError{Code: code, Message: "private database error detail"}
			})
			require.Equal(t, len(tc.codes), attempts, "attempts")
			if tc.outcome == "" {
				require.Equal(t, 0, output.Len(), "transaction without conflicts logged %s", output.String())
				return
			}
			require.Equal(t, 1, strings.Count(output.String(), "\n"), "want one summary without raw database error")
			require.NotContains(t, output.String(), "private database", "want one summary without raw database error")
			var summary struct {
				Operation string `json:"db.transaction.operation"`
				Attempts  int    `json:"db.transaction.attempts"`
				Outcome   string `json:"db.transaction.outcome"`
				Parent    string `json:"parent.event.name"`
				Conflicts []struct {
					Attempt  int    `json:"attempt"`
					SQLState string `json:"sqlstate"`
				} `json:"db.transaction.conflicts"`
			}
			require.NoError(t, json.Unmarshal(output.Bytes(), &summary), "decode retry summary")
			if summary.Operation != "begin_machine_wake" || summary.Attempts != attempts ||
				summary.Outcome != tc.outcome || summary.Parent != "parent" {
				t.Fatalf("unexpected retry summary: %+v", summary)
			}
			wantConflicts := 0
			for i, code := range tc.codes {
				if code != "40P01" && code != "40001" {
					continue
				}
				if wantConflicts >= len(summary.Conflicts) {
					t.Fatalf("missing conflict at attempt %d: %+v", i+1, summary)
				}
				conflict := summary.Conflicts[wantConflicts]
				require.Equal(t, i+1, conflict.Attempt, "unexpected conflict at attempt %+v", conflict)
				require.Equal(t, code, conflict.SQLState, "unexpected conflict at attempt %+v", conflict)
				wantConflicts++
			}
			require.Equal(t, wantConflicts, len(summary.Conflicts), "conflicts")
		})
	}
}

func TestUnknownCommitIsNotRetriedOnReceiptConflict(t *testing.T) {
	for _, cause := range []error{
		&pgconn.PgError{Code: "40001"}, &pgconn.PgError{Code: "40P01"}, storeutil.ErrRetryTransaction,
	} {
		require.Empty(t, storeutil.RetryableTransactionSQLState(errors.Join(storeerr.ErrCommitOutcomeUnknown, cause)))
	}
}
