-- name: GetProcessExecutionConfig :one
-- @sqlc-vet-disable machines-deleted-at
-- @sqlc-vet-disable machine-pools-deleted-at
-- Binding attachment governs liveness; machine env still resolves during teardown.
SELECT binding.id AS binding_id,
       binding.org_id,
       binding.project_id,
       binding.machine_id,
       binding.cwd AS binding_cwd,
       binding.env_overlay AS binding_env_overlay,
       binding.secret_env_overlay AS binding_secret_env_overlay,
       machine.cwd AS machine_cwd,
       machine.env AS machine_env,
       machine.secret_env AS machine_secret_env,
       CASE
           WHEN machine.source_kind = 'pool' AND pool.management_kind = 'cluster'
               THEN COALESCE(admission.new_managed_work_allowed, true)
           ELSE true
       END AS new_managed_work_allowed
FROM agent_machine_bindings binding
JOIN machines machine ON machine.org_id = binding.org_id
  AND machine.id = binding.machine_id
LEFT JOIN machine_pools pool ON pool.org_id = machine.org_id
  AND pool.id = machine.machine_pool_id
LEFT JOIN org_managed_work_admission admission ON admission.org_id = binding.org_id
WHERE binding.project_id = sqlc.arg(project_id)
  AND binding.agent_id = sqlc.arg(agent_id)
  AND binding.id = sqlc.arg(agent_machine_binding_id);

-- name: InsertProcess :one
WITH target_agent AS MATERIALIZED (
  SELECT agent.org_id, agent.project_id, agent.id
  FROM agents agent
  WHERE agent.project_id = sqlc.arg(project_id)
    AND agent.id = sqlc.arg(agent_id)
),
live_runtime AS MATERIALIZED (
  SELECT agent.project_id, runtime_lock.agent_id, runtime_lock.id
  FROM agent_runtime_locks runtime_lock
  JOIN agents agent ON agent.id = runtime_lock.agent_id
  WHERE agent.project_id = sqlc.arg(project_id)
    AND runtime_lock.agent_id = sqlc.arg(agent_id)
    AND runtime_lock.id = sqlc.arg(runtime_lock_id)
    AND runtime_lock.cancel_requested_at IS NULL
    AND runtime_lock.lease_expires_at > statement_timestamp()
),
bound_machine AS MATERIALIZED (
  SELECT binding.machine_id
  FROM agent_machine_bindings binding
  WHERE binding.project_id = sqlc.arg(project_id)
    AND binding.agent_id = sqlc.arg(agent_id)
    AND binding.id = sqlc.arg(agent_machine_binding_id)
    AND binding.state = 'attached'
),
reachable_machine AS MATERIALIZED (
  SELECT bound.machine_id
  FROM bound_machine bound
  JOIN machine_connection_states connection ON connection.org_id = (SELECT org_id FROM target_agent)
    AND connection.machine_id = bound.machine_id
  WHERE connection.connection_state IN ('online', 'asleep')
)
INSERT INTO processes(org_id, project_id, agent_id, tool_call_id, runtime_lock_id, agent_machine_binding_id, machine_id, execution_granted_at, execution_spec, cwd, env, secret_env, timeout_seconds, initial_wait_ms, state, state_changed_at, created_at, updated_at)
SELECT agent.org_id, agent.project_id, agent.id, tool_call.id, runtime_lock.id, binding.id, binding.machine_id, NULL, sqlc.arg(execution_spec), sqlc.arg(cwd), sqlc.arg(env)::jsonb, sqlc.arg(secret_env)::jsonb, sqlc.arg(timeout_seconds), sqlc.arg(initial_wait_ms), 'queued', statement_timestamp(), statement_timestamp(), statement_timestamp()
FROM target_agent agent
JOIN live_runtime runtime_lock ON runtime_lock.project_id = agent.project_id
  AND runtime_lock.agent_id = agent.id
JOIN tool_calls tool_call ON tool_call.agent_id = agent.id
  AND tool_call.id = sqlc.arg(tool_call_id)
  AND tool_call.caller = 'model'
JOIN agent_machine_bindings binding ON binding.project_id = agent.project_id
  AND binding.agent_id = agent.id
  AND binding.id = sqlc.arg(agent_machine_binding_id)
  AND binding.state = 'attached'
JOIN project_machine_grants pmgrant ON pmgrant.project_id = binding.project_id
  AND pmgrant.machine_id = binding.machine_id
JOIN reachable_machine ON true
ON CONFLICT (agent_id, tool_call_id) DO NOTHING
RETURNING id, org_id, project_id, agent_id, tool_call_id, runtime_lock_id, agent_machine_binding_id, machine_id, execution_granted_at, cwd, env, secret_env, timeout_seconds, initial_wait_ms, default_output_cursor, state, state_reason_code, state_reason_message, source_started_at, source_ended_at, state_changed_at, exit_code, exit_signal, created_at, updated_at, last_activity_at, execution_spec, exit_notice_decided, supervisor_daemon_version;

-- name: CountNonTerminalProcessesForAgent :one
SELECT count(*)::bigint
FROM processes
WHERE project_id = sqlc.arg(project_id)
  AND agent_id = sqlc.arg(agent_id)
  AND state IN ('queued', 'starting', 'running');

