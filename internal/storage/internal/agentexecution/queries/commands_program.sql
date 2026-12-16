-- name: LockProgramProcess :one
SELECT p.id,p.tool_call_id,(p.execution_granted_at IS NOT NULL AND p.state IN ('starting','running'))::boolean AS live
FROM processes p WHERE p.agent_id=sqlc.arg(agent_id) AND p.id=sqlc.arg(id) FOR SHARE;

-- name: InsertProgramTool :one
INSERT INTO tool_calls(id,project_id,agent_id,provider_call_id,name,input,type,state,caller,parent_tool_call_id,
 created_at)
SELECT sqlc.arg(id),c.project_id,c.agent_id,sqlc.arg(key),sqlc.arg(name),sqlc.arg(input)::jsonb,sqlc.arg(type),
 'awaiting_authorization','program',c.id,statement_timestamp()
FROM tool_calls c WHERE c.agent_id=sqlc.arg(agent_id) AND c.id=sqlc.arg(parent_id) AND c.caller='model'
ON CONFLICT (agent_id,provider_call_id) WHERE caller='program' DO NOTHING
RETURNING id;

-- name: CountOpenProgramTools :one
SELECT count(*) FROM tool_calls WHERE agent_id=sqlc.arg(agent_id) AND caller='program'
 AND state<>'completed';

-- name: ListProgramToolsAwaitingResult :many
SELECT id FROM tool_calls WHERE agent_id=sqlc.arg(agent_id) AND caller='program' AND type='custom'
 AND state='ready' ORDER BY id;

-- name: ListOpenProgramTools :many
SELECT id FROM tool_calls WHERE agent_id=sqlc.arg(agent_id) AND caller='program' AND state<>'completed' ORDER BY id;

-- name: ReadProgramTool :one
-- Reads the call with the turn, event, and context of the model call that started its
-- program, locking only the call.
SELECT c.id,c.name,c.input,c.type,c.state,c.parent_tool_call_id,c.provider_call_id,
 c.program_claim_id,c.program_claim_expires_at,coalesce(c.program_claim_expires_at<=statement_timestamp(),false)::boolean AS claim_expired,
 c.created_at,p.id AS process_id,r.id AS result_id,r.outcome,r.completed_at,
 e.turn_id,e.id AS source_event_id,o.model_call_context_id
FROM tool_calls c JOIN processes p ON p.agent_id=c.agent_id AND p.tool_call_id=c.parent_tool_call_id
JOIN tool_calls m ON m.agent_id=c.agent_id AND m.id=c.parent_tool_call_id
JOIN model_outputs o ON o.agent_id=m.agent_id AND o.id=m.model_output_id
JOIN agent_events e ON e.agent_id=m.agent_id AND e.model_output_id=m.model_output_id AND e.event_kind='model_output'
LEFT JOIN tool_call_results r ON r.agent_id=c.agent_id AND r.tool_call_id=c.id
WHERE c.agent_id=sqlc.arg(agent_id) AND c.caller='program' AND c.id=sqlc.arg(id)
FOR UPDATE OF c;

-- name: ReadProgramToolByKey :one
SELECT c.id,c.name,c.input,c.type,c.state,c.parent_tool_call_id,c.provider_call_id,
 c.program_claim_id,c.program_claim_expires_at,coalesce(c.program_claim_expires_at<=statement_timestamp(),false)::boolean AS claim_expired,
 c.created_at,p.id AS process_id,r.id AS result_id,r.outcome,r.completed_at,
 e.turn_id,e.id AS source_event_id,o.model_call_context_id
FROM tool_calls c JOIN processes p ON p.agent_id=c.agent_id AND p.tool_call_id=c.parent_tool_call_id
JOIN tool_calls m ON m.agent_id=c.agent_id AND m.id=c.parent_tool_call_id
JOIN model_outputs o ON o.agent_id=m.agent_id AND o.id=m.model_output_id
JOIN agent_events e ON e.agent_id=m.agent_id AND e.model_output_id=m.model_output_id AND e.event_kind='model_output'
LEFT JOIN tool_call_results r ON r.agent_id=c.agent_id AND r.tool_call_id=c.id
WHERE c.agent_id=sqlc.arg(agent_id) AND c.caller='program' AND c.provider_call_id=sqlc.arg(key)
ORDER BY c.created_at DESC,c.id DESC LIMIT 1
FOR UPDATE OF c;

-- name: TransitionProgramTool :execrows
UPDATE tool_calls c SET state=sqlc.arg(next_state),program_claim_id=sqlc.narg(next_claim_id),
 program_claim_expires_at=CASE WHEN sqlc.narg(next_claim_id)::uuid IS NULL THEN NULL
 WHEN sqlc.arg(lease_microseconds)::bigint > 0 THEN statement_timestamp()+sqlc.arg(lease_microseconds)::bigint*interval '1 microsecond'
 ELSE c.program_claim_expires_at END
WHERE c.agent_id=sqlc.arg(agent_id) AND c.id=sqlc.arg(id) AND c.caller='program' AND c.state=sqlc.arg(previous_state)
 AND c.program_claim_id IS NOT DISTINCT FROM sqlc.narg(previous_claim_id)::uuid
 AND (NOT sqlc.arg(require_live_claim)::boolean OR c.program_claim_expires_at>statement_timestamp());

