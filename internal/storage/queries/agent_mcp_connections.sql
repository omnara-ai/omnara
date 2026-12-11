-- name: GetOrCreateMCPConnection :one
INSERT INTO agent_mcp_connections(
  agent_id, server_key, endpoint_url,
  config_hash, state, created_at, updated_at
)
SELECT agent.id,
       sqlc.arg(server_key), sqlc.arg(endpoint_url),
       sqlc.arg(config_hash), 'initializing', statement_timestamp(), statement_timestamp()
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = sqlc.arg(agent_id)
ON CONFLICT (agent_id, server_key) DO UPDATE
SET endpoint_url = EXCLUDED.endpoint_url,
    config_hash = EXCLUDED.config_hash,
    state = CASE
      WHEN agent_mcp_connections.config_hash = EXCLUDED.config_hash THEN agent_mcp_connections.state
      ELSE 'initializing'
    END,
    protocol_version = CASE
      WHEN agent_mcp_connections.config_hash = EXCLUDED.config_hash THEN agent_mcp_connections.protocol_version
      ELSE ''
    END,
    mcp_session_id = CASE
      WHEN agent_mcp_connections.config_hash = EXCLUDED.config_hash THEN agent_mcp_connections.mcp_session_id
      ELSE ''
    END,
    server_capabilities = CASE
      WHEN agent_mcp_connections.config_hash = EXCLUDED.config_hash THEN agent_mcp_connections.server_capabilities
      ELSE '{}'::jsonb
    END,
    server_info = CASE
      WHEN agent_mcp_connections.config_hash = EXCLUDED.config_hash THEN agent_mcp_connections.server_info
      ELSE '{}'::jsonb
    END,
    tools_snapshot = CASE
      WHEN agent_mcp_connections.config_hash = EXCLUDED.config_hash THEN agent_mcp_connections.tools_snapshot
      ELSE '[]'::jsonb
    END,
    initialize_error = CASE
      WHEN agent_mcp_connections.config_hash = EXCLUDED.config_hash THEN agent_mcp_connections.initialize_error
      ELSE NULL
    END,
    generation = CASE
      WHEN agent_mcp_connections.config_hash = EXCLUDED.config_hash THEN agent_mcp_connections.generation
      ELSE agent_mcp_connections.generation + 1
    END,
    catalog_id = CASE
      WHEN agent_mcp_connections.config_hash = EXCLUDED.config_hash THEN agent_mcp_connections.catalog_id
      ELSE NULL
    END,
    session_deferred = (agent_mcp_connections.config_hash = EXCLUDED.config_hash
      AND agent_mcp_connections.session_deferred),
    session_open_owner_token = CASE
      WHEN agent_mcp_connections.config_hash = EXCLUDED.config_hash THEN agent_mcp_connections.session_open_owner_token
      ELSE NULL
    END,
    session_open_lease_expires_at = CASE
      WHEN agent_mcp_connections.config_hash = EXCLUDED.config_hash THEN agent_mcp_connections.session_open_lease_expires_at
      ELSE NULL
    END,
    updated_at = statement_timestamp()
RETURNING id, agent_id, server_key, endpoint_url, config_hash, state,
          protocol_version, mcp_session_id, server_capabilities, server_info,
          tools_snapshot, initialize_error, generation, request_sequence,
          created_at, updated_at, catalog_id,
          session_deferred, session_open_owner_token, session_open_lease_expires_at;

-- name: GetMCPConnection :one
SELECT connection.id, connection.agent_id, connection.server_key,
       connection.endpoint_url, connection.config_hash, connection.state,
       connection.protocol_version, connection.mcp_session_id,
       connection.server_capabilities, connection.server_info,
       connection.tools_snapshot, connection.initialize_error,
       connection.generation, connection.request_sequence,
       connection.created_at, connection.updated_at, connection.catalog_id,
       connection.session_deferred, connection.session_open_owner_token,
       connection.session_open_lease_expires_at
FROM agent_mcp_connections connection
JOIN agents agent ON agent.id = connection.agent_id
WHERE agent.project_id = sqlc.arg(project_id)
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.server_key = sqlc.arg(server_key);

