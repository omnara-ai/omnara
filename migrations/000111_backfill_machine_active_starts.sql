-- +goose NO TRANSACTION
-- +goose Up

-- +goose StatementBegin
DO $$
DECLARE
    last_org_id uuid := '00000000-0000-0000-0000-000000000000';
    last_machine_id uuid := last_org_id;
BEGIN
    LOOP
        WITH batch AS MATERIALIZED (
            SELECT org_id, id
            FROM machines
            WHERE source_kind = 'pool' AND lifecycle_state = 'active' AND deleted_at IS NULL
              AND active_started_at IS NULL
              AND (org_id, id) >= (last_org_id, last_machine_id)
            ORDER BY org_id, id
            LIMIT 2000
            FOR NO KEY UPDATE
        ), stamped AS (
            UPDATE machines m
            SET active_started_at = least(m.lifecycle_changed_at, m.asleep_since)
            FROM batch
            WHERE m.org_id = batch.org_id AND m.id = batch.id
            RETURNING m.org_id, m.id
        )
        SELECT org_id, id INTO last_org_id, last_machine_id
        FROM stamped ORDER BY org_id DESC, id DESC LIMIT 1;

        EXIT WHEN NOT FOUND;
        COMMIT;
    END LOOP;
END;
$$;
-- +goose StatementEnd