-- name: GetProcess :one
SELECT id, org_id, project_id, agent_id, tool_call_id, runtime_lock_id, agent_machine_binding_id, machine_id, execution_granted_at, cwd, env, secret_env, timeout_seconds, initial_wait_ms, default_output_cursor, state, state_reason_code, state_reason_message, source_started_at, source_ended_at, state_changed_at, exit_code, exit_signal, created_at, updated_at, last_activity_at, execution_spec, exit_notice_decided, supervisor_daemon_version
FROM processes
WHERE project_id = sqlc.arg(project_id)
  AND agent_id = sqlc.arg(agent_id)
  AND id = sqlc.arg(id);

-- name: GetProcessForUpdate :one
SELECT id, org_id, project_id, agent_id, tool_call_id, runtime_lock_id, agent_machine_binding_id, machine_id, execution_granted_at, cwd, env, secret_env, timeout_seconds, initial_wait_ms, default_output_cursor, state, state_reason_code, state_reason_message, source_started_at, source_ended_at, state_changed_at, exit_code, exit_signal, created_at, updated_at, last_activity_at, execution_spec, exit_notice_decided, supervisor_daemon_version
FROM processes
WHERE project_id = sqlc.arg(project_id)
  AND agent_id = sqlc.arg(agent_id)
  AND id = sqlc.arg(id)
FOR UPDATE;

-- name: LockProcessForActionCreation :one
SELECT default_output_cursor
FROM processes
WHERE project_id = sqlc.arg(project_id)
  AND agent_id = sqlc.arg(agent_id)
  AND id = sqlc.arg(id)
FOR UPDATE;

-- name: AdvanceProcessDefaultOutputCursor :execrows
UPDATE processes
SET default_output_cursor = GREATEST(
      default_output_cursor,
      sqlc.arg(next_cursor)::bigint
    )
WHERE project_id = sqlc.arg(project_id)
  AND agent_id = sqlc.arg(agent_id)
  AND id = sqlc.arg(id);

-- name: GetProcessByMachine :one
SELECT id, org_id, project_id, agent_id, tool_call_id, runtime_lock_id, agent_machine_binding_id, machine_id, execution_granted_at, cwd, env, secret_env, timeout_seconds, initial_wait_ms, default_output_cursor, state, state_reason_code, state_reason_message, source_started_at, source_ended_at, state_changed_at, exit_code, exit_signal, created_at, updated_at, last_activity_at, execution_spec, exit_notice_decided, supervisor_daemon_version
FROM processes
WHERE org_id = sqlc.arg(org_id)
  AND machine_id = sqlc.arg(machine_id)
  AND id = sqlc.arg(id);

-- name: ListProcessesForMachineReconciliation :many
SELECT process.id, process.org_id, process.project_id, process.agent_id, process.tool_call_id, process.runtime_lock_id, process.agent_machine_binding_id, process.machine_id, process.execution_granted_at, process.cwd, process.env, process.secret_env, process.timeout_seconds, process.initial_wait_ms, process.default_output_cursor, process.state, process.state_reason_code, process.state_reason_message, process.source_started_at, process.source_ended_at, process.state_changed_at, process.exit_code, process.exit_signal, process.created_at, process.updated_at, process.last_activity_at, process.execution_spec, process.exit_notice_decided, process.supervisor_daemon_version
FROM processes process
WHERE process.org_id = sqlc.arg(org_id)
  AND process.machine_id = sqlc.arg(machine_id)
  AND (
    process.state IN ('starting', 'running')
    OR EXISTS (
      SELECT 1
      FROM process_actions action
      WHERE action.project_id = process.project_id
        AND action.agent_id = process.agent_id
        AND action.process_id = process.id
        AND action.state IN ('queued', 'accepted')
    )
  );

-- name: GetProcessByToolCall :one
SELECT id, org_id, project_id, agent_id, tool_call_id, runtime_lock_id, agent_machine_binding_id, machine_id, execution_granted_at, cwd, env, secret_env, timeout_seconds, initial_wait_ms, default_output_cursor, state, state_reason_code, state_reason_message, source_started_at, source_ended_at, state_changed_at, exit_code, exit_signal, created_at, updated_at, last_activity_at, execution_spec, exit_notice_decided, supervisor_daemon_version
FROM processes
WHERE project_id = sqlc.arg(project_id)
  AND agent_id = sqlc.arg(agent_id)
  AND tool_call_id = sqlc.arg(tool_call_id);

-- name: CancelUnresolvedProcessesForAgentTurn :many
UPDATE processes process
SET state = CASE
      WHEN process.state = 'queued' THEN 'failed'
      ELSE 'unknown'
    END,
    state_reason_code = CASE
      WHEN process.state = 'queued' THEN 'agent_canceled_before_grant'
      ELSE 'agent_canceled_after_grant'
    END,
    state_reason_message = CASE
      WHEN process.state = 'queued' THEN 'agent was canceled before process execution was granted'
      ELSE 'agent was canceled after process execution was granted'
    END,
    state_changed_at = statement_timestamp(),
    last_activity_at = CASE
      WHEN process.state IN ('starting', 'running') THEN statement_timestamp()
      ELSE process.last_activity_at
    END,
    updated_at = statement_timestamp()
