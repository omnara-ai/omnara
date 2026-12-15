-- +goose Up

ALTER TABLE agent_mcp_connections
    ADD COLUMN session_open_lease_expires_at timestamptz,
    ADD COLUMN initialize_retryable boolean NOT NULL DEFAULT false;

ALTER TABLE mcp_server_catalogs
    ADD COLUMN refresh_retryable boolean NOT NULL DEFAULT false;
