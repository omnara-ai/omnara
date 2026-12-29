-- +goose Up

ALTER TABLE machines ADD CONSTRAINT machines_active_period_check CHECK (CASE
    WHEN source_kind <> 'pool' OR lifecycle_state IN ('provisioning', 'provision_failed')
        THEN active_started_at IS NULL AND active_ended_at IS NULL
    WHEN lifecycle_state = 'active' THEN active_started_at IS NOT NULL AND active_ended_at IS NULL
    ELSE (active_started_at IS NULL AND active_ended_at IS NULL)
        OR coalesce(active_ended_at >= active_started_at, false)
END) NOT VALID;

ALTER TABLE machine_usage_periods ADD CONSTRAINT machine_usage_periods_machine_fkey
    FOREIGN KEY (org_id, machine_id) REFERENCES machines(org_id, id) NOT VALID;