FROM tool_call_read_projection tool_call
WHERE process.project_id = sqlc.arg(project_id)
  AND process.agent_id = sqlc.arg(agent_id)
  AND process.state IN ('queued', 'starting', 'running')
  AND process.tool_call_id = tool_call.id
  AND tool_call.project_id = process.project_id
  AND tool_call.agent_id = process.agent_id
  AND tool_call.state = 'waiting'
  AND tool_call.turn_id = sqlc.arg(turn_id)
RETURNING process.id, process.org_id, process.machine_id, process.state;

-- name: MarkProcessStarted :one
UPDATE processes process
SET state = 'running',
    source_started_at = coalesce(source_started_at, sqlc.arg(source_started_at)::timestamptz),
    state_changed_at = CASE
      WHEN state = 'starting' THEN statement_timestamp()
      ELSE state_changed_at
    END,
    updated_at = CASE
      WHEN state = 'starting' OR source_started_at IS NULL THEN statement_timestamp()
      ELSE updated_at
    END,
    last_activity_at = CASE
      WHEN state = 'starting' OR source_started_at IS NULL THEN statement_timestamp()
      ELSE last_activity_at
    END
WHERE process.project_id = sqlc.arg(project_id)
  AND process.agent_id = sqlc.arg(agent_id)
  AND process.id = sqlc.arg(id)
  AND process.machine_id = sqlc.arg(machine_id)
  AND process.state IN ('starting', 'running')
RETURNING process.id, process.org_id, process.project_id, process.agent_id, process.tool_call_id, process.runtime_lock_id, process.agent_machine_binding_id, process.machine_id, process.execution_granted_at, process.cwd, process.env, process.secret_env, process.timeout_seconds, process.initial_wait_ms, process.default_output_cursor, process.state, process.state_reason_code, process.state_reason_message, process.source_started_at, process.source_ended_at, process.state_changed_at, process.exit_code, process.exit_signal, process.created_at, process.updated_at, process.last_activity_at, process.execution_spec, process.exit_notice_decided, process.supervisor_daemon_version;

-- name: CompleteProcess :one
UPDATE processes
SET state = sqlc.arg(state),
    source_ended_at = sqlc.arg(source_ended_at)::timestamptz,
    exit_code = sqlc.narg(exit_code),
    exit_signal = sqlc.arg(exit_signal),
    state_reason_code = sqlc.narg(state_reason_code),
    state_reason_message = sqlc.arg(state_reason_message),
    state_changed_at = statement_timestamp(),
    last_activity_at = statement_timestamp(),
    updated_at = statement_timestamp()
WHERE project_id = sqlc.arg(project_id)
  AND agent_id = sqlc.arg(agent_id)
  AND id = sqlc.arg(id)
  AND runtime_lock_id = sqlc.arg(runtime_lock_id)
  AND state IN ('starting', 'running')
RETURNING id, org_id, project_id, agent_id, tool_call_id, runtime_lock_id, agent_machine_binding_id, machine_id, execution_granted_at, cwd, env, secret_env, timeout_seconds, initial_wait_ms, default_output_cursor, state, state_reason_code, state_reason_message, source_started_at, source_ended_at, state_changed_at, exit_code, exit_signal, created_at, updated_at, last_activity_at, execution_spec, exit_notice_decided, supervisor_daemon_version;

-- name: CompleteDaemonObservedProcess :one
UPDATE processes process
SET state = sqlc.arg(state),
    source_started_at = coalesce(source_started_at, sqlc.narg(source_started_at)::timestamptz),
    source_ended_at = CASE
      WHEN sqlc.arg(storage_exhausted)::boolean
        AND process.source_started_at IS NOT NULL
        AND sqlc.narg(source_ended_at)::timestamptz IS NULL
      THEN greatest(process.source_started_at, statement_timestamp())
      WHEN sqlc.narg(source_ended_at)::timestamptz IS NULL THEN NULL
      ELSE greatest(process.source_started_at, sqlc.narg(source_ended_at)::timestamptz)
    END,
    exit_code = sqlc.narg(exit_code),
    exit_signal = sqlc.arg(exit_signal),
    state_reason_code = sqlc.narg(state_reason_code),
    state_reason_message = sqlc.arg(state_reason_message),
    state_changed_at = statement_timestamp(),
    last_activity_at = statement_timestamp(),
    updated_at = statement_timestamp()
