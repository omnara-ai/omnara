-- +goose Up

ALTER TABLE pending_model_costs
    DROP COLUMN day,
    ALTER COLUMN hour SET NOT NULL,
    ALTER COLUMN configured_model_revision_id SET NOT NULL;

ALTER TABLE pending_model_costs DROP CONSTRAINT pending_model_costs_hour_and_revision;
