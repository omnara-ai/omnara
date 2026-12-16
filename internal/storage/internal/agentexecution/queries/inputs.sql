-- name: CaptureExecutionOpening :many
WITH boundary AS MATERIALIZED (
    SELECT greatest(
        coalesce((SELECT output.sequence FROM agent_events output WHERE output.agent_id=sqlc.arg(agent_id)
                  AND output.event_kind='model_output' AND output.sequence<=sqlc.arg(watermark)
                  ORDER BY output.sequence DESC LIMIT 1),0),
        sqlc.arg(stop_sequence)::bigint
    )::bigint AS sequence
), content_openings AS NOT MATERIALIZED (
    SELECT i.id,e.turn_id,e.sequence,e.created_at FROM agent_events e
    CROSS JOIN LATERAL (
        SELECT id FROM agent_inputs i
        WHERE i.project_id=sqlc.arg(project_id) AND i.agent_id=e.agent_id AND i.id=e.agent_input_id
          AND i.input_kind='content' AND i.state='resolved' AND i.admitted_event_id=e.id
        LIMIT 1
    ) i
    WHERE e.agent_id=sqlc.arg(agent_id) AND e.is_opening_event AND e.sequence<=sqlc.arg(watermark)
), unanswered AS MATERIALIZED (
    SELECT opening.id,opening.sequence,opening.created_at FROM boundary b
    JOIN content_openings opening ON opening.sequence>b.sequence
)
SELECT id,sequence,created_at FROM unanswered
UNION ALL
SELECT opening.id,opening.sequence,opening.created_at FROM content_openings opening
WHERE opening.turn_id=sqlc.arg(turn_id)::uuid AND NOT EXISTS(SELECT 1 FROM unanswered)
ORDER BY sequence;
