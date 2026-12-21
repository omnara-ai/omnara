-- +goose Up

ALTER TABLE model_provider_configs
    ADD COLUMN fallback_credential_secret_ids uuid[] NOT NULL DEFAULT '{}'::uuid[],
    ADD CONSTRAINT model_provider_configs_fallback_credentials_check
        CHECK (NOT (credential_secret_id = ANY (fallback_credential_secret_ids)));
