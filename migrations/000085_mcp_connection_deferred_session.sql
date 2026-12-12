-- +goose Up

-- The connection generation identifies the worker opening a deferred session.
-- If that worker stops, another can claim a new generation after this deadline.
ALTER TABLE agent_mcp_connections ADD COLUMN session_open_lease_expires_at timestamptz;