-- name: ListAgentMCPConnections :many
SELECT connection.id, connection.agent_id, connection.server_key,
       connection.endpoint_url, connection.config_hash, connection.state,
       connection.protocol_version, connection.mcp_session_id,
       connection.server_capabilities, connection.server_info,
       connection.tools_snapshot, connection.initialize_error,
       connection.generation, connection.request_sequence,
       connection.created_at, connection.updated_at, connection.catalog_id,
       connection.session_deferred, connection.session_open_owner_token,
       connection.session_open_lease_expires_at
FROM agent_mcp_connections connection
JOIN agents agent ON agent.id = connection.agent_id
WHERE agent.project_id = sqlc.arg(project_id)
  AND connection.agent_id = sqlc.arg(agent_id)
ORDER BY connection.server_key;

-- name: GetMCPConnectionByID :one
SELECT connection.id, connection.agent_id, connection.server_key,
       connection.endpoint_url, connection.config_hash, connection.state,
       connection.protocol_version, connection.mcp_session_id,
       connection.server_capabilities, connection.server_info,
       connection.tools_snapshot, connection.initialize_error,
       connection.generation, connection.request_sequence,
       connection.created_at, connection.updated_at, connection.catalog_id,
       connection.session_deferred, connection.session_open_owner_token,
       connection.session_open_lease_expires_at
FROM agent_mcp_connections connection
JOIN agents agent ON agent.id = connection.agent_id
WHERE agent.project_id = sqlc.arg(project_id)
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id);

-- name: MarkMCPConnectionReady :one
UPDATE agent_mcp_connections connection
SET state = 'ready',
    protocol_version = sqlc.arg(protocol_version),
    mcp_session_id = sqlc.arg(mcp_session_id),
    server_capabilities = '{}'::jsonb,
    server_info = '{}'::jsonb,
    tools_snapshot = '[]'::jsonb,
    catalog_id = sqlc.arg(catalog_id)::uuid,
    session_deferred = sqlc.arg(session_deferred)::boolean,
    session_open_owner_token = NULL,
    session_open_lease_expires_at = NULL,
    initialize_error = NULL,
    updated_at = transaction_timestamp()
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = connection.agent_id
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id)
  AND connection.state = 'initializing'
  AND connection.generation = sqlc.arg(generation_observed)
RETURNING connection.id, connection.agent_id, connection.server_key,
          connection.endpoint_url, connection.config_hash, connection.state,
          connection.protocol_version, connection.mcp_session_id,
          connection.server_capabilities, connection.server_info,
          connection.tools_snapshot, connection.initialize_error,
          connection.generation, connection.request_sequence,
          connection.created_at, connection.updated_at, connection.catalog_id,
          connection.session_deferred, connection.session_open_owner_token,
          connection.session_open_lease_expires_at;

-- name: BeginMCPConnectionInitialization :one
UPDATE agent_mcp_connections connection
SET state = 'initializing',
    protocol_version = CASE WHEN connection.state IN ('failed', 'expired') THEN '' ELSE connection.protocol_version END,
    mcp_session_id = CASE WHEN connection.state IN ('failed', 'expired') THEN '' ELSE connection.mcp_session_id END,
    session_deferred = false,
    session_open_owner_token = NULL,
    session_open_lease_expires_at = NULL,
    initialize_error = NULL,
    updated_at = transaction_timestamp()
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = connection.agent_id
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id)
  AND (connection.state IN ('initializing', 'failed', 'expired')
       OR (connection.state = 'ready' AND EXISTS (
           SELECT 1 FROM mcp_server_catalogs catalog
           WHERE catalog.id = connection.catalog_id AND catalog.refresh_error <> ''
       )))
RETURNING connection.id, connection.agent_id, connection.server_key,
          connection.endpoint_url, connection.config_hash, connection.state,
          connection.protocol_version, connection.mcp_session_id,
          connection.server_capabilities, connection.server_info,
          connection.tools_snapshot, connection.initialize_error,
          connection.generation, connection.request_sequence,
          connection.created_at, connection.updated_at, connection.catalog_id,
          connection.session_deferred, connection.session_open_owner_token,
          connection.session_open_lease_expires_at;

