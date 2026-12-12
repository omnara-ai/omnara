-- +goose Up

SELECT set_config('lock_timeout', '1s', true)
WHERE current_setting('lock_timeout') = '0' OR current_setting('lock_timeout')::interval > interval '1 second';

ALTER TABLE pending_model_costs VALIDATE CONSTRAINT pending_model_costs_hour_and_revision;

ALTER TABLE pending_model_costs
    DROP COLUMN day,
    ALTER COLUMN hour SET NOT NULL,
    ALTER COLUMN configured_model_revision_id SET NOT NULL;

ALTER TABLE pending_model_costs DROP CONSTRAINT pending_model_costs_hour_and_revision;
