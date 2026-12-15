-- name: ReadExecutionInput :one
SELECT state,input_kind,delivery_mode,actor_id
FROM agent_inputs WHERE agent_id=sqlc.arg(agent_id) AND
 id=sqlc.arg(id);

-- name: FindExecutionInput :one
SELECT id
FROM agent_inputs WHERE agent_id=sqlc.arg(agent_id) AND
 idempotency_scope=sqlc.narg(scope) AND input_idempotency_key=sqlc.narg(key);

-- name: ReceiveExecutionInput :one
INSERT INTO agent_inputs(id,project_id,agent_id,state,input_rank,actor_id,input_kind,delivery_mode,
 integration_target_id,agent_config_id,idempotency_scope,input_idempotency_key,queued_at,metadata,scheduled_for,
 source_link_kind,source_tool_call_id,source_model_output_id,trace_parent)
SELECT sqlc.arg(id),a.project_id,a.id,
 CASE WHEN sqlc.narg(scheduled_for)::timestamptz IS NULL THEN 'received' ELSE 'scheduled' END,CASE WHEN sqlc.arg(kind)::text='content' THEN coalesce((
 SELECT i.input_rank+1024 FROM agent_inputs i WHERE i.agent_id=a.id AND i.state='received'
 AND i.input_kind='content' AND i.delivery_mode=sqlc.arg(mode)
 ORDER BY i.input_rank DESC,i.queued_at DESC,i.id DESC LIMIT 1),1024) ELSE 1024 END,
 sqlc.narg(actor_id),sqlc.arg(kind),sqlc.arg(mode),sqlc.narg(target_id),sqlc.narg(config_id),
 sqlc.narg(scope),sqlc.narg(key),statement_timestamp(),sqlc.arg(metadata)::jsonb,
 sqlc.narg(scheduled_for)::timestamptz,
 sqlc.narg(source_link_kind),sqlc.narg(source_tool_call_id),sqlc.narg(source_model_output_id),
 sqlc.narg(trace_parent)
FROM agents a WHERE a.id=sqlc.arg(agent_id) AND a.project_id=sqlc.arg(project_id) AND a.state='active'
RETURNING id, project_id, agent_id, state, input_rank, actor_id, input_kind, integration_target_id, coalesce(idempotency_scope, '') AS idempotency_scope, coalesce(input_idempotency_key, '') AS input_idempotency_key, queued_at, admitted_event_id, admitted_at, canceled_at, delivery_mode, coalesce(control_type, '') AS control_type, target_interaction_id, agent_config_id, resolved_at, metadata, scheduled_for;

-- name: SelectExecutionAdmission :many
WITH selected AS MATERIALIZED (
 SELECT id,actor_id,integration_target_id,input_rank,queued_at FROM agent_inputs
 WHERE agent_id=sqlc.arg(agent_id) AND input_kind='content' AND state='received'
 AND delivery_mode=sqlc.arg(mode)
 ORDER BY input_rank,queued_at,id LIMIT sqlc.narg(row_limit)::bigint
)
SELECT s.id,s.actor_id,s.integration_target_id,
 sqlc.arg(mode)::text='queued' AND (SELECT i.id FROM agent_inputs i
 WHERE i.agent_id=sqlc.arg(agent_id) AND i.input_kind='content' AND i.state='received'
 AND i.delivery_mode='steering' ORDER BY i.input_rank,i.queued_at,i.id LIMIT 1) IS NOT NULL AS remaining_steering,
 EXISTS(SELECT 1 FROM (SELECT i.id FROM agent_inputs i WHERE i.agent_id=sqlc.arg(agent_id)
 AND i.input_kind='content' AND i.state='received' AND i.delivery_mode='queued'
 ORDER BY i.input_rank DESC,i.queued_at DESC,i.id DESC LIMIT 1) pending
 WHERE pending.id IS DISTINCT FROM (SELECT id FROM selected WHERE sqlc.arg(mode)::text='queued' LIMIT 1)) AS remaining_queued
