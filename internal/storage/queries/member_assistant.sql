-- name: GetMemberAssistant :one
SELECT membership.role, membership.created_at, membership.omnara_assistant_agent_id, EXISTS (
    SELECT 1 FROM default_model_provider_provisioning_jobs job
    WHERE job.organization_id = membership.org_id AND job.creator_user_id = membership.user_id
        AND job.assistant_setup_pending
) AS setup_pending
FROM org_memberships membership
WHERE membership.org_id = sqlc.arg(org_id) AND membership.user_id = sqlc.arg(user_id)::uuid;

-- name: LockMemberAssistant :one
SELECT omnara_assistant_agent_id FROM org_memberships
WHERE org_id = sqlc.arg(org_id) AND user_id = sqlc.arg(user_id)::uuid
FOR NO KEY UPDATE;

-- name: SetMemberAssistant :exec
UPDATE org_memberships SET omnara_assistant_agent_id = sqlc.narg(agent_id)
WHERE org_id = sqlc.arg(org_id) AND user_id = sqlc.arg(user_id)::uuid;

-- name: GetAssistantInOrg :one
SELECT agent.id, agent.project_id, agent.state
FROM agents agent
JOIN projects project ON project.id = agent.project_id AND project.deleted_at IS NULL
JOIN orgs org ON org.id = agent.org_id AND org.deleted_at IS NULL
WHERE agent.org_id = sqlc.arg(org_id) AND agent.id = sqlc.arg(agent_id)
    AND agent.omnara_assistant_definition_version IS NOT NULL;

-- name: HasSentAssistantMessage :one
SELECT EXISTS (
    SELECT 1 FROM agent_inputs input
    JOIN actors actor ON actor.project_id = input.project_id AND actor.id = input.actor_id
    WHERE input.project_id = sqlc.arg(project_id) AND input.agent_id = sqlc.arg(agent_id)
        AND input.input_kind = 'content' AND actor.provider = 'omnara'
        AND actor.provider_tenant_id = sqlc.arg(provider_tenant_id)::text
        AND actor.provider_user_id = sqlc.arg(provider_user_id)
);

-- name: ListAssistantsForUpdate :many
SELECT agent.id AS agent_id, agent.org_id, agent.project_id, agent.current_config_id, definition.configured_model_id
FROM agents agent
JOIN projects project ON project.id = agent.project_id AND project.deleted_at IS NULL
JOIN orgs org ON org.id = agent.org_id AND org.deleted_at IS NULL
JOIN agent_configs config ON config.id = agent.current_config_id
JOIN agent_config_definitions definition ON definition.id = config.definition_id
WHERE agent.omnara_assistant_definition_version < sqlc.arg(definition_version)::integer
    AND agent.id > sqlc.arg(after_agent_id)::uuid
    AND agent.state = 'active'
ORDER BY agent.id
LIMIT sqlc.arg(limit_count);
