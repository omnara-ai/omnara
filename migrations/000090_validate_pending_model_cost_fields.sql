-- +goose Up

ALTER TABLE pending_model_costs VALIDATE CONSTRAINT pending_model_costs_hour_and_revision;
