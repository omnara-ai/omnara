-- +goose Up

ALTER TABLE default_model_provider_provisioning_jobs ADD COLUMN installed_provider_id uuid;
