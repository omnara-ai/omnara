-- name: FenceExecutionRuntime :one
SELECT r.id FROM agent_runtime_locks r JOIN agents a ON a.id=r.agent_id
WHERE a.project_id=sqlc.arg(project_id) AND a.id=sqlc.arg(agent_id) AND a.state='active'
 AND r.id=sqlc.arg(runtime_id) AND r.cancel_requested_at IS NULL AND r.lease_expires_at>statement_timestamp();

-- name: FenceModelPreparation :one
-- Read after locking the agent and after admitting inputs or completing tools.
-- The earlier wakeup snapshot can predate their newly appended events.
SELECT a.current_config_id,(a.next_event_sequence-1)::bigint AS watermark,statement_timestamp()::timestamptz AS database_now,
 -- Each context read requires its own event. Probe the partial indexes independently in the watermark snapshot.
 (NOT EXISTS(SELECT 1 FROM agent_events e WHERE e.agent_id=a.id AND e.context_checkpoint_id IS NOT NULL))::boolean
 AS no_checkpoints,
 (NOT EXISTS(SELECT 1 FROM agent_events e WHERE e.agent_id=a.id AND e.tool_call_result_id IS NOT NULL))::boolean
 AS no_tool_results,
 EXISTS(SELECT 1 FROM model_call_contexts c WHERE c.agent_id=a.id AND c.state='started') AS started
FROM agent_runtime_locks r JOIN agents a ON a.id=r.agent_id
WHERE a.project_id=sqlc.arg(project_id) AND a.id=sqlc.arg(agent_id) AND a.state='active'
 AND r.id=sqlc.arg(runtime_id) AND r.cancel_requested_at IS NULL AND r.lease_expires_at>statement_timestamp();

-- name: ExecutionPreparationBoundary :one
SELECT a.current_config_id,(a.next_event_sequence-1)::bigint AS watermark,statement_timestamp()::timestamptz AS database_now,
 EXISTS(SELECT 1 FROM model_call_contexts c WHERE c.agent_id=a.id AND c.state='started') AS started
FROM agents a WHERE a.id=sqlc.arg(agent_id) AND a.state='active';

-- name: ReadExecutionAttempt :one
SELECT c.id,c.agent_id,c.turn_id,c.operation_kind,c.attempt_number,c.input_event_sequence,c.source_event_sequence_end,
 c.state,c.recovery_kind,c.retry_at,c.opening_input_ids,c.opening_event_sequence,c.runtime_lock_id,
 c.agent_config_id,c.configured_model_revision_id,c.api_format,c.api_variant,c.provider_request_id,c.provider_response_id,
 c.error_kind,c.error_code,c.error_message,c.error_details,c.input_tokens_total,c.uncached_input_tokens,
 c.cache_read_input_tokens,c.cache_write_input_tokens,c.output_tokens_total,c.reasoning_output_tokens,
 coalesce(c.provider_reported_cost_usd::text,'')::text AS provider_reported_cost_usd,c.provider_metadata,
 r.provider_model_slug,r.pricing,coalesce(c.input_fingerprint,'')::text AS input_fingerprint,
 (SELECT count(*) FROM model_call_contexts prior WHERE prior.project_id=c.project_id AND prior.agent_id=c.agent_id
 AND prior.operation_kind='compaction' AND prior.input_event_sequence=c.input_event_sequence
 AND prior.source_event_sequence_end=c.source_event_sequence_end AND prior.attempt_number<c.attempt_number
 AND prior.state='failed' AND prior.recovery_kind='reduce_compaction_source')::bigint AS source_excerpt_reduction_count,
 c.created_at,
 -- Only a caller that already holds the runtime row can use this fence.
 -- Read well after lock acquisition so time spent waiting counts against the lease.
 CASE WHEN sqlc.narg(fence_project_id)::uuid IS NOT NULL THEN EXISTS (
    SELECT 1 FROM agent_runtime_locks r JOIN agents a ON a.id=r.agent_id
    WHERE a.project_id=sqlc.narg(fence_project_id) AND a.id=c.agent_id AND a.state='active'
      AND r.id=c.runtime_lock_id AND r.cancel_requested_at IS NULL AND r.lease_expires_at>statement_timestamp()
 ) ELSE false END::boolean AS runtime_active,
 -- A queued input can be masked by the previous tool continuation until
 -- the current attempt succeeds. Probe under the same agent lock as the fence.
 CASE WHEN sqlc.arg(check_inputs)::boolean THEN EXISTS (
    SELECT 1 FROM agent_inputs i WHERE i.agent_id=c.agent_id AND i.state='received' AND i.input_kind='content'
 ) ELSE false END::boolean AS inputs_waiting
