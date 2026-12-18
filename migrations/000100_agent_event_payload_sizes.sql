-- +goose Up

-- +goose StatementBegin
CREATE FUNCTION history_json_bytes(value jsonb) RETURNS integer
LANGUAGE sql STABLE PARALLEL SAFE
AS $$
    SELECT CASE WHEN pg_column_compression(value) IS NULL THEN pg_column_size(value)
                ELSE octet_length(value::text) END
$$;
-- +goose StatementEnd

CREATE VIEW agent_event_payload_sizes AS
SELECT event.agent_id, event.id, event.turn_id, event.sequence, event.is_opening_event,
       (256 + coalesce((
           SELECT sum(64 + coalesce(octet_length(block.text_content), 0)
                    + coalesce(history_json_bytes(block.structured_data), 0)
                    + coalesce(octet_length(call.name), 0)
                    + coalesce(history_json_bytes(call.input), 0)
                    + history_json_bytes(block.metadata))
           FROM content_blocks block
           LEFT JOIN tool_calls call ON call.agent_id = block.agent_id AND call.id = block.tool_call_id
           WHERE block.agent_id = event.agent_id
             AND (block.owner_agent_input_id = event.agent_input_id
               OR block.owner_model_output_id = event.model_output_id
               OR block.owner_tool_call_result_id = event.tool_call_result_id)
       ), 0) + coalesce((
           SELECT octet_length(checkpoint.summary)
           FROM context_checkpoints checkpoint
           WHERE checkpoint.agent_id = event.agent_id AND checkpoint.id = event.context_checkpoint_id
       ), 0))::bigint AS payload_bytes
FROM agent_events event;
