-- name: PublishExecution :batchone
WITH scope AS MATERIALIZED (
 SELECT a.id AS agent_id,sqlc.narg(logical_ready_at)::timestamptz AS logical_ready_at
 FROM agents a WHERE a.id=sqlc.arg(agent_id) AND (sqlc.arg(insert_head)::boolean OR
 EXISTS(SELECT 1 FROM agent_execution_state h WHERE h.agent_id=a.id))
), updated AS (
INSERT INTO agent_execution_state AS h(agent_id,current_turn_id,stop_sequence,max_normal_input_sequence,max_context_input_sequence,normal_context_id,compaction_context_id,pending_tool_output_id,pending_output_limit_id,pending_config_input_id,pending_checkpoint_id,incomplete_tools,logical_ready_at)
SELECT scope.agent_id,sqlc.narg(current_turn_id),sqlc.arg(stop_sequence),sqlc.arg(max_normal_input_sequence),sqlc.arg(max_context_input_sequence),sqlc.narg(normal_context_id),sqlc.narg(compaction_context_id),sqlc.narg(pending_tool_output_id),sqlc.narg(pending_output_limit_id),sqlc.narg(pending_config_input_id),sqlc.narg(pending_checkpoint_id),sqlc.arg(incomplete_tools),scope.logical_ready_at FROM scope
ON CONFLICT(agent_id) DO UPDATE SET
current_turn_id=excluded.current_turn_id,
stop_sequence=excluded.stop_sequence,
max_normal_input_sequence=excluded.max_normal_input_sequence,
max_context_input_sequence=excluded.max_context_input_sequence,
normal_context_id=excluded.normal_context_id,
compaction_context_id=excluded.compaction_context_id,
pending_tool_output_id=excluded.pending_tool_output_id,
pending_output_limit_id=excluded.pending_output_limit_id,
pending_config_input_id=excluded.pending_config_input_id,
pending_checkpoint_id=excluded.pending_checkpoint_id,
incomplete_tools=excluded.incomplete_tools,
logical_ready_at=excluded.logical_ready_at
WHERE (h.current_turn_id,h.stop_sequence,h.max_normal_input_sequence,h.max_context_input_sequence,h.normal_context_id,h.compaction_context_id,h.pending_tool_output_id,h.pending_output_limit_id,h.pending_config_input_id,h.pending_checkpoint_id,h.incomplete_tools,h.logical_ready_at) IS DISTINCT FROM
(excluded.current_turn_id,excluded.stop_sequence,excluded.max_normal_input_sequence,excluded.max_context_input_sequence,excluded.normal_context_id,excluded.compaction_context_id,excluded.pending_tool_output_id,excluded.pending_output_limit_id,excluded.pending_config_input_id,excluded.pending_checkpoint_id,excluded.incomplete_tools,excluded.logical_ready_at)
RETURNING h.agent_id), desired AS MATERIALIZED (
 SELECT a.id,h.logical_ready_at AS ready_at FROM scope h JOIN agents a ON a.id=h.agent_id
 WHERE a.id=sqlc.arg(agent_id) AND a.state='active' AND h.logical_ready_at IS NOT NULL
 AND NOT EXISTS(SELECT 1 FROM agent_runtime_locks r WHERE r.agent_id=a.id)
), removed AS (
 DELETE FROM agent_wakeups WHERE agent_id=sqlc.arg(agent_id) AND NOT EXISTS(SELECT 1 FROM desired)
), published AS (
INSERT INTO agent_wakeups(agent_id,ready_at,updated_at)
SELECT id,ready_at,statement_timestamp() FROM desired
ON CONFLICT(agent_id) DO UPDATE SET ready_at=CASE
 WHEN agent_wakeups.ready_at<=statement_timestamp() AND excluded.ready_at<=statement_timestamp()
 THEN least(agent_wakeups.ready_at,excluded.ready_at) ELSE excluded.ready_at END,
 updated_at=statement_timestamp()
WHERE agent_wakeups.ready_at IS DISTINCT FROM CASE
 WHEN agent_wakeups.ready_at<=statement_timestamp() AND excluded.ready_at<=statement_timestamp()
 THEN least(agent_wakeups.ready_at,excluded.ready_at) ELSE excluded.ready_at END
RETURNING agent_id
) SELECT scope.agent_id FROM scope;