FROM model_call_contexts c JOIN configured_model_revisions r ON r.org_id=c.org_id AND r.id=c.configured_model_revision_id
WHERE c.agent_id=sqlc.arg(agent_id) AND c.id=sqlc.arg(id);

-- name: ReadExecutionModelProvider :one
-- @sqlc-vet-disable model-provider-configs-deleted-at
SELECT p.name,(p.management_kind='cluster'
 AND EXISTS(SELECT 1 FROM org_managed_work_admission w WHERE w.org_id=c.org_id))::boolean AS omnara_credits
FROM model_call_contexts c JOIN configured_model_revisions r ON r.org_id=c.org_id AND r.id=c.configured_model_revision_id
JOIN model_provider_configs p ON p.org_id=r.org_id AND p.id=r.model_provider_config_id
WHERE c.agent_id=sqlc.arg(agent_id) AND c.id=sqlc.arg(id);

-- name: CreateExecutionAttempt :one
-- @sqlc-vet-disable configured-models-deleted-at
-- @sqlc-vet-disable model-provider-configs-deleted-at
-- Pin the revision returned to the worker in the same statement that starts
-- the attempt. A missing revision and an expired lease remain distinct.
WITH revision AS MATERIALIZED (
  SELECT m.current_revision_id,CASE WHEN p.management_kind='cluster' THEN coalesce(w.new_managed_work_allowed,true)
   ELSE true END::boolean AS allowed,c.org_id,root.agent_profile_id AS root_agent_profile_id,
   p.base_url,p.api_variant,
   c.id AS agent_config_id,c.project_id,c.source,c.source_format,c.source_hash,c.created_at AS config_created_at,
   d.configured_model_id,d.compiled_definition,d.effective_definition_hash,
   EXISTS(SELECT 1 FROM budgets b WHERE b.org_id=c.org_id AND (
   (b.project_id IS NULL AND b.agent_profile_id IS NULL AND b.agent_id IS NULL)
   OR (b.project_id=c.project_id AND b.agent_profile_id IS NULL AND b.agent_id IS NULL)
   OR (b.project_id=c.project_id AND b.agent_profile_id=root.agent_profile_id AND b.agent_id IS NULL)
   OR (b.project_id=c.project_id AND b.agent_profile_id IS NULL AND b.agent_id=root.id)))::boolean AS budgeted
  FROM agent_configs c JOIN agents root ON root.project_id=c.project_id AND root.id=sqlc.arg(root_agent_id)
  JOIN agent_config_definitions d ON d.project_id=c.project_id AND d.id=c.definition_id
  JOIN configured_models m ON m.org_id=d.org_id AND m.id=d.configured_model_id
  JOIN model_provider_configs p ON p.org_id=m.org_id AND p.id=m.model_provider_config_id
  LEFT JOIN org_managed_work_admission w ON w.org_id=c.org_id
  WHERE c.project_id=sqlc.arg(project_id) AND c.id=sqlc.arg(config_id)
), created AS (
  INSERT INTO model_call_contexts(org_id,project_id,agent_id,id,turn_id,operation_kind,attempt_number,
   agent_config_id,configured_model_revision_id,input_event_sequence,source_event_sequence_end,runtime_lock_id,
   opening_input_ids,opening_event_sequence,state,created_at)
  SELECT a.org_id,a.project_id,a.id,sqlc.arg(id),sqlc.arg(turn_id),sqlc.arg(operation),sqlc.arg(attempt),
   v.agent_config_id,v.current_revision_id,sqlc.arg(watermark),sqlc.narg(source_end),sqlc.arg(runtime_id),
   sqlc.arg(opening_ids)::uuid[],sqlc.arg(opening_sequence),'started',statement_timestamp()
  FROM revision v JOIN agents a ON a.project_id=v.project_id
  WHERE a.id=sqlc.arg(agent_id)
   AND EXISTS(SELECT 1 FROM agent_runtime_locks r WHERE r.agent_id=a.id AND r.id=sqlc.arg(runtime_id)
   AND r.cancel_requested_at IS NULL AND r.lease_expires_at>statement_timestamp())
  RETURNING created_at
)
SELECT v.current_revision_id,v.allowed,v.org_id,v.root_agent_profile_id,
 r.provider_model_slug,r.pricing,v.base_url,v.api_variant,
 v.agent_config_id,v.project_id,v.source,v.source_format,v.source_hash,v.config_created_at,
 v.configured_model_id,v.compiled_definition,v.effective_definition_hash,v.budgeted,
 created.created_at AS attempt_created_at
FROM revision v
JOIN configured_model_revisions r ON r.org_id=v.org_id AND r.id=v.current_revision_id
LEFT JOIN created ON true;

