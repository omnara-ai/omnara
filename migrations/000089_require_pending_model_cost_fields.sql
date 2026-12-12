-- +goose Up

SELECT set_config('lock_timeout', '1s', true)
WHERE current_setting('lock_timeout') = '0' OR current_setting('lock_timeout')::interval > interval '1 second';

ALTER TABLE pending_model_costs
    ADD CONSTRAINT pending_model_costs_hour_and_revision
        CHECK (hour IS NOT NULL AND configured_model_revision_id IS NOT NULL) NOT VALID;
