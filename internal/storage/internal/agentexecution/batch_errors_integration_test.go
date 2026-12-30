//go:build integration

package agentexecution_test

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestBatchPreprocessingErrorNamesFailingStatement(t *testing.T) {
	t.Parallel()
	f := migratedExecutionFixture(t)
	for name, failing := range map[string]struct {
		sql string
		arg any
	}{
		"prepare": {"-- name: MissingTable :exec\nSELECT * FROM missing_table WHERE id=$1::bigint", int64(1)},
		"encode":  {"-- name: BadArgument :exec\nSELECT $1::bigint", struct{ Text string }{"customer_content"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			tx, err := storeutil.WrapPool(f.pool).BeginTx(ctx, pgx.TxOptions{})
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(ctx) }()
			batch := &pgx.Batch{}
			batch.Queue("-- name: FirstStatement :exec\nSELECT 1")
			batch.Queue(failing.sql, failing.arg)
			results := tx.SendBatch(ctx, batch)
			_, execErr := results.Exec()
			for _, err := range []error{execErr, results.Close()} {
				var queryErr *storeerr.QueryError
				require.ErrorAs(t, err, &queryErr)
				require.Equal(t, map[string]string{"prepare": "MissingTable", "encode": "BadArgument"}[name], queryErr.Query)
				require.NotContains(t, err.Error(), "customer_content")
			}
		})
	}
}