-- name: ExecutionBudgetReached :one
SELECT CASE WHEN b.agent_id IS NOT NULL THEN 'agent' WHEN b.agent_profile_id IS NOT NULL THEN 'profile'
 WHEN b.project_id IS NOT NULL THEN 'project' ELSE 'org' END::text AS scope,b.interval
FROM budgets b
CROSS JOIN LATERAL budget_interval_cost(b.org_id,b.project_id,b.agent_profile_id,b.agent_id,b.interval) cost
WHERE b.org_id=sqlc.arg(org_id) AND (
 (b.project_id IS NULL AND b.agent_profile_id IS NULL AND b.agent_id IS NULL)
 OR (b.project_id=sqlc.arg(project_id)::uuid AND b.agent_profile_id IS NULL AND b.agent_id IS NULL)
 OR (b.project_id=sqlc.arg(project_id)::uuid AND b.agent_profile_id=sqlc.narg(agent_profile_id)::uuid
  AND b.agent_id IS NULL)
 OR (b.project_id=sqlc.arg(project_id)::uuid AND b.agent_profile_id IS NULL AND b.agent_id=sqlc.arg(root_agent_id)::uuid))
 AND cost.effective_cost_usd>=b.amount_usd
ORDER BY CASE WHEN b.agent_id IS NOT NULL THEN 3 WHEN b.agent_profile_id IS NOT NULL THEN 2
 WHEN b.project_id IS NOT NULL THEN 1 ELSE 0 END,
 CASE b.interval WHEN 'lifetime' THEN 0 WHEN 'month' THEN 1 WHEN 'week' THEN 2 ELSE 3 END
LIMIT 1;

-- name: FinishExecutionAttempt :batchone
WITH finished AS (
UPDATE model_call_contexts c SET state=sqlc.arg(state),recovery_kind=sqlc.narg(recovery),
 retry_at=CASE WHEN sqlc.narg(retry_microseconds)::bigint IS NULL THEN NULL
 ELSE statement_timestamp()+sqlc.narg(retry_microseconds)::bigint*interval '1 microsecond' END,
 api_format=CASE WHEN c.provider_response_id<>'' THEN c.api_format ELSE sqlc.arg(api_format) END,
 api_variant=CASE WHEN c.provider_response_id<>'' THEN c.api_variant ELSE sqlc.arg(api_variant) END,
 provider_request_id=sqlc.arg(request_id),
 provider_response_id=CASE WHEN c.provider_response_id<>'' THEN c.provider_response_id ELSE sqlc.arg(response_id) END,
 error_kind=sqlc.arg(error_kind),error_code=sqlc.arg(error_code),
 error_message=sqlc.arg(error_message),error_details=sqlc.arg(error_details)::jsonb,
 input_tokens_total=sqlc.narg(input_tokens)::integer,uncached_input_tokens=sqlc.narg(uncached_tokens)::integer,
 cache_read_input_tokens=sqlc.narg(cache_read_tokens)::integer,cache_write_input_tokens=sqlc.narg(cache_write_tokens)::integer,
 output_tokens_total=sqlc.narg(output_tokens)::integer,reasoning_output_tokens=sqlc.narg(reasoning_tokens)::integer,
 provider_reported_cost_usd=sqlc.narg(cost)::text::numeric,effective_cost_usd=sqlc.narg(effective_cost)::text::numeric,
 effective_cost_kind=sqlc.narg(effective_cost_kind)::text,
 provider_metadata=sqlc.arg(provider_metadata)::jsonb,
 input_fingerprint=sqlc.narg(input_fingerprint)::text,completed_at=statement_timestamp()
WHERE c.agent_id=sqlc.arg(agent_id) AND c.id=sqlc.arg(id) AND c.state='started' AND c.runtime_lock_id=sqlc.arg(runtime_id)
 AND EXISTS(SELECT 1 FROM agent_runtime_locks r WHERE r.agent_id=c.agent_id
 AND r.id=sqlc.arg(runtime_id) AND r.cancel_requested_at IS NULL AND r.lease_expires_at>statement_timestamp())
RETURNING c.id,c.org_id,c.project_id,c.agent_id,c.configured_model_revision_id,c.created_at,c.effective_cost_usd,
 c.provider_reported_cost_usd,c.input_tokens_total,c.uncached_input_tokens,c.cache_read_input_tokens,
 c.cache_write_input_tokens,c.output_tokens_total,c.reasoning_output_tokens
), pending AS (
INSERT INTO pending_model_costs(model_call_context_id,org_id,project_id,agent_profile_id,agent_id,
 configured_model_revision_id,hour,effective_cost_usd,provider_reported_cost_usd,input_tokens_total,
 uncached_input_tokens,cache_read_input_tokens,cache_write_input_tokens,output_tokens_total,reasoning_output_tokens)
SELECT f.id,f.org_id,f.project_id,root.agent_profile_id,f.agent_id,f.configured_model_revision_id,
 date_trunc('hour',f.created_at,'UTC'),coalesce(f.effective_cost_usd,f.provider_reported_cost_usd),
 f.provider_reported_cost_usd,f.input_tokens_total,f.uncached_input_tokens,f.cache_read_input_tokens,
 f.cache_write_input_tokens,f.output_tokens_total,f.reasoning_output_tokens
FROM finished f JOIN agents agent ON agent.project_id=f.project_id AND agent.id=f.agent_id
JOIN agents root ON root.project_id=agent.project_id AND root.id=agent.root_agent_id
WHERE num_nonnulls(f.input_tokens_total,f.uncached_input_tokens,f.cache_read_input_tokens,
 f.cache_write_input_tokens,f.output_tokens_total,f.reasoning_output_tokens,f.provider_reported_cost_usd)>0
)
SELECT count(*)::bigint FROM finished;

