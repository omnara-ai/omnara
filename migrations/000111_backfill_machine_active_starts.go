package migrations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

func newMachineActiveStartsMigration() *goose.Migration {
	return goose.NewGoMigration(111, &goose.GoFunc{RunDB: upMachineActiveStarts}, nil)
}

func upMachineActiveStarts(ctx context.Context, db *sql.DB) error {
	const targets = `WITH batch AS MATERIALIZED (
		SELECT org_id, id FROM machines
		WHERE source_kind = 'pool' AND lifecycle_state = 'active' AND deleted_at IS NULL
		  AND active_started_at IS NULL AND (org_id, id) >= ($1::uuid, $2::uuid)
		ORDER BY org_id, id`
	const stamp = `
	), stamped AS (
		UPDATE machines m SET active_started_at = least(m.lifecycle_changed_at, m.asleep_since)
		FROM batch WHERE m.org_id = batch.org_id AND m.id = batch.id
		RETURNING m.org_id, m.id
	)
	SELECT org_id, id FROM stamped ORDER BY org_id DESC, id DESC LIMIT 1`
	const stampBatch = targets + " LIMIT 2000 FOR NO KEY UPDATE SKIP LOCKED" + stamp
	const stampOne = targets + " LIMIT 1 FOR NO KEY UPDATE" + stamp

	var orgID, machineID uuid.UUID
	for {
		err := db.QueryRowContext(ctx, stampBatch, orgID, machineID).Scan(&orgID, &machineID)
		if errors.Is(err, sql.ErrNoRows) {
			err = db.QueryRowContext(ctx, stampOne, uuid.Nil, uuid.Nil).Scan(&orgID, &machineID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
		}
		if err != nil {
			return fmt.Errorf("backfill machine active starts: %w", err)
		}
	}
}
