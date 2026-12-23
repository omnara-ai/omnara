-- +goose Up

-- internal/modelprotocol defines the supported API formats and variants.
ALTER TABLE model_provider_configs
    DROP CONSTRAINT IF EXISTS model_provider_configs_api_format_check,
    DROP CONSTRAINT IF EXISTS model_provider_configs_api_variant_check;
