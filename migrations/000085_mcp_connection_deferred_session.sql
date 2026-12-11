-- +goose Up

-- A session-based connection can become ready from the shared catalog before its MCP
-- session is opened. session_deferred says the session still has to be opened on first use;
-- an empty mcp_session_id cannot say so, because a server may open a session without
-- assigning it an id. The lease lets one caller at a time open the session. The check is
-- added NOT VALID so this transaction never scans agent_mcp_connections while holding its
-- lock. The next migration validates it.
ALTER TABLE agent_mcp_connections
    ADD COLUMN session_deferred boolean NOT NULL DEFAULT false,
    ADD COLUMN session_open_owner_token uuid,
    ADD COLUMN session_open_lease_expires_at timestamptz,
    ADD CONSTRAINT agent_mcp_connections_deferred_session_check CHECK (
        (session_open_owner_token IS NULL) = (session_open_lease_expires_at IS NULL)
        AND (session_deferred OR session_open_owner_token IS NULL)
        AND (NOT session_deferred OR (
            state = 'ready'
            AND mcp_session_id = ''
            AND protocol_version <> ''
            AND protocol_version < '2026-07-28'
        ))
    ) NOT VALID;