FROM selected s ORDER BY s.input_rank,s.queued_at,s.id;

-- name: GetExecutionBacklogInputs :many
SELECT id,state,input_kind,delivery_mode,input_rank,queued_at,admitted_event_id FROM agent_inputs
WHERE agent_id=sqlc.arg(agent_id) AND id=ANY(sqlc.arg(ids)::uuid[]);

-- name: FirstExecutionBacklogRank :one
SELECT input_rank FROM agent_inputs
WHERE agent_id=sqlc.arg(agent_id) AND input_kind='content' AND state='received'
 AND delivery_mode=sqlc.arg(mode) AND id<>sqlc.arg(skip_id)
ORDER BY input_rank,queued_at,id LIMIT 1;

-- name: LastExecutionBacklogRank :one
SELECT input_rank FROM agent_inputs
WHERE agent_id=sqlc.arg(agent_id) AND input_kind='content' AND state='received'
 AND delivery_mode=sqlc.arg(mode) AND id<>sqlc.arg(skip_id)
ORDER BY input_rank DESC,queued_at DESC,id DESC LIMIT 1;

-- name: PreviousExecutionBacklogRank :one
SELECT input_rank FROM agent_inputs
WHERE agent_id=sqlc.arg(agent_id) AND input_kind='content' AND state='received'
 AND delivery_mode=sqlc.arg(mode) AND id<>sqlc.arg(skip_id)
 AND (input_rank,queued_at,id)<(sqlc.arg(rank)::bigint,sqlc.arg(queued_at)::timestamptz,sqlc.arg(anchor_id)::uuid)
ORDER BY input_rank DESC,queued_at DESC,id DESC LIMIT 1;

-- name: NextExecutionBacklogRank :one
SELECT input_rank FROM agent_inputs
WHERE agent_id=sqlc.arg(agent_id) AND input_kind='content' AND state='received'
 AND delivery_mode=sqlc.arg(mode) AND id<>sqlc.arg(skip_id)
 AND (input_rank,queued_at,id)>(sqlc.arg(rank)::bigint,sqlc.arg(queued_at)::timestamptz,sqlc.arg(anchor_id)::uuid)
ORDER BY input_rank,queued_at,id LIMIT 1;

-- name: RebalanceExecutionBacklog :execrows
WITH ranked AS (
 SELECT pending.id,row_number() OVER (ORDER BY pending.input_rank,pending.queued_at,pending.id)*1024 AS rank
 FROM agent_inputs pending WHERE pending.agent_id=sqlc.arg(agent_id)
 AND pending.input_kind='content' AND pending.state='received' AND pending.delivery_mode=sqlc.arg(mode)
)
UPDATE agent_inputs i SET input_rank=r.rank FROM ranked r
WHERE i.agent_id=sqlc.arg(agent_id) AND i.id=r.id
 AND i.input_kind='content' AND i.state='received' AND i.delivery_mode=sqlc.arg(mode);

-- name: ChangeExecutionInput :execrows
UPDATE agent_inputs SET delivery_mode=sqlc.arg(mode),input_rank=sqlc.arg(rank),
 state=CASE WHEN sqlc.arg(cancel)::boolean THEN 'canceled' ELSE state END,
 canceled_at=CASE WHEN sqlc.arg(cancel)::boolean THEN statement_timestamp() ELSE NULL END
WHERE agent_id=sqlc.arg(agent_id) AND id=sqlc.arg(id) AND state='received' AND input_kind='content'
 AND (delivery_mode,input_rank,state) IS DISTINCT FROM
 (sqlc.arg(mode),sqlc.arg(rank),CASE WHEN sqlc.arg(cancel)::boolean THEN 'canceled' ELSE state END);