-- name: MarkMCPConnectionFailed :one
UPDATE agent_mcp_connections connection
SET state = 'failed',
    protocol_version = '',
    mcp_session_id = '',
    server_capabilities = '{}'::jsonb,
    server_info = '{}'::jsonb,
    tools_snapshot = '[]'::jsonb,
    catalog_id = NULL,
    session_deferred = false,
    session_open_owner_token = NULL,
    session_open_lease_expires_at = NULL,
    initialize_error = NULLIF(sqlc.arg(initialize_error)::text, ''),
    updated_at = transaction_timestamp()
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = connection.agent_id
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id)
  AND (connection.state = 'initializing'
       OR (connection.state = 'ready' AND NOT sqlc.arg(initializing_only)::boolean))
  AND connection.generation = sqlc.arg(generation_observed)
RETURNING connection.id, connection.agent_id, connection.server_key,
          connection.endpoint_url, connection.config_hash, connection.state,
          connection.protocol_version, connection.mcp_session_id,
          connection.server_capabilities, connection.server_info,
          connection.tools_snapshot, connection.initialize_error,
          connection.generation, connection.request_sequence,
          connection.created_at, connection.updated_at, connection.catalog_id,
          connection.session_deferred, connection.session_open_owner_token,
          connection.session_open_lease_expires_at;

-- name: ExpireRemovedMCPConnections :exec
UPDATE agent_mcp_connections connection
SET state = 'expired',
    protocol_version = '',
    mcp_session_id = '',
    server_capabilities = '{}'::jsonb,
    server_info = '{}'::jsonb,
    tools_snapshot = '[]'::jsonb,
    catalog_id = NULL,
    session_deferred = false,
    session_open_owner_token = NULL,
    session_open_lease_expires_at = NULL,
    generation = connection.generation + 1,
    updated_at = transaction_timestamp()
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = connection.agent_id
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.server_key <> ALL(sqlc.arg(server_keys)::text[])
  AND connection.state <> 'expired';

-- name: MarkMCPConnectionExpired :one
UPDATE agent_mcp_connections connection
SET state = 'expired',
    protocol_version = '',
    mcp_session_id = '',
    server_capabilities = '{}'::jsonb,
    server_info = '{}'::jsonb,
    tools_snapshot = '[]'::jsonb,
    catalog_id = NULL,
    session_deferred = false,
    session_open_owner_token = NULL,
    session_open_lease_expires_at = NULL,
    generation = generation + 1,
    updated_at = transaction_timestamp()
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = connection.agent_id
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id)
  AND connection.generation = sqlc.arg(generation_observed)
RETURNING connection.id, connection.agent_id, connection.server_key,
          connection.endpoint_url, connection.config_hash, connection.state,
          connection.protocol_version, connection.mcp_session_id,
          connection.server_capabilities, connection.server_info,
          connection.tools_snapshot, connection.initialize_error,
          connection.generation, connection.request_sequence,
          connection.created_at, connection.updated_at, connection.catalog_id,
          connection.session_deferred, connection.session_open_owner_token,
          connection.session_open_lease_expires_at;

-- name: NextMCPRequestSequence :one
UPDATE agent_mcp_connections connection
SET request_sequence = request_sequence + 1
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = connection.agent_id
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id)
RETURNING (connection.request_sequence - 1)::bigint AS request_sequence;

