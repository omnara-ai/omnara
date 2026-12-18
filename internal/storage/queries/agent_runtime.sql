-- name: LockAgentLaunchIdempotencyKey :exec
SELECT pg_advisory_xact_lock(
  hashtextextended(
    sqlc.arg(project_id)::uuid::text,
    hashtextextended(sqlc.arg(idempotency_key)::text, 0)
  )
);

-- name: GetAgentByIdempotencyKey :one
-- @sqlc-vet-disable configured-models-deleted-at model-provider-configs-deleted-at
-- Display-only model names must still resolve after the model or provider config is soft deleted.
SELECT agent.omnara_assistant_definition_version, agent.id, agent.org_id, agent.project_id, agent.state, agent.name,
       agent.agent_profile_id, agent.current_config_id, agent.interaction_target_id,
       coalesce(agent.idempotency_key, '') AS idempotency_key,
       agent.next_event_sequence, agent.created_at, agent.updated_at, agent.archived_at,
       agent.parent_agent_id, agent.root_agent_id, agent.subagent_key,
       coalesce(configured_model.name, '') AS model_name,
       coalesce(model_provider_config.name, '') AS model_provider_config_name
FROM agents agent
LEFT JOIN agent_configs agent_config
  ON agent_config.project_id = agent.project_id
 AND agent_config.id = agent.current_config_id
LEFT JOIN agent_config_definitions agent_config_definition
  ON agent_config_definition.project_id = agent_config.project_id
 AND agent_config_definition.id = agent_config.definition_id
LEFT JOIN configured_models configured_model
  ON configured_model.org_id = agent.org_id
 AND configured_model.id = agent_config_definition.configured_model_id
LEFT JOIN model_provider_configs model_provider_config
  ON model_provider_config.org_id = configured_model.org_id
 AND model_provider_config.id = configured_model.model_provider_config_id
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.idempotency_key = sqlc.arg(idempotency_key)::text;

-- name: GetAgent :one
SELECT id, org_id, project_id, state, name,
       agent_profile_id, current_config_id, interaction_target_id,
       coalesce(idempotency_key, '') AS idempotency_key,
       next_event_sequence, created_at, updated_at, archived_at,
       parent_agent_id, root_agent_id, subagent_key
FROM agents
WHERE id = $1;

-- name: GetAgentInProject :one
-- @sqlc-vet-disable configured-models-deleted-at model-provider-configs-deleted-at
-- Display-only model names must still resolve after the model or provider config is soft deleted.
SELECT agent.omnara_assistant_definition_version, agent.id, agent.org_id, agent.project_id, agent.state, agent.name,
       agent.agent_profile_id, agent.current_config_id, agent.interaction_target_id,
       coalesce(agent.idempotency_key, '') AS idempotency_key,
       agent.next_event_sequence, agent.created_at, agent.updated_at, agent.archived_at,
       agent.parent_agent_id, agent.root_agent_id, agent.subagent_key,
       coalesce(configured_model.name, '') AS model_name,
       coalesce(model_provider_config.name, '') AS model_provider_config_name
FROM agents agent
LEFT JOIN agent_configs agent_config
  ON agent_config.project_id = agent.project_id
 AND agent_config.id = agent.current_config_id
LEFT JOIN agent_config_definitions agent_config_definition
  ON agent_config_definition.project_id = agent_config.project_id
 AND agent_config_definition.id = agent_config.definition_id
LEFT JOIN configured_models configured_model
  ON configured_model.org_id = agent.org_id
 AND configured_model.id = agent_config_definition.configured_model_id
LEFT JOIN model_provider_configs model_provider_config
  ON model_provider_config.org_id = configured_model.org_id
 AND model_provider_config.id = configured_model.model_provider_config_id
WHERE agent.project_id = $1 AND agent.id = $2;

