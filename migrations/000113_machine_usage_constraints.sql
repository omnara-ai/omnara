-- +goose Up

ALTER TABLE machines ADD CONSTRAINT machines_active_period_check CHECK (CASE
    WHEN source_kind <> 'pool' OR lifecycle_state IN ('provisioning', 'provision_failed')
        THEN active_started_at IS NULL AND active_ended_at IS NULL
    WHEN lifecycle_state = 'active' THEN active_started_at IS NOT NULL AND active_ended_at IS NULL
    ELSE (active_started_at IS NULL AND active_ended_at IS NULL)
        OR coalesce(active_ended_at >= active_started_at, false)
END) NOT VALID;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION machines_stamp_active_period() RETURNS trigger AS $$
BEGIN
    IF NEW.lifecycle_state = 'active' THEN
        NEW.active_started_at := NEW.lifecycle_changed_at;
    ELSE
        NEW.active_ended_at := greatest(NEW.lifecycle_changed_at, NEW.active_started_at);
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE OR REPLACE TRIGGER machines_stamp_active_period
    BEFORE UPDATE OF lifecycle_state ON machines
    FOR EACH ROW
    WHEN (NEW.source_kind = 'pool' AND (OLD.lifecycle_state = 'active') <> (NEW.lifecycle_state = 'active'))
    EXECUTE FUNCTION machines_stamp_active_period();

ALTER TABLE machine_usage_periods ADD CONSTRAINT machine_usage_periods_machine_fkey
    FOREIGN KEY (org_id, machine_id) REFERENCES machines(org_id, id) NOT VALID;