-- name: SetMCPConnectionCatalog :one
-- A session-based catalog leaves the connection's session as it is, opened or still
-- deferred: the row may have changed since the caller read it. A stateless catalog ends it.
UPDATE agent_mcp_connections connection
SET protocol_version = CASE
      WHEN sqlc.arg(catalog_protocol_version)::text >= '2026-07-28' THEN sqlc.arg(catalog_protocol_version)::text
      ELSE connection.protocol_version
    END,
    mcp_session_id = CASE
      WHEN sqlc.arg(catalog_protocol_version)::text >= '2026-07-28' THEN ''
      ELSE connection.mcp_session_id
    END,
    session_deferred = connection.session_deferred AND sqlc.arg(catalog_protocol_version)::text < '2026-07-28',
    session_open_owner_token = CASE
      WHEN sqlc.arg(catalog_protocol_version)::text >= '2026-07-28' THEN NULL
      ELSE connection.session_open_owner_token
    END,
    session_open_lease_expires_at = CASE
      WHEN sqlc.arg(catalog_protocol_version)::text >= '2026-07-28' THEN NULL
      ELSE connection.session_open_lease_expires_at
    END,
    catalog_id = sqlc.arg(catalog_id)::uuid,
    updated_at = transaction_timestamp()
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = connection.agent_id
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id)
  AND connection.state = 'ready'
  AND connection.generation = sqlc.arg(generation_observed)
  AND (connection.protocol_version < '2026-07-28' OR sqlc.arg(catalog_protocol_version)::text >= '2026-07-28')
RETURNING connection.id, connection.agent_id, connection.server_key,
          connection.endpoint_url, connection.config_hash, connection.state,
          connection.protocol_version, connection.mcp_session_id,
          connection.server_capabilities, connection.server_info,
          connection.tools_snapshot, connection.initialize_error,
          connection.generation, connection.request_sequence,
          connection.created_at, connection.updated_at, connection.catalog_id,
          connection.session_deferred, connection.session_open_owner_token,
          connection.session_open_lease_expires_at;

-- name: AcquireMCPConnectionSessionOpenLease :one
-- Only one caller at a time opens a deferred session. A lease left behind by a caller that
-- stopped is taken over once it expires.
UPDATE agent_mcp_connections connection
SET session_open_owner_token = sqlc.arg(owner_token)::uuid,
    session_open_lease_expires_at = statement_timestamp() + sqlc.arg(ttl_milliseconds)::bigint * interval '1 millisecond'
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = connection.agent_id
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id)
  AND connection.state = 'ready'
  AND connection.generation = sqlc.arg(generation_observed)
  AND connection.session_deferred
  AND (connection.session_open_lease_expires_at IS NULL
       OR connection.session_open_lease_expires_at <= statement_timestamp())
RETURNING connection.id, connection.agent_id, connection.server_key,
          connection.endpoint_url, connection.config_hash, connection.state,
          connection.protocol_version, connection.mcp_session_id,
          connection.server_capabilities, connection.server_info,
          connection.tools_snapshot, connection.initialize_error,
          connection.generation, connection.request_sequence,
          connection.created_at, connection.updated_at, connection.catalog_id,
          connection.session_deferred, connection.session_open_owner_token,
          connection.session_open_lease_expires_at;

-- name: EstablishMCPConnectionSession :one
UPDATE agent_mcp_connections connection
SET protocol_version = sqlc.arg(protocol_version),
    mcp_session_id = sqlc.arg(mcp_session_id),
    session_deferred = false,
    session_open_owner_token = NULL,
    session_open_lease_expires_at = NULL,
    updated_at = transaction_timestamp()
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = connection.agent_id
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id)
  AND connection.state = 'ready'
  AND connection.generation = sqlc.arg(generation_observed)
  AND connection.session_deferred
  AND connection.session_open_owner_token = sqlc.arg(owner_token)::uuid
RETURNING connection.id, connection.agent_id, connection.server_key,
          connection.endpoint_url, connection.config_hash, connection.state,
          connection.protocol_version, connection.mcp_session_id,
          connection.server_capabilities, connection.server_info,
          connection.tools_snapshot, connection.initialize_error,
          connection.generation, connection.request_sequence,
          connection.created_at, connection.updated_at, connection.catalog_id,
          connection.session_deferred, connection.session_open_owner_token,
          connection.session_open_lease_expires_at;

-- name: ReleaseMCPConnectionSessionOpenLease :exec
UPDATE agent_mcp_connections connection
SET session_open_owner_token = NULL,
    session_open_lease_expires_at = NULL
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = connection.agent_id
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id)
  AND connection.session_open_owner_token = sqlc.arg(owner_token)::uuid;
