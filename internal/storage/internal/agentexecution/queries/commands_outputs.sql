-- name: CreateExecutionOutput :one
INSERT INTO model_outputs(agent_id,model_call_context_id,served_provider_model_slug,stop_reason,provider_replay,created_at)
VALUES(sqlc.arg(agent_id),sqlc.arg(context_id),sqlc.arg(served_model),sqlc.arg(stop_reason),sqlc.narg(replay)::jsonb,statement_timestamp())
RETURNING id,created_at;

-- name: FindExecutionOutput :one
SELECT o.id,o.served_provider_model_slug,o.stop_reason,o.provider_replay,e.id AS event_id,e.turn_id,e.sequence,e.created_at
FROM model_outputs o JOIN agent_events e ON e.agent_id=o.agent_id AND e.model_output_id=o.id
WHERE o.agent_id=sqlc.arg(agent_id) AND o.model_call_context_id=sqlc.arg(context_id);

-- name: CreateExecutionToolProposal :batchone
INSERT INTO tool_calls(id,project_id,agent_id,model_output_id,provider_call_id,name,input,type,timeout_seconds,state,created_at)
SELECT sqlc.arg(id),sqlc.arg(project_id),sqlc.arg(agent_id),o.id,sqlc.arg(provider_call_id),sqlc.arg(name),sqlc.arg(input)::jsonb,
 sqlc.arg(type),sqlc.narg(timeout_seconds)::integer,'awaiting_authorization',o.created_at FROM model_outputs o
 WHERE o.agent_id=sqlc.arg(agent_id) AND o.id=sqlc.arg(output_id)
RETURNING id,input,created_at;

-- name: ReadExecutionProposals :many
SELECT id,provider_call_id,name,input,type,timeout_seconds FROM tool_calls
WHERE agent_id=sqlc.arg(agent_id) AND model_output_id=sqlc.arg(output_id)::uuid ORDER BY provider_call_id;

