-- name: ListAgentTurnsForRead :many
WITH RECURSIVE page AS (
    SELECT sqlc.arg(before_turn_sequence)::bigint AS turn_sequence, 0 AS ordinal,
           NULL::uuid AS id, NULL::uuid AS latest_event_id, NULL::uuid AS latest_semantic_event_id,
           0::bigint AS event_count, 0::bigint AS total_bytes, '{}'::bigint[] AS sequences
    WHERE EXISTS (
        SELECT 1 FROM agents a WHERE a.id = sqlc.arg(agent_id) AND a.project_id = sqlc.arg(project_id)
    )
    UNION ALL
    SELECT turn.turn_sequence, prev.ordinal + 1, turn.id, turn.latest_event_id, turn.latest_semantic_event_id,
           events.event_count, prev.total_bytes + events.payload_bytes, events.sequences
    FROM page prev
    CROSS JOIN LATERAL (
        SELECT t.id, t.turn_sequence, t.latest_event_id, t.latest_semantic_event_id
        FROM agent_turns t
        WHERE t.agent_id = sqlc.arg(agent_id) AND t.turn_sequence < prev.turn_sequence
        ORDER BY t.turn_sequence DESC
        LIMIT 1
    ) turn
    CROSS JOIN LATERAL (
        SELECT count(*) AS event_count,
               (sum(event.payload_bytes * boundary.copies) FILTER (WHERE boundary.copies > 0))::bigint AS payload_bytes,
               array_agg(event.sequence) FILTER (WHERE boundary.copies > 0) AS sequences
        FROM agent_event_payload_sizes event
        CROSS JOIN LATERAL (
            SELECT event.is_opening_event::integer
                   + (event.id = turn.latest_event_id)::integer
                   + (event.id = turn.latest_semantic_event_id)::integer AS copies
        ) boundary
        WHERE event.agent_id = sqlc.arg(agent_id) AND event.turn_id = turn.id
    ) events
    WHERE prev.ordinal < sqlc.arg(page_limit)::integer
      AND (prev.ordinal <= 1 OR prev.total_bytes <= sqlc.arg(byte_limit)::bigint)
)
SELECT page.id::uuid AS id, sqlc.arg(project_id)::uuid AS project_id, sqlc.arg(agent_id)::uuid AS agent_id,
       page.turn_sequence, page.latest_event_id::uuid AS latest_event_id,
       page.latest_semantic_event_id::uuid AS latest_semantic_event_id, page.event_count,
       page.total_bytes, page.sequences
FROM page
WHERE page.ordinal > 0
ORDER BY page.ordinal;

-- name: AgentTurnExistsInProject :one
SELECT EXISTS (
  SELECT 1
  FROM agent_turns turn
  JOIN agents agent ON agent.id = turn.agent_id
  WHERE agent.project_id = sqlc.arg(project_id)
    AND turn.agent_id = sqlc.arg(agent_id)
    AND turn.id = sqlc.arg(id)
)::bool;

-- name: ListAgentEventsForRead :many
SELECT projection.id, projection.org_id, projection.project_id, projection.agent_id,
       projection.turn_id, projection.turn_sequence, projection.is_opening_event,
       projection.sequence, projection.event_kind, projection.input_kind,
       projection.actor_id, projection.idempotency_scope, projection.input_idempotency_key,
       projection.agent_input_id,
       projection.control_type, projection.target_interaction_id, projection.agent_config_id,
       projection.tool_call_id, projection.tool_outcome, projection.model_call_context_id,
       projection.model_stop_reason, projection.context_checkpoint_id,
       projection.summarized_through_event_sequence, projection.checkpoint_summary,
       projection.content_blocks, projection.created_at,
       projection.input_tokens_total, projection.uncached_input_tokens,
       projection.cache_read_input_tokens, projection.cache_write_input_tokens,
       projection.output_tokens_total, projection.reasoning_output_tokens,
       projection.provider_metadata, projection.agent_profile_id,
       projection.parent_agent_id, projection.root_agent_id
