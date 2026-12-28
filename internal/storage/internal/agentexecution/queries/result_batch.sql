-- name: QueueExecutionOutput :batchone
INSERT INTO model_outputs(id,agent_id,model_call_context_id,served_provider_model_slug,stop_reason,provider_replay,created_at)
VALUES(sqlc.arg(id),sqlc.arg(agent_id),sqlc.arg(context_id),sqlc.arg(served_model),sqlc.arg(stop_reason),sqlc.narg(replay)::jsonb,statement_timestamp())
RETURNING id,created_at;

-- name: QueueExecutionEvent :batchone
-- A result and its content share one immutable payload timestamp. Insert the
-- blocks from the scoped event, after any referenced tool proposals exist.
WITH allocated AS (
  UPDATE agents SET next_event_sequence = next_event_sequence + 1
  WHERE project_id = sqlc.arg(project_id) AND agents.id = sqlc.arg(agent_id)
  RETURNING agents.id, next_event_sequence - 1 AS sequence,
            sqlc.narg(output_id)::uuid AS output_id, sqlc.narg(result_id)::uuid AS result_id
), appended AS (
  INSERT INTO agent_events(id, agent_id, turn_id, sequence, event_kind,
                           model_output_id, tool_call_result_id, created_at, idempotency_key)
  SELECT sqlc.arg(id), a.id, sqlc.arg(turn_id), a.sequence, sqlc.arg(kind),
         a.output_id, a.result_id,
         CASE WHEN a.output_id IS NOT NULL THEN
           (SELECT o.created_at FROM model_outputs o
            WHERE o.agent_id = a.id AND o.id = a.output_id)
         ELSE
           (SELECT r.completed_at FROM tool_call_results r
            WHERE r.agent_id = a.id AND r.id = a.result_id)
         END, sqlc.narg(idempotency_key)
  FROM allocated a
  RETURNING id, agent_id, sequence, created_at, model_output_id, tool_call_result_id
), blocks AS (
  INSERT INTO content_blocks(agent_id, owner_kind, owner_model_output_id, owner_tool_call_result_id,
                             ordinal, block_kind, text_content, structured_data, artifact_id,
                             tool_call_id, exclude_from_model_context, metadata, created_at)
  SELECT e.agent_id, CASE WHEN e.model_output_id IS NOT NULL THEN 'model_output' ELSE 'tool_call_result' END,
         e.model_output_id, e.tool_call_result_id, p.ordinal, p.kind, p.text, p.data::jsonb,
         p.artifact_id, p.tool_id, p.exclude, p.metadata, e.created_at
  FROM appended e CROSS JOIN jsonb_to_recordset(sqlc.arg(parts)::jsonb) AS p(
    ordinal integer, kind text, text text, data text, artifact_id uuid, tool_id uuid, exclude boolean, metadata jsonb
  )
  RETURNING 1
)
SELECT e.id, e.sequence, e.created_at, (SELECT count(*) FROM blocks)::bigint AS block_count
FROM appended e;

-- name: QueueExecutionRelease :batchone
DELETE FROM agent_runtime_locks WHERE agent_id=sqlc.arg(agent_id) AND id=sqlc.arg(id) RETURNING id;
