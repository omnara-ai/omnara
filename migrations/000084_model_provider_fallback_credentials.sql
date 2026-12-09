-- +goose Up

ALTER TABLE model_provider_configs
    ADD COLUMN fallback_credential_secret_ids uuid[] NOT NULL DEFAULT '{}'::uuid[];
