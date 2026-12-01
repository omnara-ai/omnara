-- name: ListConfiguredToolAgents :many
WITH page AS MATERIALIZED (
  SELECT id, project_id, agent_profile_id, name, state, created_at
  FROM agents
  WHERE project_id = sqlc.arg(project_id)
    AND parent_agent_id IS NULL
    AND id <> sqlc.arg(caller_agent_id)
    AND (sqlc.narg(target_id)::uuid IS NULL OR id = sqlc.narg(target_id))
    AND (id = ANY(sqlc.arg(original_agents)::uuid[]) OR agent_profile_id = ANY(sqlc.arg(original_profiles)::uuid[]))
    AND (id = ANY(sqlc.arg(current_agents)::uuid[]) OR agent_profile_id = ANY(sqlc.arg(current_profiles)::uuid[]))
    AND (created_at, id) > (coalesce(sqlc.narg(cursor_created_at)::timestamptz, '-infinity'::timestamptz),
                            coalesce(sqlc.narg(cursor_id)::uuid, '00000000-0000-0000-0000-000000000000'::uuid))
  ORDER BY created_at, id
  LIMIT sqlc.arg(row_limit)::integer
)
SELECT agent.id, agent.agent_profile_id, agent.created_at, agent.name,
       activity.state::text AS activity_state,
       details.last_activity_at::timestamptz AS last_activity_at
FROM page agent
CROSS JOIN LATERAL agent_activity_state(agent.id, agent.state) activity
CROSS JOIN LATERAL agent_activity_details(agent.project_id, agent.id, agent.created_at) details
ORDER BY agent.created_at, agent.id;