WHERE process.project_id = sqlc.arg(project_id)
  AND process.agent_id = sqlc.arg(agent_id)
  AND process.id = sqlc.arg(id)
  AND process.machine_id = sqlc.arg(machine_id)
  AND (
    process.state IN ('starting', 'running')
    OR (
      sqlc.arg(storage_exhausted)::boolean
      AND process.state = 'queued'
      AND process.execution_granted_at IS NULL
    )
  )
  AND sqlc.arg(state)::text IN ('exited', 'failed', 'killed', 'unknown')
  AND (sqlc.arg(state)::text <> 'exited' OR sqlc.narg(exit_code)::integer IS NOT NULL)
  AND (sqlc.arg(state)::text IN ('exited', 'failed') OR sqlc.narg(exit_code)::integer IS NULL)
  AND (sqlc.arg(state)::text <> 'failed' OR sqlc.narg(state_reason_code)::text IS NOT NULL)
  AND (sqlc.arg(state)::text <> 'unknown' OR sqlc.narg(state_reason_code)::text IS NOT NULL)
  AND (
    sqlc.narg(source_started_at)::timestamptz IS NULL
    OR process.source_started_at IS NULL
    OR process.source_started_at = sqlc.narg(source_started_at)::timestamptz
  )
  AND (
    sqlc.narg(source_ended_at)::timestamptz IS NULL
    OR coalesce(process.source_started_at, sqlc.narg(source_started_at)::timestamptz) IS NULL
    OR sqlc.arg(storage_exhausted)::boolean
    OR sqlc.narg(source_ended_at)::timestamptz >= coalesce(process.source_started_at, sqlc.narg(source_started_at)::timestamptz)
  )
  AND (
    sqlc.arg(state)::text NOT IN ('exited', 'killed')
    OR sqlc.narg(source_ended_at)::timestamptz IS NOT NULL
  )
  AND (
    sqlc.arg(state)::text <> 'failed'
    OR sqlc.arg(storage_exhausted)::boolean
    OR coalesce(process.source_started_at, sqlc.narg(source_started_at)::timestamptz) IS NULL
    OR sqlc.narg(source_ended_at)::timestamptz IS NOT NULL
  )
RETURNING process.id, process.org_id, process.project_id, process.agent_id, process.tool_call_id, process.runtime_lock_id, process.agent_machine_binding_id, process.machine_id, process.execution_granted_at, process.cwd, process.env, process.secret_env, process.timeout_seconds, process.initial_wait_ms, process.default_output_cursor, process.state, process.state_reason_code, process.state_reason_message, process.source_started_at, process.source_ended_at, process.state_changed_at, process.exit_code, process.exit_signal, process.created_at, process.updated_at, process.last_activity_at, process.execution_spec, process.exit_notice_decided, process.supervisor_daemon_version;

-- name: FailProcessBeforeExecution :one
UPDATE processes process
SET state = 'failed',
    state_reason_code = sqlc.narg(state_reason_code),
    state_reason_message = sqlc.arg(state_reason_message),
    state_changed_at = statement_timestamp(),
    last_activity_at = statement_timestamp(),
    updated_at = statement_timestamp()
WHERE process.org_id = sqlc.arg(org_id)
  AND process.machine_id = sqlc.arg(machine_id)
  AND process.id = sqlc.arg(id)
  AND process.state = 'starting'
  AND process.source_started_at IS NULL
RETURNING process.id, process.org_id, process.project_id, process.agent_id, process.tool_call_id, process.runtime_lock_id, process.agent_machine_binding_id, process.machine_id, process.execution_granted_at, process.cwd, process.env, process.secret_env, process.timeout_seconds, process.initial_wait_ms, process.default_output_cursor, process.state, process.state_reason_code, process.state_reason_message, process.source_started_at, process.source_ended_at, process.state_changed_at, process.exit_code, process.exit_signal, process.created_at, process.updated_at, process.last_activity_at, process.execution_spec, process.exit_notice_decided, process.supervisor_daemon_version;

