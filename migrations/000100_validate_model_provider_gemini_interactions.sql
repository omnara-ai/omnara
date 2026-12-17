-- +goose Up

ALTER TABLE model_provider_configs
    VALIDATE CONSTRAINT model_provider_configs_api_format_check;