-- name: DeferExecutionClaim :execrows
UPDATE agent_wakeups
SET ready_at=statement_timestamp()+(sqlc.arg(delay_seconds)::bigint*interval '1 second'),
    updated_at=statement_timestamp()
WHERE agent_id=sqlc.arg(agent_id) AND ready_at<=statement_timestamp();

-- name: EnqueueMatchingEventWebhooks :batchone
WITH deliveries AS MATERIALIZED (
    SELECT position, (item->>'agent_id')::uuid AS agent_id, item->>'event_type' AS event_type,
           (item->>'event_sequence')::bigint AS event_sequence, (item->>'tool_call_id')::uuid AS tool_call_id,
           item->>'tool_state' AS tool_state, item->'interaction_update' AS interaction_update
    FROM jsonb_array_elements(sqlc.arg(deliveries)::jsonb) WITH ORDINALITY AS delivery(item, position)
), recipients AS MATERIALIZED (
    -- A commit may publish several event types for one agent. Fetch its
    -- routing information once and keep the project lookup agent-scoped.
    SELECT agent.id, agent.org_id, agent.project_id, agent.agent_profile_id
    FROM (SELECT DISTINCT agent_id FROM deliveries) recipient
    CROSS JOIN LATERAL (
        SELECT a.id, a.org_id, a.project_id, a.agent_profile_id
        FROM agents a WHERE a.id = recipient.agent_id
        LIMIT 1
    ) agent
), matched AS MATERIALIZED (
    SELECT agent.id AS agent_id, webhook.id, webhook.org_id, d.event_type
    FROM (SELECT DISTINCT agent_id, event_type FROM deliveries) d
    JOIN recipients agent ON agent.id = d.agent_id
    CROSS JOIN LATERAL (
        SELECT DISTINCT ON (w.url, w.signing_secret_id) w.id, w.org_id, w.project_id
        FROM event_webhooks w
        WHERE w.project_id = agent.project_id AND w.org_id = agent.org_id
          AND w.deleted_at IS NULL
          AND d.event_type = ANY(w.event_types)
          AND (
              (w.agent_profile_id IS NULL AND w.agent_id IS NULL) OR
              w.agent_profile_id = agent.agent_profile_id OR
              (w.agent_profile_id IS NULL AND w.agent_id = agent.id)
          )
        ORDER BY w.url, w.signing_secret_id, w.id
    ) webhook
    JOIN projects project ON project.id = webhook.project_id
    JOIN orgs org ON org.id = project.org_id
    WHERE project.deleted_at IS NULL
      AND org.deleted_at IS NULL
), inserted AS (
    INSERT INTO event_webhook_deliveries
        (org_id, webhook_id, agent_id, event_sequence, tool_call_id, tool_state, interaction_update)
    SELECT m.org_id, m.id, d.agent_id, d.event_sequence, d.tool_call_id, d.tool_state, d.interaction_update
    FROM deliveries d
    JOIN matched m ON m.agent_id = d.agent_id AND m.event_type = d.event_type
    ORDER BY d.position, m.id
    RETURNING 1
)
SELECT count(*) FROM inserted;

-- name: EnqueueOtelExportDeliveries :batchexec
-- The unit already owns the finished turn IDs. Resolve eligible destinations
-- once per agent. The delivery FK enforces (agent_id, turn_id) on insertion.
WITH destinations AS MATERIALIZED (
  SELECT exporter.org_id, exporter.id, agent.id AS agent_id, exporter.sample_percent
  FROM agents agent
  JOIN otel_exporters exporter ON exporter.org_id = agent.org_id
    AND exporter.project_id = agent.project_id
  JOIN projects project ON project.id = exporter.project_id
  JOIN orgs org ON org.id = exporter.org_id
  WHERE agent.id = sqlc.arg(agent_id)
    AND exporter.deleted_at IS NULL
    AND project.deleted_at IS NULL
    AND org.deleted_at IS NULL
)
INSERT INTO otel_export_deliveries (org_id, exporter_id, agent_id, turn_id)
SELECT d.org_id, d.id, d.agent_id, turn.id
FROM destinations d
CROSS JOIN unnest(sqlc.arg(turn_ids)::uuid[]) AS turn(id)
WHERE otel_trace_sampled(turn.id, d.sample_percent)
ON CONFLICT (exporter_id, turn_id) DO NOTHING;
