-- +goose Up

ALTER TABLE mcp_server_catalogs
    ADD COLUMN refresh_retryable boolean NOT NULL DEFAULT false;
