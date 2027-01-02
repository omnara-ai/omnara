-- name: GetAgentConfigRecipientStates :many
SELECT id, state
FROM agents
WHERE project_id = sqlc.arg(project_id) AND parent_agent_id IS NULL
  AND id = ANY(sqlc.arg(agent_ids)::uuid[]);

-- name: ListToolSubagents :many
-- A caller limited to direct children needs one ordered index range.
-- Keep peer selection out of this plan, even when the page is empty.
SELECT agent.id, agent.parent_agent_id, agent.subagent_key, agent.agent_profile_id, agent.created_at, agent.name,
       cardinality(details.background_process_ids)::integer AS running_process_count,
       cardinality(details.working_subagent_ids)::integer AS working_subagent_count,
       activity.state::text AS activity_state,
       details.last_activity_at::timestamptz AS last_activity_at
FROM (
  SELECT a.id, a.parent_agent_id, a.subagent_key, a.agent_profile_id, a.created_at,
         a.name, a.project_id, a.state
  FROM agents a
  WHERE a.project_id = sqlc.arg(project_id)
    AND a.parent_agent_id = sqlc.arg(caller_agent_id)::uuid
    AND a.state = 'active'
    AND (a.created_at, a.id) > (coalesce(sqlc.narg(cursor_created_at)::timestamptz, '-infinity'::timestamptz),
                                coalesce(sqlc.narg(cursor_id)::uuid, '00000000-0000-0000-0000-000000000000'::uuid))
  ORDER BY a.created_at, a.id LIMIT sqlc.arg(row_limit)::integer
) agent
CROSS JOIN LATERAL agent_activity_state(agent.id, agent.state) activity
CROSS JOIN LATERAL agent_activity_details(agent.project_id, agent.id, agent.created_at) details
ORDER BY agent.created_at, agent.id;

-- name: ListConfiguredToolAgents :many
WITH candidates AS NOT MATERIALIZED (
  SELECT a.id, a.parent_agent_id, a.agent_profile_id, a.created_at
  FROM agents a
  WHERE a.project_id = sqlc.arg(project_id)
    AND a.state = 'active'
    AND a.id <> sqlc.arg(caller_agent_id)
    AND (a.created_at, a.id) > (coalesce(sqlc.narg(cursor_created_at)::timestamptz, '-infinity'::timestamptz),
                                coalesce(sqlc.narg(cursor_id)::uuid, '00000000-0000-0000-0000-000000000000'::uuid))
), peers AS NOT MATERIALIZED (
  SELECT id, agent_profile_id, created_at FROM candidates
  WHERE parent_agent_id IS NULL
), page AS MATERIALIZED (
  (SELECT id, created_at FROM candidates
   WHERE sqlc.arg(include_subagents)::boolean AND parent_agent_id = sqlc.arg(caller_agent_id)
   ORDER BY created_at, id LIMIT sqlc.arg(row_limit)::integer)
  UNION
  (SELECT id, created_at FROM peers
   WHERE sqlc.arg(original_all)::boolean AND sqlc.arg(current_all)::boolean
   ORDER BY created_at, id LIMIT sqlc.arg(row_limit)::integer)
  UNION
  SELECT id, created_at FROM peers
  WHERE NOT (sqlc.arg(original_all) AND sqlc.arg(current_all))
    AND id = ANY(sqlc.arg(original_agents)::uuid[] || sqlc.arg(current_agents)::uuid[])
    AND (sqlc.arg(original_all) OR id = ANY(sqlc.arg(original_agents))
         OR agent_profile_id = ANY(sqlc.arg(original_profiles)::uuid[]))
    AND (sqlc.arg(current_all) OR id = ANY(sqlc.arg(current_agents))
         OR agent_profile_id = ANY(sqlc.arg(current_profiles)::uuid[]))
  UNION
  SELECT matches.id, matches.created_at
  FROM unnest(CASE WHEN sqlc.arg(original_all) THEN sqlc.arg(current_profiles)
                   ELSE sqlc.arg(original_profiles) END) AS allowed(profile_id)
  CROSS JOIN LATERAL (
    SELECT id, created_at FROM peers WHERE agent_profile_id = allowed.profile_id
    ORDER BY created_at, id LIMIT sqlc.arg(row_limit)::integer
  ) matches
  WHERE NOT (sqlc.arg(original_all) AND sqlc.arg(current_all))
    AND (sqlc.arg(current_all) OR allowed.profile_id = ANY(sqlc.arg(current_profiles)))
  ORDER BY created_at, id LIMIT sqlc.arg(row_limit)::integer
)
SELECT agent.id, agent.parent_agent_id, agent.subagent_key, agent.agent_profile_id, agent.created_at, agent.name,
       cardinality(details.background_process_ids)::integer AS running_process_count,
       cardinality(details.working_subagent_ids)::integer AS working_subagent_count,
       activity.state::text AS activity_state,
       details.last_activity_at::timestamptz AS last_activity_at
FROM agents agent
CROSS JOIN LATERAL agent_activity_state(agent.id, agent.state) activity
CROSS JOIN LATERAL agent_activity_details(agent.project_id, agent.id, agent.created_at) details
WHERE agent.id = ANY(ARRAY(SELECT id FROM page))
ORDER BY agent.created_at, agent.id;