-- name: CompleteProgramToolWrite :one
-- Completes the call, records its result, and writes the result's content in one statement,
-- returning the content parts in the form GetToolCall reads them.
WITH transitioned AS (
 UPDATE tool_calls c SET state='completed',program_claim_id=NULL,program_claim_expires_at=NULL
 WHERE c.agent_id=sqlc.arg(agent_id) AND c.id=sqlc.arg(id) AND c.caller='program' AND c.state=sqlc.arg(previous_state)
  AND c.program_claim_id IS NOT DISTINCT FROM sqlc.narg(previous_claim_id)::uuid
 RETURNING c.agent_id,c.id
), inserted_result AS (
 INSERT INTO tool_call_results(agent_id,tool_call_id,outcome,completed_at)
 SELECT t.agent_id,t.id,sqlc.arg(outcome),statement_timestamp() FROM transitioned t
 RETURNING id,agent_id,completed_at
), inserted_blocks AS (
 INSERT INTO content_blocks(agent_id,owner_kind,owner_tool_call_result_id,ordinal,block_kind,text_content,
  structured_data,artifact_id,exclude_from_model_context,metadata,created_at)
 SELECT r.agent_id,'tool_call_result',r.id,b.ordinal,b.block_kind,b.text_content,b.structured_data::jsonb,b.artifact_id,
  b.exclude_from_model_context,b.metadata,r.completed_at
 FROM inserted_result r CROSS JOIN jsonb_to_recordset(sqlc.arg(content_blocks)::jsonb) AS b(ordinal integer,
  block_kind text,text_content text,structured_data text,artifact_id uuid,exclude_from_model_context boolean,
  metadata jsonb)
 RETURNING id,ordinal,block_kind,text_content,structured_data,artifact_id,exclude_from_model_context
)
SELECT r.id,r.completed_at,(SELECT coalesce(jsonb_agg(CASE
  WHEN b.block_kind='text' THEN jsonb_build_object('type','text','text',b.text_content)
  WHEN b.block_kind='structured_data' THEN jsonb_build_object('type','structured_data','value',b.structured_data)
  WHEN b.block_kind='artifact' THEN jsonb_build_object('type','media_ref','artifact_id',b.artifact_id::text) ||
   CASE WHEN b.exclude_from_model_context THEN jsonb_build_object('exclude_from_model_context',true) ELSE '{}'::jsonb END
  END ORDER BY b.ordinal,b.id),'[]'::jsonb) FROM inserted_blocks b)::jsonb AS content_parts
FROM inserted_result r;

-- name: RenewProgramToolClaim :one
UPDATE tool_calls c SET program_claim_expires_at=greatest(c.program_claim_expires_at,
 statement_timestamp()+sqlc.arg(lease_microseconds)::bigint*interval '1 microsecond')
WHERE c.agent_id=sqlc.arg(agent_id) AND c.id=sqlc.arg(id) AND c.caller='program'
 AND c.state IN ('awaiting_authorization','ready','running') AND c.program_claim_id=sqlc.arg(claim_id)
 AND c.program_claim_expires_at>statement_timestamp()
 AND EXISTS(SELECT 1 FROM agents a WHERE a.id=c.agent_id AND a.state='active')
RETURNING c.program_claim_expires_at;

-- name: ListProgramToolReapable :many
-- Only a running call can be lost by its server. A claimed call that has not started
-- stays ready and is claimed again by recovery, and archiving an agent closes its
-- calls, so pending approvals and custom calls are never scanned here.
SELECT c.id,c.agent_id,c.project_id,c.program_claim_expires_at::timestamptz AS claim_expires_at FROM tool_calls c
WHERE c.caller='program' AND c.state='running' AND c.program_claim_expires_at<=statement_timestamp()
 AND (c.program_claim_expires_at,c.id)>(sqlc.arg(after_expires_at)::timestamptz,sqlc.arg(after_id)::uuid)
ORDER BY c.program_claim_expires_at,c.id LIMIT sqlc.arg(limit_count);

-- name: ListProgramToolRunnable :many
SELECT c.id,c.agent_id,a.project_id,p.id AS process_id FROM tool_calls c JOIN agents a ON a.id=c.agent_id
JOIN processes p ON p.agent_id=c.agent_id AND p.tool_call_id=c.parent_tool_call_id
WHERE c.caller='program'
 AND (c.state='awaiting_authorization' OR (c.state='ready' AND c.type<>'custom'))
 AND (c.program_claim_expires_at IS NULL OR c.program_claim_expires_at<=statement_timestamp())
 AND a.state='active'
ORDER BY c.created_at,c.id LIMIT sqlc.arg(limit_count);

-- name: ReadCurrentAgentCompiledConfig :one
SELECT d.compiled_definition,d.effective_definition_hash
FROM agents a
JOIN agent_configs c ON c.project_id=a.project_id AND c.id=a.current_config_id
JOIN agent_config_definitions d ON d.project_id=c.project_id AND d.id=c.definition_id
WHERE a.project_id=sqlc.arg(project_id) AND a.id=sqlc.arg(agent_id);
