-- name: CaptureExecutionOpening :batchmany
WITH watermark AS MATERIALIZED (
    SELECT coalesce(
        sqlc.narg(watermark)::bigint,
        (SELECT a.next_event_sequence - 1 FROM agents a WHERE a.id=sqlc.arg(agent_id))
    )::bigint AS sequence
), boundary AS (
    SELECT greatest(
        coalesce((SELECT output.sequence FROM agent_events output WHERE output.agent_id=sqlc.arg(agent_id)
                  AND output.event_kind='model_output' AND output.sequence<=(SELECT sequence FROM watermark)
                  ORDER BY output.sequence DESC LIMIT 1),0),
        sqlc.arg(stop_sequence)::bigint
    )::bigint AS sequence
), content_openings AS NOT MATERIALIZED (
    SELECT e.agent_input_id::uuid AS id, e.turn_id, e.sequence, e.created_at
    FROM agent_events e
    WHERE e.agent_id=sqlc.arg(agent_id) AND e.is_opening_event
      AND e.sequence <= (SELECT sequence FROM watermark)
      -- Match the unique agent/input pair before checking the project. A join
      -- can instead rescan the project-wide index once per opening event.
      AND (SELECT i.project_id
           FROM agent_inputs i
           WHERE i.agent_id=e.agent_id AND i.id=e.agent_input_id
             AND i.input_kind='content' AND i.state='resolved'
             AND i.admitted_event_id=e.id) = sqlc.arg(project_id)
), unanswered AS MATERIALIZED (
    SELECT id,sequence,created_at FROM content_openings
    WHERE sequence>(SELECT sequence FROM boundary)
)
SELECT id,sequence,created_at FROM unanswered
UNION ALL
SELECT opening.id,opening.sequence,opening.created_at FROM content_openings opening
WHERE opening.turn_id=sqlc.arg(turn_id)::uuid AND NOT EXISTS(SELECT 1 FROM unanswered)
ORDER BY sequence;