-- name: ListAgentsForProjects :many
-- Read the page's activity in the same statement that filtered it, so the
-- returned activity matches the activity_state filter.
WITH listed AS (
SELECT agent.id,
       agent.org_id,
       agent.project_id,
       agent.state,
       agent.name,
       agent.agent_profile_id,
       agent.current_config_id,
       agent.interaction_target_id,
       coalesce(agent.idempotency_key, '') AS idempotency_key,
       agent.next_event_sequence,
       agent.created_at,
       agent.updated_at,
       agent.archived_at,
       agent.parent_agent_id,
       agent.root_agent_id,
       agent.subagent_key,
       coalesce(install.integration_kind, '') AS integration_target_integration_kind,
       coalesce(install.provider_tenant_id, '') AS integration_target_provider_tenant_id,
       coalesce(target.scope_ref, '') AS integration_target_scope_ref,
       coalesce(target.scope_kind, '') AS integration_target_scope_kind,
       coalesce(target.display_name, '') AS integration_target_display_name,
       configured_model.name AS model_name,
       model_provider_config.name AS model_provider_config_name,
       CASE sqlc.arg(sort_field)::text
         WHEN 'name' THEN lower(agent.name)
         WHEN 'created_at' THEN to_char(agent.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US')
         WHEN 'updated_at' THEN to_char(agent.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US')
         -- Matches agent_activity_details.last_activity_at: the latest event, else creation.
         WHEN 'last_activity_at' THEN to_char(coalesce((
             SELECT event.created_at
             FROM agent_events event
             WHERE event.agent_id = agent.id
             ORDER BY event.sequence DESC
             LIMIT 1
           ), agent.created_at) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US')
         WHEN 'state' THEN agent.state
       END::text AS sort_key,
       activity.state::text AS activity_state
FROM agents agent
LEFT JOIN integration_targets target
  ON target.project_id = agent.project_id
 AND target.agent_id = agent.id
 AND target.id = agent.interaction_target_id
 AND target.deleted_at IS NULL
LEFT JOIN integrations install
  ON install.project_id = target.project_id
 AND install.id = target.integration_id
 AND install.deleted_at IS NULL
JOIN agent_configs agent_config
  ON agent_config.project_id = agent.project_id
 AND agent_config.id = agent.current_config_id
JOIN agent_config_definitions agent_config_definition
  ON agent_config_definition.project_id = agent_config.project_id
 AND agent_config_definition.id = agent_config.definition_id
JOIN configured_models configured_model
  ON configured_model.org_id = agent.org_id
 AND configured_model.id = agent_config_definition.configured_model_id
JOIN model_provider_configs model_provider_config
  ON model_provider_config.org_id = configured_model.org_id
 AND model_provider_config.id = configured_model.model_provider_config_id
CROSS JOIN LATERAL agent_activity_state(agent.id, agent.state) activity
WHERE agent.project_id = ANY(sqlc.arg(project_ids)::uuid[])
  AND (sqlc.arg(include_archived)::boolean OR agent.state = 'active')
  AND (sqlc.arg(name_pattern)::text = '' OR agent.name ILIKE sqlc.arg(name_pattern)::text ESCAPE '\')
  AND (sqlc.narg(agent_profile_id)::uuid IS NULL OR agent.agent_profile_id = sqlc.narg(agent_profile_id)::uuid)
  AND (sqlc.narg(parent_agent_id)::uuid IS NULL OR agent.parent_agent_id = sqlc.narg(parent_agent_id)::uuid)
  AND (sqlc.arg(include_subagents)::boolean OR sqlc.narg(parent_agent_id)::uuid IS NOT NULL OR agent.parent_agent_id IS NULL)
  AND (sqlc.arg(activity_state)::text = '' OR activity.state = sqlc.arg(activity_state)::text)
),
page AS (
SELECT id, org_id, project_id, state, name, agent_profile_id, current_config_id,
       interaction_target_id, idempotency_key,
       next_event_sequence, created_at, updated_at,
       archived_at, parent_agent_id, root_agent_id, subagent_key, integration_target_integration_kind,
       integration_target_provider_tenant_id, integration_target_scope_ref,
       integration_target_scope_kind,
       integration_target_display_name, model_name,
       model_provider_config_name, sort_key, activity_state
FROM listed
WHERE sqlc.arg(cursor_set)::boolean = false
   OR (sqlc.arg(sort_desc)::boolean = false AND (sort_key, id) > (sqlc.arg(cursor_key)::text, sqlc.arg(cursor_id)::uuid))
   OR (sqlc.arg(sort_desc)::boolean = true AND (sort_key, id) < (sqlc.arg(cursor_key)::text, sqlc.arg(cursor_id)::uuid))
ORDER BY CASE WHEN sqlc.arg(sort_desc)::boolean = false THEN sort_key END ASC,
         CASE WHEN sqlc.arg(sort_desc)::boolean = true THEN sort_key END DESC,
         CASE WHEN sqlc.arg(sort_desc)::boolean = false THEN id END ASC,
         CASE WHEN sqlc.arg(sort_desc)::boolean = true THEN id END DESC
LIMIT sqlc.arg(row_limit)::bigint
)
SELECT page.id,
       page.org_id,
       page.project_id,
       page.state,
       page.name,
       page.agent_profile_id,
       page.current_config_id,
       page.interaction_target_id,
       page.idempotency_key,
       page.next_event_sequence,
       page.created_at,
       page.updated_at,
       page.archived_at,
       page.parent_agent_id,
       page.root_agent_id,
       page.subagent_key,
       page.integration_target_integration_kind,
       page.integration_target_provider_tenant_id,
       page.integration_target_scope_ref,
       page.integration_target_scope_kind,
       page.integration_target_display_name,
       page.model_name,
       page.model_provider_config_name,
       page.sort_key,
       page.activity_state,
       details.last_activity_at::timestamptz AS last_activity_at,
       details.open_question_count::integer AS open_question_count,
       details.open_permission_count::integer AS open_permission_count,
       details.background_process_ids::uuid[] AS background_process_ids,
       details.working_subagent_ids::uuid[] AS working_subagent_ids,
       subagents.subagent_count::integer AS subagent_count
FROM page
CROSS JOIN LATERAL agent_activity_details(page.project_id, page.id, page.created_at) details
CROSS JOIN LATERAL (
    -- Direct subagents including archived ones, counted up to the API's cap of 100.
    SELECT count(*)::integer AS subagent_count
    FROM (
        SELECT child.id
        FROM agents child
        WHERE child.project_id = page.project_id
          AND child.parent_agent_id = page.id
        ORDER BY child.created_at, child.id
        LIMIT 100
    ) bounded_child
) subagents
ORDER BY CASE WHEN sqlc.arg(sort_desc)::boolean = false THEN page.sort_key END ASC,
         CASE WHEN sqlc.arg(sort_desc)::boolean = true THEN page.sort_key END DESC,
         CASE WHEN sqlc.arg(sort_desc)::boolean = false THEN page.id END ASC,
         CASE WHEN sqlc.arg(sort_desc)::boolean = true THEN page.id END DESC;

-- name: ListAgentsForProjectsByCreatedAtDesc :many
-- Read the page's activity in the same statement that filtered it, so the
-- returned activity matches the activity_state filter.
WITH page AS (
SELECT agent.id,
       agent.org_id,
       agent.project_id,
       agent.state,
       agent.name,
       agent.agent_profile_id,
       agent.current_config_id,
       agent.interaction_target_id,
       coalesce(agent.idempotency_key, '') AS idempotency_key,
       agent.next_event_sequence,
       agent.created_at,
       agent.updated_at,
       agent.archived_at,
       agent.parent_agent_id,
       agent.root_agent_id,
       agent.subagent_key,
       coalesce(install.integration_kind, '') AS integration_target_integration_kind,
       coalesce(install.provider_tenant_id, '') AS integration_target_provider_tenant_id,
       coalesce(target.scope_ref, '') AS integration_target_scope_ref,
       coalesce(target.scope_kind, '') AS integration_target_scope_kind,
       coalesce(target.display_name, '') AS integration_target_display_name,
       configured_model.name AS model_name,
       model_provider_config.name AS model_provider_config_name,
       activity.state::text AS activity_state
FROM agents agent
LEFT JOIN integration_targets target
  ON target.project_id = agent.project_id
 AND target.agent_id = agent.id
 AND target.id = agent.interaction_target_id
 AND target.deleted_at IS NULL
LEFT JOIN integrations install
  ON install.project_id = target.project_id
 AND install.id = target.integration_id
 AND install.deleted_at IS NULL
JOIN agent_configs agent_config
  ON agent_config.project_id = agent.project_id
 AND agent_config.id = agent.current_config_id
JOIN agent_config_definitions agent_config_definition
  ON agent_config_definition.project_id = agent_config.project_id
 AND agent_config_definition.id = agent_config.definition_id
JOIN configured_models configured_model
  ON configured_model.org_id = agent.org_id
 AND configured_model.id = agent_config_definition.configured_model_id
JOIN model_provider_configs model_provider_config
  ON model_provider_config.org_id = configured_model.org_id
 AND model_provider_config.id = configured_model.model_provider_config_id
CROSS JOIN LATERAL agent_activity_state(agent.id, agent.state) activity
WHERE agent.project_id = ANY(sqlc.arg(project_ids)::uuid[])
  AND (sqlc.arg(include_archived)::boolean OR agent.state = 'active')
  AND (sqlc.arg(name_pattern)::text = '' OR agent.name ILIKE sqlc.arg(name_pattern)::text ESCAPE '\')
  AND (sqlc.narg(agent_profile_id)::uuid IS NULL OR agent.agent_profile_id = sqlc.narg(agent_profile_id)::uuid)
  AND (sqlc.narg(parent_agent_id)::uuid IS NULL OR agent.parent_agent_id = sqlc.narg(parent_agent_id)::uuid)
  AND (sqlc.arg(include_subagents)::boolean OR sqlc.narg(parent_agent_id)::uuid IS NOT NULL OR agent.parent_agent_id IS NULL)
  AND (sqlc.arg(activity_state)::text = '' OR activity.state = sqlc.arg(activity_state)::text)
  AND (
    sqlc.arg(cursor_set)::boolean = false
    OR (agent.created_at, agent.id) < (sqlc.arg(cursor_created_at)::timestamptz, sqlc.arg(cursor_id)::uuid)
  )
ORDER BY agent.created_at DESC, agent.id DESC
LIMIT sqlc.arg(row_limit)::bigint
)
SELECT page.id,
       page.org_id,
       page.project_id,
       page.state,
       page.name,
       page.agent_profile_id,
       page.current_config_id,
       page.interaction_target_id,
       page.idempotency_key,
       page.next_event_sequence,
       page.created_at,
       page.updated_at,
       page.archived_at,
       page.parent_agent_id,
       page.root_agent_id,
       page.subagent_key,
       page.integration_target_integration_kind,
       page.integration_target_provider_tenant_id,
       page.integration_target_scope_ref,
       page.integration_target_scope_kind,
       page.integration_target_display_name,
       page.model_name,
       page.model_provider_config_name,
       page.activity_state,
       details.last_activity_at::timestamptz AS last_activity_at,
       details.open_question_count::integer AS open_question_count,
       details.open_permission_count::integer AS open_permission_count,
       details.background_process_ids::uuid[] AS background_process_ids,
       details.working_subagent_ids::uuid[] AS working_subagent_ids,
       subagents.subagent_count::integer AS subagent_count
FROM page
CROSS JOIN LATERAL agent_activity_details(page.project_id, page.id, page.created_at) details
CROSS JOIN LATERAL (
    -- Direct subagents including archived ones, counted up to the API's cap of 100.
    SELECT count(*)::integer AS subagent_count
    FROM (
        SELECT child.id
        FROM agents child
        WHERE child.project_id = page.project_id
          AND child.parent_agent_id = page.id
        ORDER BY child.created_at, child.id
        LIMIT 100
    ) bounded_child
) subagents
ORDER BY page.created_at DESC, page.id DESC;

-- name: ListRecentAgentsForProjects :many
WITH requested_projects AS (
    SELECT DISTINCT unnest(sqlc.arg(project_ids)::uuid[]) AS project_id
), recent AS (
    SELECT candidate.id
    FROM requested_projects
    CROSS JOIN LATERAL (
        SELECT agent.id, agent.updated_at
        FROM agents agent
        WHERE agent.project_id = requested_projects.project_id
          AND agent.state = 'active'
          AND agent.parent_agent_id IS NULL
        ORDER BY agent.updated_at DESC, agent.id DESC
        LIMIT sqlc.arg(row_limit)::bigint
    ) candidate
    ORDER BY candidate.updated_at DESC, candidate.id DESC
    LIMIT sqlc.arg(row_limit)::bigint
)
SELECT agent.id,
       agent.org_id,
       agent.project_id,
       agent.state,
       agent.name,
       agent.agent_profile_id,
       agent.current_config_id,
       agent.interaction_target_id,
       coalesce(agent.idempotency_key, '') AS idempotency_key,
       agent.next_event_sequence,
       agent.created_at,
       agent.updated_at,
       agent.archived_at,
       agent.parent_agent_id,
       agent.root_agent_id,
       agent.subagent_key,
       coalesce(install.integration_kind, '') AS integration_target_integration_kind,
       coalesce(install.provider_tenant_id, '') AS integration_target_provider_tenant_id,
       coalesce(target.scope_ref, '') AS integration_target_scope_ref,
       coalesce(target.scope_kind, '') AS integration_target_scope_kind,
       coalesce(target.display_name, '') AS integration_target_display_name,
       configured_model.name AS model_name,
       model_provider_config.name AS model_provider_config_name
FROM agents agent
LEFT JOIN integration_targets target
  ON target.project_id = agent.project_id
 AND target.agent_id = agent.id
 AND target.id = agent.interaction_target_id
 AND target.deleted_at IS NULL
LEFT JOIN integrations install
  ON install.project_id = target.project_id
 AND install.id = target.integration_id
 AND install.deleted_at IS NULL
JOIN agent_configs agent_config
  ON agent_config.project_id = agent.project_id
 AND agent_config.id = agent.current_config_id
JOIN agent_config_definitions agent_config_definition
  ON agent_config_definition.project_id = agent_config.project_id
 AND agent_config_definition.id = agent_config.definition_id
JOIN configured_models configured_model
  ON configured_model.org_id = agent.org_id
 AND configured_model.id = agent_config_definition.configured_model_id
JOIN model_provider_configs model_provider_config
  ON model_provider_config.org_id = configured_model.org_id
 AND model_provider_config.id = configured_model.model_provider_config_id
WHERE agent.id = ANY(ARRAY(SELECT id FROM recent))
ORDER BY agent.updated_at DESC, agent.id DESC;

-- name: AgentExistsInProject :one
SELECT EXISTS (
    SELECT 1
    FROM agents
    WHERE project_id = $1 AND id = $2
);

-- name: LockAgentInProject :one
SELECT id, org_id, state, root_agent_id
FROM agents
WHERE project_id = $1 AND id = $2
FOR UPDATE;

-- name: TryLockAgentInProject :one
SELECT id, org_id, state, root_agent_id
FROM agents
WHERE project_id = $1 AND id = $2
FOR UPDATE SKIP LOCKED;
