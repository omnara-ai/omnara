-- name: EnqueueMatchingEventWebhooks :exec
WITH deliveries AS MATERIALIZED (
    SELECT position, (item->>'agent_id')::uuid AS agent_id, item->>'event_type' AS event_type,
           (item->>'event_sequence')::bigint AS event_sequence, (item->>'tool_call_id')::uuid AS tool_call_id,
           item->>'tool_state' AS tool_state, item->'interaction_update' AS interaction_update
    FROM jsonb_array_elements(sqlc.arg(deliveries)::jsonb) WITH ORDINALITY AS delivery(item, position)
), matched AS (
    SELECT DISTINCT ON (agent.id, webhook.url, webhook.signing_secret_id, event_type)
        agent.id AS agent_id, webhook.id, webhook.org_id, event_type
    -- PostgreSQL estimates 100 rows for jsonb_array_elements even for
    -- a single delivery. Keep each unique recipient lookup on the ID
    -- index instead of scanning every agent for every execution commit.
    FROM (SELECT DISTINCT agent_id FROM deliveries) recipient
    CROSS JOIN LATERAL (
        SELECT a.id, a.org_id, a.project_id, a.agent_profile_id
        FROM agents a
        WHERE a.id = recipient.agent_id
        LIMIT 1
    ) agent
    JOIN projects project ON project.id = agent.project_id
    JOIN orgs org ON org.id = project.org_id
    JOIN event_webhooks webhook ON webhook.org_id = agent.org_id AND webhook.project_id = agent.project_id AND (
        (webhook.agent_profile_id IS NULL AND webhook.agent_id IS NULL) OR
        webhook.agent_profile_id = agent.agent_profile_id OR
        (webhook.agent_profile_id IS NULL AND webhook.agent_id = agent.id)
    )
    CROSS JOIN LATERAL unnest(webhook.event_types) AS types(event_type)
    WHERE webhook.deleted_at IS NULL
      AND project.deleted_at IS NULL
      AND org.deleted_at IS NULL
    ORDER BY agent.id, webhook.url, webhook.signing_secret_id, event_type, webhook.id
)
INSERT INTO event_webhook_deliveries
    (org_id, webhook_id, agent_id, event_sequence, tool_call_id, tool_state, interaction_update)
SELECT m.org_id, m.id, d.agent_id, d.event_sequence, d.tool_call_id, d.tool_state, d.interaction_update
FROM deliveries d
JOIN matched m ON m.agent_id = d.agent_id AND m.event_type = d.event_type
ORDER BY d.position, m.id;

-- name: GetEventWebhookEndpoint :one
SELECT webhook.org_id, webhook.project_id, webhook.url, webhook.signing_secret_id,
       agent.agent_profile_id, agent.parent_agent_id, agent.root_agent_id
FROM event_webhooks webhook
JOIN orgs org ON org.id = webhook.org_id AND org.deleted_at IS NULL
JOIN agents agent ON agent.project_id = webhook.project_id AND agent.id = sqlc.arg(agent_id)
JOIN projects project ON project.id = agent.project_id AND project.deleted_at IS NULL
WHERE webhook.org_id = sqlc.arg(org_id)
  AND webhook.id = sqlc.arg(webhook_id)
  AND webhook.deleted_at IS NULL;

-- name: InsertEventWebhook :one
INSERT INTO event_webhooks (org_id, project_id, agent_profile_id, agent_id, url, event_types, signing_secret_id)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id, org_id, project_id, agent_profile_id, agent_id, url, event_types, signing_secret_id,
          created_at, updated_at, deleted_at;

-- name: GetEventWebhook :one
SELECT webhook.id, webhook.org_id, webhook.project_id, webhook.agent_profile_id, webhook.agent_id,
       webhook.url, webhook.event_types, webhook.signing_secret_id, webhook.created_at, webhook.updated_at,
       webhook.deleted_at, coalesce(profile.name, agent.name, '')::text AS scope_name
FROM event_webhooks webhook
LEFT JOIN agent_profiles profile ON profile.project_id = webhook.project_id AND profile.id = webhook.agent_profile_id AND profile.deleted_at IS NULL
LEFT JOIN agents agent ON agent.project_id = webhook.project_id AND agent.id = webhook.agent_id
JOIN orgs org ON org.id = webhook.org_id AND org.deleted_at IS NULL
JOIN projects project ON project.id = webhook.project_id AND project.deleted_at IS NULL
WHERE webhook.project_id = $1 AND webhook.id = $2 AND webhook.deleted_at IS NULL;

-- name: ListEventWebhooks :many
SELECT webhook.id, webhook.org_id, webhook.project_id, webhook.agent_profile_id, webhook.agent_id,
       webhook.url, webhook.event_types, webhook.signing_secret_id, webhook.created_at, webhook.updated_at,
       webhook.deleted_at, coalesce(profile.name, agent.name, '')::text AS scope_name
FROM event_webhooks webhook
LEFT JOIN agent_profiles profile ON profile.project_id = webhook.project_id AND profile.id = webhook.agent_profile_id AND profile.deleted_at IS NULL
LEFT JOIN agents agent ON agent.project_id = webhook.project_id AND agent.id = webhook.agent_id
WHERE webhook.project_id = sqlc.arg(project_id)
  AND (NOT sqlc.arg(filter_scope)::boolean OR (
    webhook.agent_profile_id IS NOT DISTINCT FROM sqlc.narg(agent_profile_id)::uuid
    AND webhook.agent_id IS NOT DISTINCT FROM sqlc.narg(agent_id)::uuid
  ))
  AND webhook.deleted_at IS NULL
  AND (webhook.created_at, webhook.id) > (
    coalesce(sqlc.narg(cursor_created_at)::timestamptz, '-infinity'::timestamptz),
    coalesce(sqlc.narg(cursor_id)::uuid, '00000000-0000-0000-0000-000000000000'::uuid)
  )