-- name: ResolveExecutionInput :execrows
UPDATE agent_inputs i SET state='resolved',admitted_event_id=sqlc.arg(event_id),
 admitted_at=e.created_at,resolved_at=e.created_at,
 opening_input_ids=sqlc.narg(opening_ids)::uuid[],opening_event_sequence=sqlc.narg(opening_sequence)::bigint
FROM agent_events e WHERE i.agent_id=sqlc.arg(agent_id) AND i.id=sqlc.arg(id) AND i.state='received'
 AND e.agent_id=i.agent_id AND e.id=sqlc.arg(event_id) AND e.agent_input_id=i.id;

-- name: ActivateExecutionConfig :execrows
UPDATE agents a SET current_config_id=c.id,updated_at=statement_timestamp(),
 omnara_assistant_definition_version=coalesce(sqlc.narg(assistant_definition_version)::integer,a.omnara_assistant_definition_version)
FROM agent_configs c WHERE a.id=sqlc.arg(agent_id) AND a.project_id=sqlc.arg(project_id)
 AND c.project_id=a.project_id AND c.id=sqlc.arg(config_id)
 AND (sqlc.narg(assistant_definition_version)::integer IS NULL
  OR a.omnara_assistant_definition_version<=sqlc.narg(assistant_definition_version)::integer);

-- name: CountPendingExecutionContent :one
SELECT count(*) FROM (
    SELECT 1 FROM agent_inputs
    WHERE agent_id=sqlc.arg(agent_id) AND state='received' AND input_kind='content'
    ORDER BY delivery_mode,input_rank,queued_at,id LIMIT sqlc.arg(capacity)::bigint
) pending;

-- name: CountScheduledExecutionContent :one
SELECT count(*) FROM (
    SELECT 1 FROM agent_inputs
    WHERE agent_id=sqlc.arg(agent_id) AND state='scheduled'
    ORDER BY scheduled_for,id LIMIT sqlc.arg(capacity)::bigint
) scheduled;

-- name: ReleaseScheduledExecutionInput :one
UPDATE agent_inputs i SET state='received',input_rank=coalesce((
 SELECT last.input_rank+1024 FROM agent_inputs last WHERE last.agent_id=i.agent_id AND last.state='received'
 AND last.input_kind='content' AND last.delivery_mode=i.delivery_mode
 ORDER BY last.input_rank DESC,last.queued_at DESC,last.id DESC LIMIT 1),1024)
WHERE i.agent_id=sqlc.arg(agent_id) AND i.id=sqlc.arg(id) AND i.state='scheduled' AND i.input_kind='content'
 AND i.scheduled_for<=statement_timestamp()
RETURNING i.delivery_mode,statement_timestamp()::timestamptz AS released_at;

-- name: CancelScheduledExecutionInput :execrows
UPDATE agent_inputs SET state='canceled',canceled_at=statement_timestamp()
WHERE agent_id=sqlc.arg(agent_id) AND id=sqlc.arg(id) AND state='scheduled' AND input_kind='content';

-- name: CancelPendingInputForActor :execrows
UPDATE agent_inputs SET state='canceled',canceled_at=statement_timestamp()
WHERE agent_id=sqlc.arg(agent_id) AND id=sqlc.arg(input_id) AND actor_id=sqlc.arg(actor_id)
  AND state='received' AND input_kind='content';

-- name: ExecutionTurnAnswersInput :one
WITH turn_inputs AS (
 SELECT i.id,i.actor_id,e.sequence
 FROM agent_events e JOIN agent_inputs i ON i.id=e.agent_input_id AND i.agent_id=e.agent_id
 WHERE e.agent_id=sqlc.arg(agent_id) AND e.turn_id=sqlc.narg(turn_id)
 AND i.input_kind <> 'config_change'
)
SELECT coalesce((SELECT id=sqlc.arg(input_id)::uuid FROM turn_inputs ORDER BY sequence DESC LIMIT 1),false)
 AND NOT EXISTS (SELECT 1 FROM turn_inputs WHERE actor_id IS DISTINCT FROM sqlc.arg(actor_id)::uuid) AS matches;
