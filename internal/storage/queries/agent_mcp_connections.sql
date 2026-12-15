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
    initialize_retryable = CASE
      WHEN agent_mcp_connections.config_hash = EXCLUDED.config_hash THEN agent_mcp_connections.initialize_retryable
      ELSE false
    END,
    generation = CASE
      WHEN agent_mcp_connections.config_hash = EXCLUDED.config_hash THEN agent_mcp_connections.generation
      ELSE agent_mcp_connections.generation + 1
    END,
    catalog_id = CASE
      WHEN agent_mcp_connections.config_hash = EXCLUDED.config_hash THEN agent_mcp_connections.catalog_id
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
          created_at, updated_at, catalog_id, session_open_lease_expires_at, initialize_retryable;

-- name: GetMCPConnection :one
SELECT connection.id, connection.agent_id, connection.server_key,
       connection.endpoint_url, connection.config_hash, connection.state,
       connection.protocol_version, connection.mcp_session_id,
       connection.server_capabilities, connection.server_info,
       connection.tools_snapshot, connection.initialize_error,
       connection.generation, connection.request_sequence,
       connection.created_at, connection.updated_at, connection.catalog_id,
       connection.session_open_lease_expires_at, connection.initialize_retryable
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
       connection.session_open_lease_expires_at, connection.initialize_retryable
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
       connection.session_open_lease_expires_at, connection.initialize_retryable
FROM agent_mcp_connections connection
JOIN agents agent ON agent.id = connection.agent_id
WHERE agent.project_id = sqlc.arg(project_id)
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id);

-- name: MarkMCPConnectionReady :one
UPDATE agent_mcp_connections connection
SET state = CASE WHEN sqlc.arg(defer_session)::boolean THEN 'initializing' ELSE 'ready' END,
    generation = connection.generation + CASE WHEN sqlc.arg(defer_session)::boolean THEN 1 ELSE 0 END,
    session_open_lease_expires_at = NULL,
    protocol_version = sqlc.arg(protocol_version),
    mcp_session_id = sqlc.arg(mcp_session_id),
    server_capabilities = '{}'::jsonb,
    server_info = '{}'::jsonb,
    tools_snapshot = '[]'::jsonb,
    catalog_id = sqlc.arg(catalog_id)::uuid,
    initialize_error = NULL,
    initialize_retryable = false,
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
          connection.session_open_lease_expires_at, connection.initialize_retryable;

-- name: BeginMCPConnectionInitialization :one
UPDATE agent_mcp_connections connection
SET state = 'initializing',
    generation = connection.generation + CASE WHEN connection.session_open_lease_expires_at IS NULL THEN 0 ELSE 1 END,
    session_open_lease_expires_at = NULL,
    protocol_version = CASE WHEN connection.state IN ('failed', 'expired') THEN '' ELSE connection.protocol_version END,
    mcp_session_id = CASE WHEN connection.state IN ('failed', 'expired') THEN '' ELSE connection.mcp_session_id END,
    initialize_error = NULL,
    initialize_retryable = false,
    updated_at = transaction_timestamp()
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = connection.agent_id
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id)
  AND (connection.session_open_lease_expires_at IS NULL
       OR connection.session_open_lease_expires_at <= statement_timestamp())
  AND (connection.state IN ('failed', 'expired')
       OR (connection.state = 'initializing' AND (connection.catalog_id IS NULL OR connection.protocol_version <> ''))
       OR (connection.state IN ('initializing', 'ready') AND EXISTS (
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
          connection.session_open_lease_expires_at, connection.initialize_retryable;

-- name: MarkMCPConnectionFailed :one
UPDATE agent_mcp_connections connection
SET state = 'failed',
    protocol_version = '',
    mcp_session_id = '',
    server_capabilities = '{}'::jsonb,
    server_info = '{}'::jsonb,
    tools_snapshot = '[]'::jsonb,
    catalog_id = NULL,
    session_open_lease_expires_at = NULL,
    initialize_error = NULLIF(sqlc.arg(initialize_error)::text, ''),
    initialize_retryable = sqlc.arg(initialize_retryable),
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
          connection.session_open_lease_expires_at, connection.initialize_retryable;

-- name: ExpireRemovedMCPConnections :exec
UPDATE agent_mcp_connections connection
SET state = 'expired',
    protocol_version = '',
    mcp_session_id = '',
    server_capabilities = '{}'::jsonb,
    server_info = '{}'::jsonb,
    tools_snapshot = '[]'::jsonb,
    catalog_id = NULL,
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
    session_open_lease_expires_at = NULL,
    generation = generation + 1,
    updated_at = transaction_timestamp()
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = connection.agent_id
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id)
  AND (connection.session_open_lease_expires_at IS NULL
       OR connection.session_open_lease_expires_at <= statement_timestamp())
  AND connection.generation = sqlc.arg(generation_observed)
RETURNING connection.id, connection.agent_id, connection.server_key,
          connection.endpoint_url, connection.config_hash, connection.state,
          connection.protocol_version, connection.mcp_session_id,
          connection.server_capabilities, connection.server_info,
          connection.tools_snapshot, connection.initialize_error,
          connection.generation, connection.request_sequence,
          connection.created_at, connection.updated_at, connection.catalog_id,
          connection.session_open_lease_expires_at, connection.initialize_retryable;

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
UPDATE agent_mcp_connections connection
SET protocol_version = sqlc.arg(protocol_version),
    mcp_session_id = sqlc.arg(mcp_session_id),
    catalog_id = sqlc.arg(catalog_id)::uuid,
    updated_at = transaction_timestamp()
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = connection.agent_id
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id)
  AND connection.state = 'ready'
  AND connection.generation = sqlc.arg(generation_observed)
RETURNING connection.id, connection.agent_id, connection.server_key,
          connection.endpoint_url, connection.config_hash, connection.state,
          connection.protocol_version, connection.mcp_session_id,
          connection.server_capabilities, connection.server_info,
          connection.tools_snapshot, connection.initialize_error,
          connection.generation, connection.request_sequence,
          connection.created_at, connection.updated_at, connection.catalog_id,
          connection.session_open_lease_expires_at, connection.initialize_retryable;

-- name: ClaimDeferredMCPSession :one
UPDATE agent_mcp_connections connection
SET generation = generation + 1,
    session_open_lease_expires_at = statement_timestamp() + sqlc.arg(ttl_ms)::bigint * interval '1 millisecond'
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = connection.agent_id
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id)
  AND connection.state = 'initializing'
  AND connection.catalog_id IS NOT NULL AND connection.protocol_version = ''
  AND connection.generation = sqlc.arg(generation_observed)
  AND (connection.session_open_lease_expires_at IS NULL
       OR connection.session_open_lease_expires_at <= statement_timestamp())
RETURNING connection.generation;

-- name: ReleaseDeferredMCPSession :exec
UPDATE agent_mcp_connections connection
SET session_open_lease_expires_at = NULL
FROM agents agent
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = connection.agent_id
  AND connection.agent_id = sqlc.arg(agent_id)
  AND connection.id = sqlc.arg(id)
  AND connection.state = 'initializing'
  AND connection.generation = sqlc.arg(generation_observed);