ORDER BY webhook.created_at, webhook.id
LIMIT sqlc.arg(row_limit);

-- name: CountProjectEventWebhooks :one
SELECT count(*) FROM event_webhooks
WHERE project_id = $1 AND deleted_at IS NULL;

-- name: UpdateEventWebhook :one
UPDATE event_webhooks SET url = $3, event_types = $4, signing_secret_id = $5,
    agent_profile_id = $6, agent_id = $7, updated_at = statement_timestamp()
WHERE project_id = $1 AND id = $2 AND deleted_at IS NULL
RETURNING id, org_id, project_id, agent_profile_id, agent_id, url, event_types, signing_secret_id,
          created_at, updated_at, deleted_at;

-- name: DeleteEventWebhook :execrows
UPDATE event_webhooks SET deleted_at = statement_timestamp(), updated_at = statement_timestamp()
WHERE project_id = $1 AND id = $2 AND deleted_at IS NULL;

-- name: DeleteEventWebhooksForAgentProfile :exec
UPDATE event_webhooks SET deleted_at = statement_timestamp(), updated_at = statement_timestamp()
WHERE project_id = $1 AND agent_profile_id = $2 AND deleted_at IS NULL;

-- name: ClaimEventWebhookDelivery :one
WITH saturated_orgs AS MATERIALIZED (
    SELECT org_id
    FROM event_webhook_deliveries
    WHERE claim_expires_at > statement_timestamp()
    GROUP BY org_id
    HAVING count(*) >= sqlc.arg(per_org_limit)::bigint
), candidate AS (
    SELECT delivery.id
    FROM event_webhook_deliveries delivery
    WHERE delivery.next_attempt_at <= statement_timestamp()
      AND delivery.created_at > statement_timestamp()
          - sqlc.arg(delivery_window_seconds)::double precision * interval '1 second'
      AND (delivery.claim_expires_at IS NULL OR delivery.claim_expires_at <= statement_timestamp())
      AND delivery.org_id NOT IN (SELECT org_id FROM saturated_orgs)
    ORDER BY delivery.next_attempt_at, delivery.id
    LIMIT 1
    FOR UPDATE OF delivery SKIP LOCKED
)
UPDATE event_webhook_deliveries delivery
SET attempt_count = attempt_count + 1,
    claim_token = uuidv7(),
    claim_expires_at = statement_timestamp() + interval '30 seconds'
FROM candidate
WHERE delivery.id = candidate.id
RETURNING delivery.id, delivery.webhook_id, delivery.agent_id, delivery.org_id, delivery.event_sequence, delivery.tool_call_id,
    delivery.tool_state, delivery.interaction_update, delivery.attempt_count, delivery.claim_token, delivery.created_at,
    delivery.next_attempt_at;

-- name: CompleteEventWebhookDelivery :exec
DELETE FROM event_webhook_deliveries WHERE id = $1 AND claim_token = $2;

-- name: RetryEventWebhookDelivery :one
UPDATE event_webhook_deliveries
SET next_attempt_at = statement_timestamp() + sqlc.arg(delay_seconds)::double precision * interval '1 second',
    claim_token = NULL, claim_expires_at = NULL
WHERE id = sqlc.arg(id) AND claim_token = sqlc.arg(claim_token)
RETURNING next_attempt_at, next_attempt_at >= created_at
    + sqlc.arg(delivery_window_seconds)::double precision * interval '1 second' AS gave_up;

-- name: DeleteExpiredEventWebhookDeliveries :execrows
WITH candidates AS (
    SELECT id FROM event_webhook_deliveries
    WHERE created_at <= statement_timestamp()
        - sqlc.arg(delivery_window_seconds)::double precision * interval '1 second'
      AND (claim_expires_at IS NULL OR claim_expires_at <= statement_timestamp())
    ORDER BY created_at, id
    LIMIT sqlc.arg(limit_count)
    FOR UPDATE SKIP LOCKED
)
DELETE FROM event_webhook_deliveries delivery
USING candidates
WHERE delivery.id = candidates.id;

-- name: SampleEventWebhookBacklog :one
WITH queue AS (
    SELECT created_at, next_attempt_at,
        CASE
            WHEN claim_expires_at > statement_timestamp() THEN 'in_flight'
            WHEN created_at <= statement_timestamp()
                - sqlc.arg(delivery_window_seconds)::double precision * interval '1 second' THEN 'expired'
            WHEN next_attempt_at <= statement_timestamp() THEN 'due'
            ELSE 'delayed'
        END AS state
    FROM event_webhook_deliveries
)
SELECT count(*) FILTER (WHERE state = 'due') AS due_count,
       count(*) FILTER (WHERE state = 'delayed') AS delayed_count,
       count(*) FILTER (WHERE state = 'in_flight') AS in_flight_count,
       count(*) FILTER (WHERE state = 'expired') AS expired_count,
       coalesce(max(extract(epoch FROM statement_timestamp() - created_at))
           FILTER (WHERE state = 'due'), 0)::double precision AS oldest_due_age_seconds,
       coalesce(max(extract(epoch FROM statement_timestamp() - next_attempt_at))
           FILTER (WHERE state = 'due'), 0)::double precision AS oldest_due_lag_seconds
FROM queue;