FROM agent_events event
CROSS JOIN LATERAL (
    SELECT p.id, p.org_id, p.project_id, p.agent_id, p.turn_id, p.turn_sequence,
           p.is_opening_event, p.sequence, p.event_kind, p.input_kind, p.actor_id,
           p.idempotency_scope, p.input_idempotency_key, p.agent_input_id,
           p.control_type, p.target_interaction_id, p.agent_config_id,
           p.tool_call_id, p.tool_outcome, p.model_call_context_id, p.model_stop_reason,
           p.context_checkpoint_id, p.summarized_through_event_sequence, p.checkpoint_summary,
           p.content_blocks, p.created_at, p.input_tokens_total, p.uncached_input_tokens,
           p.cache_read_input_tokens, p.cache_write_input_tokens, p.output_tokens_total,
           p.reasoning_output_tokens, p.provider_metadata, p.agent_profile_id,
           p.parent_agent_id, p.root_agent_id
    FROM agent_event_read_projection p
    WHERE p.id = event.id
      AND p.turn_id = event.turn_id
      AND p.turn_sequence = (
        SELECT turn.turn_sequence FROM agent_turns turn WHERE turn.id = event.turn_id
      )
      AND p.project_id = sqlc.arg(project_id)
    LIMIT 1
) projection
WHERE event.agent_id = sqlc.arg(agent_id)
  AND EXISTS (
    SELECT 1 FROM agents agent
    WHERE agent.project_id = sqlc.arg(project_id) AND agent.id = sqlc.arg(agent_id)
  )
  AND event.sequence = ANY(sqlc.arg(sequences)::bigint[])
ORDER BY event.sequence;

-- name: ListAgentEventPageSizes :many
WITH RECURSIVE page AS (
    SELECT sqlc.arg(cursor_sequence)::bigint AS sequence, 0 AS ordinal, 0::bigint AS total_bytes
    WHERE EXISTS (
        SELECT 1 FROM agents a WHERE a.id = sqlc.arg(agent_id) AND a.project_id = sqlc.arg(project_id)
    )
    UNION ALL
    SELECT item.sequence, prev.ordinal + 1, prev.total_bytes + item.payload_bytes
    FROM page prev
    CROSS JOIN LATERAL (
        (SELECT event.sequence, event.payload_bytes
         FROM agent_event_payload_sizes event
         WHERE NOT sqlc.arg(backwards)::boolean AND sqlc.narg(turn_id)::uuid IS NULL
           AND event.agent_id = sqlc.arg(agent_id)
           AND event.sequence > prev.sequence
         ORDER BY event.sequence
         LIMIT 1)
        UNION ALL
        (SELECT event.sequence, event.payload_bytes
         FROM agent_event_payload_sizes event
         WHERE sqlc.arg(backwards)::boolean AND sqlc.narg(turn_id)::uuid IS NULL
           AND event.agent_id = sqlc.arg(agent_id)
           AND event.sequence < prev.sequence
         ORDER BY event.sequence DESC
         LIMIT 1)
        UNION ALL
        (SELECT event.sequence, event.payload_bytes
         FROM agent_event_payload_sizes event
         WHERE sqlc.arg(backwards)::boolean AND sqlc.narg(turn_id)::uuid IS NOT NULL
           AND event.agent_id = sqlc.arg(agent_id)
           AND event.turn_id = sqlc.narg(turn_id)::uuid
           AND event.sequence < prev.sequence
         ORDER BY event.sequence DESC
         LIMIT 1)
    ) item
    WHERE prev.ordinal < sqlc.arg(page_limit)::integer
      AND (prev.ordinal <= 1 OR prev.total_bytes <= sqlc.arg(byte_limit)::bigint)
)
SELECT page.sequence, page.total_bytes
FROM page
WHERE page.ordinal > 0
ORDER BY page.ordinal;

-- name: IsOutputLimitBoundary :one
SELECT EXISTS (
  SELECT 1
  FROM agent_events event
  JOIN agents agent ON agent.id = event.agent_id
  JOIN model_outputs output ON output.agent_id = event.agent_id
    AND output.id = event.model_output_id
  WHERE agent.project_id = sqlc.arg(project_id)
    AND event.agent_id = sqlc.arg(agent_id)
    AND event.sequence = sqlc.arg(event_sequence)
    AND output.stop_reason = 'max_tokens'
    AND NOT EXISTS (
      SELECT 1 FROM tool_calls call
      WHERE call.agent_id = output.agent_id AND call.model_output_id = output.id
    )
)::boolean;

