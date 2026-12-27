-- name: QueueExecutionOutput :batchone
INSERT INTO model_outputs(id,agent_id,model_call_context_id,served_provider_model_slug,stop_reason,provider_replay,created_at)
VALUES(sqlc.arg(id),sqlc.arg(agent_id),sqlc.arg(context_id),sqlc.arg(served_model),sqlc.arg(stop_reason),sqlc.narg(replay)::jsonb,statement_timestamp())
RETURNING id,created_at;

-- name: QueueExecutionEvent :batchone
WITH payload AS MATERIALIZED (
 SELECT agent_payload_created_at(sqlc.arg(project_id),sqlc.arg(agent_id),CASE WHEN sqlc.narg(result_id)::uuid IS NOT NULL THEN 'tool_call_result' ELSE sqlc.arg(kind) END,
 coalesce(sqlc.narg(input_id)::uuid,sqlc.narg(output_id)::uuid,sqlc.narg(checkpoint_id)::uuid,sqlc.narg(result_id)::uuid),true) AS created_at
), allocated AS (
 UPDATE agents SET next_event_sequence=next_event_sequence+1 WHERE id=sqlc.arg(agent_id)
 RETURNING next_event_sequence-1 AS sequence
)
INSERT INTO agent_events(id,agent_id,turn_id,sequence,event_kind,agent_input_id,model_output_id,
 context_checkpoint_id,tool_call_result_id,is_opening_event,created_at,idempotency_key)
SELECT sqlc.arg(id),sqlc.arg(agent_id),sqlc.narg(turn_id),sequence,sqlc.arg(kind),sqlc.narg(input_id),
 sqlc.narg(output_id),sqlc.narg(checkpoint_id),sqlc.narg(result_id),sqlc.arg(opening),payload.created_at,
 sqlc.narg(idempotency_key) FROM allocated CROSS JOIN payload
RETURNING id,sequence,created_at;

-- name: QueueExecutionContent :batchone
WITH payload AS MATERIALIZED (
 SELECT agent_payload_created_at(sqlc.arg(project_id),sqlc.arg(agent_id),sqlc.arg(owner_kind),
 coalesce(sqlc.narg(input_id)::uuid,sqlc.narg(output_id)::uuid,sqlc.narg(result_id)::uuid),false) AS created_at
), inserted AS (
INSERT INTO content_blocks(agent_id,owner_kind,owner_agent_input_id,owner_model_output_id,owner_tool_call_result_id,
 ordinal,block_kind,text_content,structured_data,artifact_id,tool_call_id,exclude_from_model_context,metadata,created_at)
SELECT sqlc.arg(agent_id),sqlc.arg(owner_kind),sqlc.narg(input_id),sqlc.narg(output_id),sqlc.narg(result_id),
 p.ordinal,p.kind,p.text,p.data::jsonb,p.artifact_id,p.tool_id,p.exclude,p.metadata,payload.created_at
FROM payload CROSS JOIN jsonb_to_recordset(sqlc.arg(parts)::jsonb) AS p(ordinal integer,kind text,text text,data text,
 artifact_id uuid,tool_id uuid,exclude boolean,metadata jsonb) RETURNING 1
) SELECT count(*)::bigint FROM inserted;

-- name: QueueExecutionRelease :batchone
DELETE FROM agent_runtime_locks WHERE agent_id=sqlc.arg(agent_id) AND id=sqlc.arg(id) RETURNING id;