-- name: LatestExecutionAttempt :one
SELECT id FROM model_call_contexts WHERE agent_id=sqlc.arg(agent_id) AND operation_kind=sqlc.arg(operation)
 AND input_event_sequence=sqlc.arg(watermark)
 AND source_event_sequence_end IS NOT DISTINCT FROM sqlc.narg(source_end)::bigint
ORDER BY attempt_number DESC LIMIT 1;

-- name: ExecutionCompactionBoundary :one
SELECT coalesce((SELECT summarized_through_event_sequence FROM context_checkpoints
 WHERE agent_id=sqlc.arg(agent_id) AND summarized_through_event_sequence<=sqlc.arg(watermark)
 ORDER BY summarized_through_event_sequence DESC LIMIT 1),0)::bigint AS summarized_through;

-- name: LatestExecutionFrontierContext :one
SELECT id FROM model_call_contexts
WHERE agent_id=sqlc.arg(agent_id) AND operation_kind=sqlc.arg(operation)
 AND input_event_sequence=sqlc.arg(watermark)
ORDER BY source_event_sequence_end ASC,attempt_number DESC LIMIT 1;

-- name: WriteExecutionRecoveredUsage :one
WITH recovered AS (
UPDATE model_call_contexts c SET provider_reported_cost_usd=sqlc.narg(cost)::text::numeric,
 input_tokens_total=sqlc.narg(input_tokens)::integer,uncached_input_tokens=sqlc.narg(uncached_tokens)::integer,
 cache_read_input_tokens=sqlc.narg(cache_read_tokens)::integer,cache_write_input_tokens=sqlc.narg(cache_write_tokens)::integer,
 output_tokens_total=sqlc.narg(output_tokens)::integer,reasoning_output_tokens=sqlc.narg(reasoning_tokens)::integer,
 effective_cost_usd=sqlc.narg(effective_cost)::text::numeric,effective_cost_kind=sqlc.narg(effective_cost_kind)::text
WHERE c.agent_id=sqlc.arg(agent_id) AND c.id=sqlc.arg(id) AND c.state IN ('failed','canceled')
 AND c.provider_response_id=sqlc.arg(response_id) AND c.provider_reported_cost_usd IS NULL
 AND num_nonnulls(c.input_tokens_total,c.uncached_input_tokens,c.cache_read_input_tokens,
 c.cache_write_input_tokens,c.output_tokens_total,c.reasoning_output_tokens)=0
RETURNING c.id,c.org_id,c.project_id,c.agent_id,c.configured_model_revision_id,c.created_at,c.effective_cost_usd,
 c.provider_reported_cost_usd,c.input_tokens_total,c.uncached_input_tokens,c.cache_read_input_tokens,
 c.cache_write_input_tokens,c.output_tokens_total,c.reasoning_output_tokens
), pending AS (
INSERT INTO pending_model_costs(model_call_context_id,org_id,project_id,agent_profile_id,agent_id,
 configured_model_revision_id,hour,effective_cost_usd,provider_reported_cost_usd,input_tokens_total,
 uncached_input_tokens,cache_read_input_tokens,cache_write_input_tokens,output_tokens_total,reasoning_output_tokens)
SELECT r.id,r.org_id,r.project_id,root.agent_profile_id,r.agent_id,r.configured_model_revision_id,
 date_trunc('hour',r.created_at,'UTC'),coalesce(r.effective_cost_usd,r.provider_reported_cost_usd),
 r.provider_reported_cost_usd,r.input_tokens_total,r.uncached_input_tokens,r.cache_read_input_tokens,
 r.cache_write_input_tokens,r.output_tokens_total,r.reasoning_output_tokens
FROM recovered r JOIN agents agent ON agent.project_id=r.project_id AND agent.id=r.agent_id
JOIN agents root ON root.project_id=agent.project_id AND root.id=agent.root_agent_id
)
SELECT count(*)::bigint FROM recovered;
