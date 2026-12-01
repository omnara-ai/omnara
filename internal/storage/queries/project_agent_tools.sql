-- name: ListConfiguredToolAgents :many
SELECT agent.id,
       agent.name,
       activity.state::text AS activity_state,
       details.last_activity_at::timestamptz AS last_activity_at
FROM agents agent
CROSS JOIN LATERAL agent_activity_state(agent.id, agent.state) activity
CROSS JOIN LATERAL agent_activity_details(agent.project_id, agent.id, agent.created_at) details
WHERE agent.project_id = sqlc.arg(project_id)
  AND agent.id = ANY(sqlc.arg(agent_ids)::uuid[])
  AND agent.id <> sqlc.arg(caller_agent_id)
ORDER BY agent.created_at, agent.id;