-- name: PrepareCheckpointPublication :one
-- Reads a compaction attempt and, while it is still started, everything its
-- checkpoint publication validates: the covered prefix, the source range's
-- event count and open tool authorities, and the opening captured at the
-- current event watermark.
WITH source AS MATERIALIZED (
 SELECT c.id,c.agent_id,c.turn_id,c.operation_kind,c.attempt_number,c.input_event_sequence,c.source_event_sequence_end,
  c.state,c.recovery_kind,c.retry_at,c.opening_input_ids,c.opening_event_sequence,c.runtime_lock_id,
  c.agent_config_id,c.configured_model_revision_id,c.api_format,c.api_variant,c.provider_request_id,c.provider_response_id,
  c.error_kind,c.error_code,c.error_message,c.error_details,c.input_tokens_total,c.uncached_input_tokens,
  c.cache_read_input_tokens,c.cache_write_input_tokens,c.output_tokens_total,c.reasoning_output_tokens,
  coalesce(c.provider_reported_cost_usd::text,'')::text AS provider_reported_cost_usd,c.provider_metadata,
  coalesce(c.input_fingerprint,'')::text AS input_fingerprint,c.created_at,c.org_id
 FROM model_call_contexts c WHERE c.agent_id=sqlc.arg(agent_id) AND c.id=sqlc.arg(id)
), covered AS MATERIALIZED (
 SELECT s.source_event_sequence_end AS source_end,coalesce((SELECT p.summarized_through_event_sequence
  FROM context_checkpoints p WHERE p.agent_id=sqlc.arg(agent_id) AND p.summarized_through_event_sequence<=s.input_event_sequence
  ORDER BY p.summarized_through_event_sequence DESC LIMIT 1),0)::bigint AS sequence
 FROM source s WHERE s.state='started' AND s.operation_kind='compaction' AND s.source_event_sequence_end IS NOT NULL
), validation AS MATERIALIZED (
 SELECT (SELECT count(*) FROM agent_events e WHERE e.agent_id=sqlc.arg(agent_id)
  AND e.sequence BETWEEN v.sequence+1 AND v.source_end)::bigint AS events,
  EXISTS(SELECT 1 FROM agent_events e JOIN tool_calls c ON c.agent_id=e.agent_id AND c.model_output_id=e.model_output_id
  LEFT JOIN tool_call_results r ON r.agent_id=c.agent_id AND r.tool_call_id=c.id
  LEFT JOIN agent_events re ON re.agent_id=r.agent_id AND re.tool_call_result_id=r.id
  WHERE e.agent_id=sqlc.arg(agent_id) AND e.event_kind='model_output' AND e.sequence BETWEEN v.sequence+1 AND v.source_end
  AND (re.id IS NULL OR re.sequence>v.source_end)) AS open_authorities
 FROM covered v WHERE v.source_end>v.sequence
), boundary AS MATERIALIZED (
 SELECT (a.next_event_sequence-1)::bigint AS watermark,(a.state='active')::boolean AS active,
  greatest(coalesce((SELECT o.sequence FROM agent_events o WHERE o.agent_id=a.id AND o.event_kind='model_output'
  AND o.sequence<=a.next_event_sequence-1 ORDER BY o.sequence DESC LIMIT 1),0),sqlc.arg(stop_sequence)::bigint)::bigint AS answered
 FROM agents a JOIN validation v ON true WHERE a.id=sqlc.arg(agent_id)
), content_openings AS NOT MATERIALIZED (
 SELECT i.id,e.turn_id,e.sequence FROM agent_events e
 CROSS JOIN LATERAL (
  SELECT id FROM agent_inputs i
  WHERE i.project_id=sqlc.arg(project_id) AND i.agent_id=e.agent_id AND i.id=e.agent_input_id
   AND i.input_kind='content' AND i.state='resolved' AND i.admitted_event_id=e.id
  LIMIT 1
 ) i
 WHERE e.agent_id=sqlc.arg(agent_id) AND e.is_opening_event AND e.sequence<=(SELECT watermark FROM boundary)
), unanswered AS MATERIALIZED (
 SELECT id,sequence FROM content_openings
 WHERE sequence>(SELECT answered FROM boundary)
), opening AS (
 SELECT u.id,u.sequence FROM unanswered u
 UNION ALL
 SELECT o.id,o.sequence FROM boundary b
 JOIN source s ON true
 JOIN content_openings o ON o.turn_id=s.turn_id
 WHERE NOT EXISTS(SELECT 1 FROM unanswered)
)
SELECT s.id,s.agent_id,s.turn_id,s.operation_kind,s.attempt_number,s.input_event_sequence,s.source_event_sequence_end,
 s.state,s.recovery_kind,s.retry_at,s.opening_input_ids,s.opening_event_sequence,s.runtime_lock_id,
 s.agent_config_id,s.configured_model_revision_id,s.api_format,s.api_variant,s.provider_request_id,s.provider_response_id,
 s.error_kind,s.error_code,s.error_message,s.error_details,s.input_tokens_total,s.uncached_input_tokens,
 s.cache_read_input_tokens,s.cache_write_input_tokens,s.output_tokens_total,s.reasoning_output_tokens,
 s.provider_reported_cost_usd,s.provider_metadata,r.provider_model_slug,r.pricing,s.input_fingerprint,s.created_at,
 coalesce(v.sequence,0)::bigint AS covered,coalesce(val.events,0)::bigint AS events,
 coalesce(val.open_authorities,false)::boolean AS open_authorities,
 coalesce(b.active,false)::boolean AS active,
 coalesce(o.ids,'{}'::uuid[])::uuid[] AS opening_ids,coalesce(o.first_sequence,0)::bigint AS opening_sequence
FROM source s JOIN configured_model_revisions r ON r.org_id=s.org_id AND r.id=s.configured_model_revision_id
LEFT JOIN covered v ON true LEFT JOIN validation val ON true LEFT JOIN boundary b ON true
LEFT JOIN LATERAL (
 SELECT array_agg(opening.id ORDER BY opening.sequence) AS ids,min(opening.sequence) AS first_sequence FROM opening
) o ON true;

-- name: CreateExecutionCheckpoint :batchone
INSERT INTO context_checkpoints(id,agent_id,summarized_through_event_sequence,producer_model_call_context_id,summary,
 opening_input_ids,opening_event_sequence,created_at)
VALUES(sqlc.arg(id),sqlc.arg(agent_id),sqlc.arg(source_end),sqlc.arg(context_id),sqlc.arg(summary),
 sqlc.arg(opening_ids)::uuid[],sqlc.narg(opening_sequence),statement_timestamp())
RETURNING id,created_at;

-- name: FindExecutionCheckpoint :one
SELECT c.id,c.summary,c.summarized_through_event_sequence,e.id AS event_id,e.turn_id,e.sequence,e.created_at
FROM context_checkpoints c JOIN agent_events e ON e.agent_id=c.agent_id AND e.context_checkpoint_id=c.id
WHERE c.agent_id=sqlc.arg(agent_id) AND c.producer_model_call_context_id=sqlc.arg(context_id);
