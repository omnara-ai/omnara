-- +goose Up

ALTER TABLE pending_model_costs
    ADD CONSTRAINT pending_model_costs_hour_and_revision
        CHECK (hour IS NOT NULL AND configured_model_revision_id IS NOT NULL) NOT VALID,
    ADD CONSTRAINT pending_model_costs_hour_check
        CHECK (hour = date_trunc('hour', hour, 'UTC')) NOT VALID;
