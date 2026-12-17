-- name: GetAgentInputByIdempotency :one
SELECT id, project_id, agent_id, state, input_rank, actor_id, input_kind, integration_target_id, coalesce(idempotency_scope, '') AS idempotency_scope, coalesce(input_idempotency_key, '') AS input_idempotency_key, queued_at, admitted_event_id, admitted_at, canceled_at, delivery_mode, coalesce(control_type, '') AS control_type, target_interaction_id, agent_config_id, resolved_at, metadata, scheduled_for
FROM agent_inputs
WHERE project_id = sqlc.arg(project_id)
  AND agent_id = sqlc.arg(agent_id)
  AND idempotency_scope = sqlc.arg(idempotency_scope)::text
  AND input_idempotency_key = sqlc.arg(input_idempotency_key)::text;

-- name: PreflightAgentContentInput :one
WITH agent_row AS (
    SELECT a.id, a.project_id, a.state
    FROM agents a
    WHERE a.project_id = sqlc.arg(project_id)
      AND a.id = sqlc.arg(id)
),
existing AS (
    SELECT i.id
    FROM agent_row a
    JOIN agent_inputs i
      ON i.project_id = a.project_id
     AND i.agent_id = a.id
     AND i.idempotency_scope = sqlc.arg(idempotency_scope)::text
     AND i.input_idempotency_key = sqlc.arg(idempotency_key)::text
    WHERE sqlc.arg(idempotency_key)::text <> ''
    LIMIT 1
)
SELECT
    a.id,
    a.state,
    e.id AS existing_input_id,
    CASE
        WHEN sqlc.arg(check_pending)::boolean
         AND a.state = 'active'
         AND e.id IS NULL THEN (
            SELECT count(*)::bigint
            FROM (
                SELECT 1
                FROM agent_inputs i
                WHERE i.agent_id = a.id
                  AND i.state = 'received'
                  AND i.input_kind = 'content'
                ORDER BY i.delivery_mode, i.input_rank, i.queued_at, i.id
                LIMIT sqlc.arg(pending_capacity)::bigint
            ) pending
        )
        ELSE 0::bigint
    END AS pending_count
FROM agent_row a
LEFT JOIN existing e ON true;

-- name: GetAgentInput :one
SELECT id, project_id, agent_id, state, input_rank, actor_id, input_kind, integration_target_id, coalesce(idempotency_scope, '') AS idempotency_scope, coalesce(input_idempotency_key, '') AS input_idempotency_key, queued_at, admitted_event_id, admitted_at, canceled_at, delivery_mode, coalesce(control_type, '') AS control_type, target_interaction_id, agent_config_id, resolved_at, metadata, scheduled_for
FROM agent_inputs
WHERE project_id = sqlc.arg(project_id)
  AND agent_id = sqlc.arg(agent_id)
  AND id = sqlc.arg(id);
