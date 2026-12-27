-- name: GetMemberAssistant :one
WITH roles AS NOT MATERIALIZED (
    SELECT project_id, role FROM principal_project_authorization_roles
    WHERE org_id = sqlc.arg(org_id) AND user_id = sqlc.arg(user_id)::uuid
)
SELECT membership.role, membership.created_at, membership.welcome_pending,
    agent.id AS assistant_id, agent.project_id AS assistant_project_id,
    ARRAY(SELECT role FROM roles WHERE project_id = agent.project_id)::text[] AS assistant_roles,
    ARRAY(SELECT role FROM roles WHERE project_id = sqlc.narg(requested_project_id)::uuid)::text[] AS requested_roles,
    EXISTS (
        SELECT 1 FROM default_model_provider_provisioning_jobs job
        WHERE membership.omnara_assistant_agent_id IS NULL
          AND job.organization_id = membership.org_id AND job.creator_user_id = membership.user_id
    ) AS setup_pending
FROM org_memberships membership
LEFT JOIN agents agent ON agent.org_id = membership.org_id AND agent.id = membership.omnara_assistant_agent_id
    AND agent.state = 'active' AND agent.omnara_assistant_definition_version IS NOT NULL
WHERE membership.org_id = sqlc.arg(org_id) AND membership.user_id = sqlc.arg(user_id)::uuid;

-- name: DismissMemberWelcome :exec
UPDATE org_memberships SET welcome_pending = false
WHERE org_id = sqlc.arg(org_id) AND user_id = sqlc.arg(user_id)::uuid AND welcome_pending;

-- name: LockMemberAssistant :one
SELECT id, omnara_assistant_agent_id FROM org_memberships
WHERE org_id = sqlc.arg(org_id) AND user_id = sqlc.arg(user_id)::uuid
FOR UPDATE;

-- name: LockAssistantProjectMembership :exec
SELECT org_membership_id FROM project_memberships
WHERE project_id = sqlc.arg(project_id) AND org_membership_id = sqlc.arg(org_membership_id)
FOR SHARE;

-- name: SetMemberAssistant :exec
UPDATE org_memberships SET omnara_assistant_agent_id = sqlc.arg(agent_id)::uuid
WHERE org_id = sqlc.arg(org_id) AND user_id = sqlc.arg(user_id)::uuid;

-- name: ListAssistantsForUpdate :many
SELECT agent.id AS agent_id, agent.org_id, agent.project_id, agent.current_config_id
FROM agents agent
JOIN projects project ON project.id = agent.project_id AND project.deleted_at IS NULL
JOIN orgs org ON org.id = agent.org_id AND org.deleted_at IS NULL
WHERE agent.omnara_assistant_definition_version < sqlc.arg(definition_version)::integer
    AND agent.id > sqlc.arg(after_agent_id)::uuid
    AND agent.state = 'active'
ORDER BY agent.id
LIMIT sqlc.arg(limit_count);