-- name: ListContextEvents :many
-- Build the ordered wire representation directly. These parts are
-- decoded by modelcontext, never searched or updated as JSONB.
WITH page AS (
  SELECT event.id, event.agent_id, event.agent_input_id, event.sequence, event.created_at,
         event.event_kind, event.model_output_id
  FROM agent_events event
  WHERE event.agent_id = sqlc.arg(agent_id)
    AND event.sequence > sqlc.arg(after_sequence)
    AND event.sequence <= sqlc.arg(watermark)
    AND EXISTS (
      SELECT 1
      FROM agents scoped_agent
      WHERE scoped_agent.project_id = sqlc.arg(project_id)
        AND scoped_agent.id = sqlc.arg(agent_id)
    )
    AND (
      event.event_kind = 'model_output'
      OR (
        event.event_kind = 'agent_input'
        AND EXISTS (
          SELECT 1
          FROM agent_inputs input
          WHERE input.agent_id = event.agent_id
            AND input.id = event.agent_input_id
            AND (
              (input.input_kind = 'config_change' AND event.sequence > 1)
              OR (
                input.input_kind = 'content'
                AND EXISTS (
                  SELECT 1
                  FROM content_blocks block
                  WHERE block.agent_id = input.agent_id
                    AND block.owner_agent_input_id = input.id
                    AND block.block_kind IN ('text', 'artifact', 'reasoning', 'tool_call', 'error')
                    AND NOT block.exclude_from_model_context
                )
              )
            )
        )
      )
    )
  ORDER BY event.sequence ASC
  LIMIT sqlc.arg(page_limit)
)
SELECT page.id,
       page.agent_input_id,
       page.sequence,
       page.created_at,
       page.event_kind,
       page.model_output_id,
       output.model_call_context_id,
       revision.model_provider_config_id,
       coalesce(revision.provider_model_slug, '') AS requested_provider_model_slug,
       coalesce(context.api_format, '') AS api_format,
       coalesce(context.api_variant, '') AS api_variant,
       coalesce(context.input_fingerprint, '')::text AS input_fingerprint,
       context.input_tokens_total, context.uncached_input_tokens,
       context.cache_read_input_tokens, context.cache_write_input_tokens,
       context.output_tokens_total, context.reasoning_output_tokens,
       coalesce(context.input_event_sequence, 0)::bigint AS input_event_sequence,
       context.agent_config_id, context.configured_model_revision_id,
       coalesce(context.operation_kind = 'normal' AND context.state = 'succeeded', false)::boolean AS is_successful_normal_call,
       output.provider_replay,
       coalesce(output.stop_reason, '') AS stop_reason,
       coalesce(no_progress.retry_count, 0)::bigint AS output_no_progress_retries,
       CASE
         WHEN page.event_kind = 'agent_input' AND input.input_kind = 'config_change' AND page.sequence > 1 THEN
           json_build_array(json_build_object('type', 'text', 'text', 'Agent configuration changed. The current system prompt, model, and tool policy are reflected in this model call.'))
         ELSE
           coalesce(blocks.content_parts, '[]'::json)::json
       END AS content_parts
FROM page
LEFT JOIN agent_inputs input
  ON input.agent_id = page.agent_id
 AND input.id = page.agent_input_id
LEFT JOIN model_outputs output
  ON output.agent_id = page.agent_id
 AND output.id = page.model_output_id
LEFT JOIN model_call_contexts context
  ON context.agent_id = output.agent_id
 AND context.id = output.model_call_context_id
LEFT JOIN configured_model_revisions revision
  ON revision.org_id = context.org_id
 AND revision.id = context.configured_model_revision_id
LEFT JOIN LATERAL (
  SELECT count(*) AS retry_count
  FROM model_call_contexts failure
  -- Attempts are numbered from one. Skip the failure lookup entirely for
  -- first attempts, including every earlier first attempt in this page.
  WHERE context.attempt_number > 1
    AND context.operation_kind = 'normal'
    AND (context.state = 'succeeded' OR context.error_code = 'model_output_no_progress')
    AND failure.project_id = context.project_id
    AND failure.agent_id = context.agent_id
    AND failure.input_event_sequence = context.input_event_sequence
    AND failure.operation_kind = context.operation_kind
    AND failure.state = 'failed' AND failure.recovery_kind = 'retry'
    AND failure.error_code = 'model_output_no_progress'
    AND failure.source_event_sequence_end IS NOT DISTINCT FROM context.source_event_sequence_end
    AND failure.attempt_number < context.attempt_number
) no_progress ON true
LEFT JOIN LATERAL (
  SELECT json_agg(
           CASE
             WHEN block.block_kind = 'text' THEN json_build_object('type', 'text', 'text', coalesce(block.text_content, ''))
             WHEN block.block_kind = 'artifact' THEN json_build_object('type', 'media_ref', 'artifact_id', block.artifact_id)
             WHEN block.block_kind = 'reasoning' THEN json_build_object('type', 'reasoning', 'text', coalesce(block.text_content, ''))
             WHEN block.block_kind = 'tool_call' THEN json_build_object('type', 'tool_call', 'tool_call_id', block.tool_call_id)
             WHEN block.block_kind = 'error' THEN json_build_object('type', 'error', 'text', coalesce(block.text_content, ''))
             ELSE NULL
           END
           ORDER BY block.ordinal
         ) AS content_parts
  FROM content_blocks block
  WHERE block.agent_id = page.agent_id
    AND (
      block.owner_agent_input_id = page.agent_input_id
      OR block.owner_model_output_id = page.model_output_id
    )
    AND block.block_kind IN ('text', 'artifact', 'reasoning', 'tool_call', 'error')
    AND NOT block.exclude_from_model_context
) blocks ON true
ORDER BY page.sequence ASC;
