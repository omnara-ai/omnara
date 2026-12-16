-- +goose Up

ALTER TABLE model_provider_configs
    DROP CONSTRAINT model_provider_configs_api_format_check,
    ADD CONSTRAINT model_provider_configs_api_format_check
        CHECK (api_format IN ('openai-responses', 'openai-chat-completions', 'anthropic-messages', 'gemini-generate-content'))
        NOT VALID;

ALTER TABLE model_provider_configs
    VALIDATE CONSTRAINT model_provider_configs_api_format_check;