-- name: ListDaemonProcessOffers :many
SELECT process.id, process.org_id, process.project_id, process.agent_id, process.tool_call_id, process.runtime_lock_id, process.agent_machine_binding_id, process.machine_id, process.execution_granted_at, process.cwd, process.env, process.secret_env, process.timeout_seconds, process.initial_wait_ms, process.default_output_cursor, process.state, process.state_reason_code, process.state_reason_message, process.source_started_at, process.source_ended_at, process.state_changed_at, process.exit_code, process.exit_signal, process.created_at, process.updated_at, process.last_activity_at, process.execution_spec, process.exit_notice_decided, process.supervisor_daemon_version,
       coalesce((CASE WHEN process.execution_spec->>'kind' = 'shell' THEN (
         SELECT definition.compiled_definition->'git_credentials'->>'integration_id'
         FROM tool_calls tool_call
         JOIN model_outputs output ON output.agent_id = tool_call.agent_id
           AND output.id = tool_call.model_output_id
         JOIN model_call_contexts context ON context.agent_id = output.agent_id
           AND context.id = output.model_call_context_id
         JOIN agent_configs config ON config.project_id = context.project_id
           AND config.id = context.agent_config_id
         JOIN agent_config_definitions definition ON definition.project_id = config.project_id
           AND definition.id = config.definition_id
         WHERE tool_call.agent_id = process.agent_id AND tool_call.id = process.tool_call_id
       ) END)::uuid, '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS git_credentials_integration_id,
       coalesce(process.execution_spec->>'kind' = 'shell' AND (
         SELECT definition.compiled_definition->'code_mode'->>'enabled' = 'true'
         FROM tool_calls tool_call
         JOIN model_outputs output ON output.agent_id = tool_call.agent_id
           AND output.id = tool_call.model_output_id
         JOIN model_call_contexts context ON context.agent_id = output.agent_id
           AND context.id = output.model_call_context_id
         JOIN agent_configs config ON config.project_id = context.project_id
           AND config.id = context.agent_config_id
         JOIN agent_config_definitions definition ON definition.project_id = config.project_id
           AND definition.id = config.definition_id
         WHERE tool_call.agent_id = process.agent_id AND tool_call.id = process.tool_call_id
       ), false)::boolean AS programmatic_tool_calls
FROM processes process
WHERE process.org_id = sqlc.arg(org_id)
  AND process.machine_id = sqlc.arg(machine_id)
  AND process.state = 'queued'
  AND process.created_at > statement_timestamp() - (sqlc.arg(queue_timeout_seconds)::int * interval '1 second')
  AND EXISTS (
    SELECT 1 FROM online_daemon_runtimes runtime
    WHERE runtime.id = sqlc.arg(daemon_runtime_id)::uuid
      AND runtime.org_id = process.org_id
      AND runtime.machine_id = process.machine_id
      AND runtime.daemon_token_id = sqlc.arg(daemon_token_id)::uuid
  )
  AND EXISTS (
    SELECT 1 FROM agent_machine_bindings binding
    JOIN project_machine_grants pmgrant ON pmgrant.project_id = binding.project_id
      AND pmgrant.machine_id = binding.machine_id
    WHERE binding.project_id = process.project_id
      AND binding.agent_id = process.agent_id
      AND binding.id = process.agent_machine_binding_id
      AND binding.machine_id = process.machine_id
      AND binding.state = 'attached'
  )
ORDER BY process.created_at, process.id
LIMIT sqlc.arg(limit_count);

-- name: LockDaemonProcessForAccept :one
SELECT process.id
FROM processes process
WHERE process.org_id = sqlc.arg(org_id)
  AND process.machine_id = sqlc.arg(machine_id)
  AND process.id = sqlc.arg(process_id)
FOR UPDATE;

-- name: AcceptDaemonProcess :one
WITH runtime AS MATERIALIZED (
  SELECT runtime.org_id, runtime.machine_id, registered.daemon_version
  FROM online_daemon_runtimes runtime
  JOIN daemon_runtimes registered ON registered.org_id = runtime.org_id
    AND registered.id = runtime.id
  WHERE runtime.id = sqlc.arg(daemon_runtime_id)::uuid
    AND runtime.org_id = sqlc.arg(org_id)
    AND runtime.machine_id = sqlc.arg(machine_id)
    AND runtime.daemon_token_id = sqlc.arg(daemon_token_id)::uuid
)
UPDATE processes process
SET execution_granted_at = statement_timestamp(),
    supervisor_daemon_version = runtime.daemon_version,
    state = 'starting',
    state_changed_at = statement_timestamp(),
    last_activity_at = statement_timestamp(),
    updated_at = statement_timestamp()
FROM runtime
WHERE process.org_id = runtime.org_id
  AND process.machine_id = runtime.machine_id
  AND process.id = sqlc.arg(process_id)
  AND process.state = 'queued'
  AND process.created_at > statement_timestamp() - (sqlc.arg(queue_timeout_seconds)::int * interval '1 second')
  AND EXISTS (
    SELECT 1
    FROM agent_machine_bindings binding
    JOIN project_machine_grants pmgrant ON pmgrant.project_id = binding.project_id
      AND pmgrant.machine_id = binding.machine_id
    WHERE binding.project_id = process.project_id
      AND binding.agent_id = process.agent_id
      AND binding.id = process.agent_machine_binding_id
      AND binding.machine_id = process.machine_id
      AND binding.state = 'attached'
  )
RETURNING process.id, process.org_id, process.project_id, process.agent_id, process.tool_call_id, process.runtime_lock_id, process.agent_machine_binding_id, process.machine_id, process.execution_granted_at, process.cwd, process.timeout_seconds, process.initial_wait_ms, process.default_output_cursor, process.state, process.state_reason_code, process.state_reason_message, process.source_started_at, process.source_ended_at, process.state_changed_at, process.exit_code, process.exit_signal, process.created_at, process.updated_at, process.execution_spec;

-- name: GetDaemonProcessForProjectReport :one
SELECT processes.id, processes.org_id, processes.project_id, processes.agent_id, processes.tool_call_id, processes.runtime_lock_id, processes.agent_machine_binding_id, processes.machine_id, processes.execution_granted_at, processes.cwd, processes.env, processes.secret_env, processes.timeout_seconds, processes.initial_wait_ms, processes.default_output_cursor, processes.state, processes.state_reason_code, processes.state_reason_message, processes.source_started_at, processes.source_ended_at, processes.state_changed_at, processes.exit_code, processes.exit_signal, processes.created_at, processes.updated_at, processes.last_activity_at, processes.execution_spec, processes.exit_notice_decided, processes.supervisor_daemon_version
FROM processes
WHERE processes.project_id = sqlc.arg(project_id)
  AND processes.machine_id = sqlc.arg(machine_id)
  AND processes.id = sqlc.arg(id);

-- name: GetDaemonProcessForMachineReport :one
SELECT process.id, process.org_id, process.project_id, process.agent_id, process.tool_call_id, process.runtime_lock_id, process.agent_machine_binding_id, process.machine_id, process.execution_granted_at, process.cwd, process.env, process.secret_env, process.timeout_seconds, process.initial_wait_ms, process.default_output_cursor, process.state, process.state_reason_code, process.state_reason_message, process.source_started_at, process.source_ended_at, process.state_changed_at, process.exit_code, process.exit_signal, process.created_at, process.updated_at, process.last_activity_at, process.execution_spec, process.exit_notice_decided, process.supervisor_daemon_version
FROM processes process
JOIN reportable_daemon_runtimes runtime ON runtime.org_id = process.org_id
  AND runtime.machine_id = process.machine_id
WHERE process.org_id = sqlc.arg(org_id)
  AND process.machine_id = sqlc.arg(machine_id)
  AND runtime.id = sqlc.arg(daemon_runtime_id)
  AND runtime.daemon_token_id = sqlc.arg(daemon_token_id)
  AND process.id = sqlc.arg(id);

-- name: GetDaemonGitCredentialsScope :one
WITH scoped_process AS MATERIALIZED (
  -- Read the process by its key alone, then check its state below: a state filter here lets
  -- the planner pick a partial index ordered by created_at and scan every live process.
  SELECT candidate.org_id, candidate.project_id, candidate.agent_id, candidate.id, candidate.tool_call_id,
         candidate.agent_machine_binding_id, candidate.machine_id, candidate.execution_spec,
         candidate.execution_granted_at, candidate.state
  FROM processes candidate
  WHERE candidate.id = sqlc.arg(process_id)
), scope AS MATERIALIZED (
  SELECT process.project_id, process.agent_id, process.tool_call_id, agent.current_config_id
  FROM scoped_process process
  JOIN orgs org ON org.id = process.org_id AND org.deleted_at IS NULL
  JOIN projects project ON project.org_id = process.org_id AND project.id = process.project_id
    AND project.deleted_at IS NULL
  JOIN machines machine ON machine.org_id = process.org_id AND machine.id = process.machine_id
    AND machine.deleted_at IS NULL AND machine.lifecycle_state = 'active'
  JOIN agents agent ON agent.org_id = process.org_id AND agent.project_id = process.project_id
    AND agent.id = process.agent_id AND agent.state = 'active'
  JOIN agent_machine_bindings binding ON binding.org_id = process.org_id
    AND binding.project_id = process.project_id AND binding.agent_id = process.agent_id
    AND binding.id = process.agent_machine_binding_id AND binding.machine_id = process.machine_id
    AND binding.state = 'attached'
  JOIN project_machine_grants pmgrant ON pmgrant.org_id = process.org_id
    AND pmgrant.project_id = process.project_id AND pmgrant.machine_id = process.machine_id
  WHERE process.org_id = sqlc.arg(org_id)::uuid
    AND process.machine_id = sqlc.arg(machine_id)::uuid
    AND process.execution_spec->>'kind' = 'shell'
    AND process.execution_granted_at IS NOT NULL
    AND process.state IN ('starting', 'running')
), source AS MATERIALIZED (
  SELECT scope.project_id, scope.agent_id, scope.current_config_id,
         context.agent_config_id AS original_config_id
  FROM scope
  JOIN tool_calls tool_call ON tool_call.agent_id = scope.agent_id AND tool_call.id = scope.tool_call_id
  JOIN model_outputs output ON output.agent_id = tool_call.agent_id AND output.id = tool_call.model_output_id
  JOIN model_call_contexts context ON context.agent_id = output.agent_id
    AND context.id = output.model_call_context_id
  WHERE EXISTS (
    SELECT 1
    FROM agent_events source_event
    WHERE source_event.agent_id = output.agent_id
      AND source_event.model_output_id = output.id
      AND source_event.event_kind = 'model_output'
  )
)
SELECT source.project_id, source.agent_id,
       (original_definition.compiled_definition->'git_credentials')::jsonb AS git_credentials
FROM source
JOIN agent_configs original_config ON original_config.project_id = source.project_id
  AND original_config.id = source.original_config_id
JOIN agent_config_definitions original_definition ON original_definition.project_id = original_config.project_id
  AND original_definition.id = original_config.definition_id
-- Credentials are scoped only while the agent's current config still grants them. Each
-- step of the current config lookup is a key probe.
WHERE original_definition.compiled_definition->'git_credentials' = (
  SELECT current_definition.compiled_definition->'git_credentials'
  FROM agent_config_definitions current_definition
  WHERE current_definition.project_id = source.project_id
    AND current_definition.id = (
      SELECT current_config.definition_id
      FROM agent_configs current_config
      WHERE current_config.project_id = source.project_id
        AND current_config.id = source.current_config_id
    )
);

-- name: GetDaemonProgramToolScope :one
WITH scoped_process AS MATERIALIZED (
  -- Read the process by its key alone, then check its state below: a state filter here lets
  -- the planner pick a partial index ordered by created_at and scan every live process.
  SELECT candidate.org_id, candidate.project_id, candidate.agent_id, candidate.id, candidate.tool_call_id,
         candidate.agent_machine_binding_id, candidate.machine_id, candidate.execution_spec,
         candidate.execution_granted_at, candidate.state
  FROM processes candidate
  WHERE candidate.id = sqlc.arg(process_id)
)
SELECT process.project_id, process.agent_id, process.id AS process_id, agent.current_config_id AS agent_config_id,
  coalesce((
    SELECT current_definition.compiled_definition->'code_mode'->>'enabled' = 'true'
    FROM agent_config_definitions current_definition
    WHERE current_definition.project_id = agent.project_id
      AND current_definition.id = (
        SELECT current_config.definition_id
        FROM agent_configs current_config
        WHERE current_config.project_id = agent.project_id
          AND current_config.id = agent.current_config_id
      )
  ), false)::boolean AS code_mode_enabled
FROM scoped_process process
JOIN orgs org ON org.id = process.org_id AND org.deleted_at IS NULL
JOIN projects project ON project.org_id = process.org_id AND project.id = process.project_id
  AND project.deleted_at IS NULL
JOIN machines machine ON machine.org_id = process.org_id AND machine.id = process.machine_id
  AND machine.deleted_at IS NULL AND machine.lifecycle_state = 'active'
JOIN agents agent ON agent.org_id = process.org_id AND agent.project_id = process.project_id
  AND agent.id = process.agent_id AND agent.state = 'active'
JOIN agent_machine_bindings binding ON binding.org_id = process.org_id
  AND binding.project_id = process.project_id AND binding.agent_id = process.agent_id
  AND binding.id = process.agent_machine_binding_id AND binding.machine_id = process.machine_id
  AND binding.state = 'attached'
JOIN project_machine_grants pmgrant ON pmgrant.org_id = process.org_id
  AND pmgrant.project_id = process.project_id AND pmgrant.machine_id = process.machine_id
JOIN tool_calls tool_call ON tool_call.agent_id = process.agent_id AND tool_call.id = process.tool_call_id
JOIN model_outputs output ON output.agent_id = tool_call.agent_id AND output.id = tool_call.model_output_id
JOIN model_call_contexts context ON context.agent_id = output.agent_id
  AND context.id = output.model_call_context_id
JOIN agent_configs original_config ON original_config.project_id = process.project_id
  AND original_config.id = context.agent_config_id
JOIN agent_config_definitions original_definition ON original_definition.project_id = original_config.project_id
  AND original_definition.id = original_config.definition_id
WHERE process.org_id = sqlc.arg(org_id)::uuid
  AND process.machine_id = sqlc.arg(machine_id)::uuid
  AND process.execution_spec->>'kind' = 'shell'
  AND process.execution_granted_at IS NOT NULL
  AND process.state IN ('starting', 'running')
  AND original_definition.compiled_definition->'code_mode'->>'enabled' = 'true';

-- name: GetDaemonFileProcessScope :one
SELECT process.project_id, process.agent_id, process.tool_call_id, process.execution_spec
FROM processes process
WHERE process.org_id = sqlc.arg(org_id)
  AND process.machine_id = sqlc.arg(machine_id)
  AND process.id = sqlc.arg(process_id)
  AND process.execution_granted_at IS NOT NULL
  AND process.state IN ('starting', 'running');

-- name: MarkActiveProcessUnknownByMachine :one
UPDATE processes
SET state = 'unknown',
    state_reason_code = sqlc.arg(state_reason_code),
    state_reason_message = sqlc.arg(state_reason_message),
    state_changed_at = statement_timestamp(),
    last_activity_at = statement_timestamp(),
    updated_at = statement_timestamp()
WHERE org_id = sqlc.arg(org_id)
  AND machine_id = sqlc.arg(machine_id)
  AND id = sqlc.arg(id)
  AND state IN ('starting', 'running')
RETURNING id, org_id, project_id, agent_id, tool_call_id, runtime_lock_id, agent_machine_binding_id, machine_id, execution_granted_at, cwd, env, secret_env, timeout_seconds, initial_wait_ms, default_output_cursor, state, state_reason_code, state_reason_message, source_started_at, source_ended_at, state_changed_at, exit_code, exit_signal, created_at, updated_at, last_activity_at, execution_spec, exit_notice_decided, supervisor_daemon_version;

-- name: ListProcessesForExecutionRevoked :many
SELECT process.id, process.org_id, process.project_id, process.agent_id, process.tool_call_id, process.runtime_lock_id, process.agent_machine_binding_id, process.machine_id, process.execution_granted_at, process.cwd, process.env, process.secret_env, process.timeout_seconds, process.initial_wait_ms, process.default_output_cursor, process.state, process.state_reason_code, process.state_reason_message, process.source_started_at, process.source_ended_at, process.state_changed_at, process.exit_code, process.exit_signal, process.created_at, process.updated_at, process.last_activity_at, process.execution_spec, process.exit_notice_decided, process.supervisor_daemon_version
FROM processes process
WHERE process.project_id = sqlc.arg(project_id)
  AND (
    process.state IN ('queued', 'starting', 'running')
    OR EXISTS (
      SELECT 1
      FROM process_actions action
      WHERE action.project_id = process.project_id
        AND action.agent_id = process.agent_id
        AND action.process_id = process.id
        AND action.state IN ('queued', 'accepted')
    )
  )
  AND (
    sqlc.narg(agent_id)::uuid IS NOT NULL
    OR sqlc.narg(project_machine_grant_id)::uuid IS NOT NULL
    OR sqlc.narg(project_machine_pool_grant_id)::uuid IS NOT NULL
  )
  AND (
    sqlc.narg(agent_id)::uuid IS NULL
    OR process.agent_id = sqlc.narg(agent_id)::uuid
  )
  AND (
    (
      sqlc.narg(project_machine_grant_id)::uuid IS NULL
      AND sqlc.narg(project_machine_pool_grant_id)::uuid IS NULL
    )
    OR EXISTS (
      SELECT 1
      FROM project_machine_grants pmgrant
      WHERE pmgrant.project_id = process.project_id
        AND pmgrant.machine_id = process.machine_id
        AND (
          sqlc.narg(project_machine_grant_id)::uuid IS NULL
          OR pmgrant.id = sqlc.narg(project_machine_grant_id)::uuid
        )
        AND (
          sqlc.narg(project_machine_pool_grant_id)::uuid IS NULL
          OR (
            pmgrant.source_kind = 'pool'
            AND pmgrant.project_machine_pool_grant_id = sqlc.narg(project_machine_pool_grant_id)::uuid
          )
        )
    )
  )
ORDER BY process.project_id, process.agent_id, process.created_at, process.id;

-- name: ListProcessesForMachineLifecycleTermination :many
SELECT id, org_id, project_id, agent_id, tool_call_id, runtime_lock_id, agent_machine_binding_id, machine_id, execution_granted_at, cwd, env, secret_env, timeout_seconds, initial_wait_ms, default_output_cursor, state, state_reason_code, state_reason_message, source_started_at, source_ended_at, state_changed_at, exit_code, exit_signal, created_at, updated_at, last_activity_at, execution_spec, exit_notice_decided, supervisor_daemon_version
FROM processes process
WHERE process.org_id = sqlc.arg(org_id)
  AND process.machine_id = sqlc.arg(machine_id)
  AND (
    process.state IN ('starting', 'running')
    OR EXISTS (
      SELECT 1
      FROM process_actions action
      WHERE action.project_id = process.project_id
        AND action.agent_id = process.agent_id
        AND action.process_id = process.id
        AND action.state IN ('queued', 'accepted')
    )
  )
ORDER BY project_id, agent_id, created_at, id;

-- name: ListMachineLifecycleTerminalAgentRefs :many
SELECT DISTINCT process.project_id, process.agent_id
FROM processes process
WHERE process.org_id = sqlc.arg(org_id)
  AND process.machine_id = sqlc.arg(machine_id)
  AND (
    process.state IN ('starting', 'running')
    OR EXISTS (
      SELECT 1
      FROM process_actions action
      WHERE action.project_id = process.project_id
        AND action.agent_id = process.agent_id
        AND action.process_id = process.id
        AND action.state IN ('queued', 'accepted')
    )
    OR (
      process.state = 'queued'
      AND process.tool_call_id IS NOT NULL
      AND EXISTS (
        SELECT 1
        FROM tool_calls tool_call
        WHERE tool_call.agent_id = process.agent_id
          AND tool_call.id = process.tool_call_id
          AND tool_call.type = 'built_in'
          AND tool_call.state = 'waiting'
      )
    )
  )
ORDER BY process.project_id, process.agent_id;

-- name: ListActiveProcesses :many
SELECT id, state, machine_id, cwd, source_started_at, created_at, updated_at, tool_call_id, execution_spec
FROM processes
WHERE project_id = sqlc.arg(project_id)
  AND agent_id = sqlc.arg(agent_id)
  AND state IN ('starting', 'running')
ORDER BY updated_at DESC, id
LIMIT 20;

-- name: MachineReachableForProjectMachine :one
SELECT machine.id
FROM machines machine
JOIN project_machine_grants pmgrant ON pmgrant.org_id = machine.org_id
  AND pmgrant.machine_id = machine.id
  AND pmgrant.project_id = sqlc.arg(project_id)
JOIN machine_connection_states connection ON connection.org_id = machine.org_id
  AND connection.machine_id = machine.id
WHERE machine.id = sqlc.arg(machine_id)
  AND machine.deleted_at IS NULL
  AND connection.connection_state IN ('online', 'asleep')
LIMIT 1;

-- name: GetProcessExecutionSpecForAgent :one
SELECT process.execution_spec,
       (process.execution_granted_at IS NOT NULL)::boolean AS accepted,
       (CASE WHEN process.execution_granted_at IS NULL
             THEN coalesce(current_runtime.daemon_version, '')
             ELSE coalesce(process.supervisor_daemon_version, '')
        END)::text AS daemon_version
FROM processes process
LEFT JOIN machines machine ON machine.org_id = process.org_id
  AND machine.id = process.machine_id
  AND machine.deleted_at IS NULL
LEFT JOIN daemon_runtimes current_runtime ON current_runtime.org_id = machine.org_id
  AND current_runtime.id = machine.current_daemon_runtime_id
WHERE process.project_id = sqlc.arg(project_id)
  AND process.agent_id = sqlc.arg(agent_id)
  AND process.id = sqlc.arg(id);
