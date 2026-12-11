-- +goose Up

ALTER TABLE agent_mcp_connections VALIDATE CONSTRAINT agent_mcp_connections_deferred_session_check;
