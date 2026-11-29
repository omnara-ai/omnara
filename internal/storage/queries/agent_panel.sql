-- name: ConsumeAgentPanelBootstrapEligibility :execrows
UPDATE users SET agent_panel_bootstrap_eligible = false
WHERE id = sqlc.arg(user_id) AND deleted_at IS NULL AND agent_panel_bootstrap_eligible;

-- name: EnqueueAgentPanelBootstrap :exec
INSERT INTO agent_panel_preferences(user_id, pending_project_id)
VALUES (sqlc.arg(user_id), sqlc.arg(project_id))
ON CONFLICT (user_id) DO NOTHING;

-- name: GetAgentPanelPreference :one
SELECT user_id, agent_id, revision, pending_project_id
FROM agent_panel_preferences WHERE user_id = sqlc.arg(user_id);

-- name: SetAgentPanelPreference :exec
INSERT INTO agent_panel_preferences(user_id, agent_id, revision)
VALUES (sqlc.arg(user_id), sqlc.narg(agent_id), 1)
ON CONFLICT (user_id) DO UPDATE
SET agent_id = EXCLUDED.agent_id,
    revision = agent_panel_preferences.revision + 1, pending_project_id = NULL;

-- name: GetAgentPanelProject :one
SELECT project.id, project.org_id, project.name, org.name AS org_name
FROM projects project JOIN orgs org ON org.id = project.org_id AND org.deleted_at IS NULL
WHERE project.id = sqlc.arg(project_id) AND project.deleted_at IS NULL;

-- name: GetAssistantAgentCreation :one
SELECT user_id, request_id, org_id, project_id, agent_id,
    org_api_key_id, secret_id, requested_model_id, automatic
FROM assistant_agent_creations
WHERE user_id = sqlc.arg(user_id) AND request_id = sqlc.arg(request_id);

-- name: IsOwnAssistantAgent :one
SELECT EXISTS (
    SELECT 1 FROM assistant_agent_creations
    WHERE agent_id = sqlc.arg(agent_id) AND user_id = sqlc.arg(user_id)
)::boolean;

-- name: IsAssistantAgent :one
-- Whether the agent is a built-in assistant, whose configuration only Omnara changes.
SELECT EXISTS (
    SELECT 1 FROM agents
    WHERE project_id = sqlc.arg(project_id) AND id = sqlc.arg(agent_id)
        AND assistant_definition_version IS NOT NULL
)::boolean;

-- name: RecordAssistantAgentCreation :exec
INSERT INTO assistant_agent_creations(
    user_id, request_id, org_id, project_id, agent_id, org_api_key_id,
    secret_id, requested_model_id, automatic
) VALUES (
    sqlc.arg(user_id), sqlc.arg(request_id), sqlc.arg(org_id), sqlc.arg(project_id),
    sqlc.arg(agent_id), sqlc.arg(org_api_key_id), sqlc.arg(secret_id),
    sqlc.narg(requested_model_id), sqlc.arg(automatic)
);

-- name: LockAssistantKeysForProject :many
-- The keys of the assistants that live in the project, held in the order every other change
-- to a key takes them: the key first, its memberships after.
SELECT key.id
FROM org_api_keys key
JOIN assistant_agent_creations creation ON creation.org_api_key_id = key.id
WHERE creation.org_id = sqlc.arg(org_id) AND creation.project_id = sqlc.arg(project_id)
ORDER BY key.id
FOR UPDATE OF key;

-- name: LockRoleRowsForProjectDeletion :exec
-- The role rows the deletion removes: everyone's in the project, and those its assistants'
-- keys hold in any project, since a revoked key keeps no roles. They are taken in one fixed
-- order, so two deletions that reach into each other's projects take turns.
SELECT 1
FROM project_memberships role
WHERE role.org_id = sqlc.arg(org_id) AND (
    role.project_id = sqlc.arg(project_id)
    OR role.org_membership_id IN (
        SELECT membership.id FROM org_memberships membership
        WHERE membership.org_id = sqlc.arg(org_id)
            AND membership.org_api_key_id = ANY(sqlc.arg(key_ids)::uuid[])
    )
)
ORDER BY role.org_membership_id, role.project_id
FOR UPDATE OF role;

-- name: RevokeAssistantKeys :exec
UPDATE org_api_keys
SET updated_at = CASE WHEN revoked_at IS NULL THEN transaction_timestamp() ELSE updated_at END,
    revoked_at = coalesce(revoked_at, transaction_timestamp())
WHERE org_id = sqlc.arg(org_id) AND id = ANY(sqlc.arg(ids)::uuid[]);

-- name: RemoveAssistantKeyMemberships :exec
-- A revoked key keeps no roles. Its project roles go with its organization membership.
DELETE FROM org_memberships
WHERE org_id = sqlc.arg(org_id) AND org_api_key_id = ANY(sqlc.arg(ids)::uuid[]);

-- name: ListAssistantsForUpdate :many
-- Assistants still able to run that are on the definition named or an older one, in a fixed
-- order and after the one a pass last looked at.
SELECT agent.assistant_definition_version::integer AS definition_version, agent.id AS agent_id,
    agent.org_id, agent.project_id
FROM agents agent
JOIN projects project ON project.id = agent.project_id AND project.deleted_at IS NULL
JOIN orgs org ON org.id = agent.org_id AND org.deleted_at IS NULL
WHERE agent.assistant_definition_version <= sqlc.arg(through_definition_version)::integer
    AND (agent.assistant_definition_version, agent.id)
        > (sqlc.arg(after_definition_version)::integer, sqlc.arg(after_agent_id)::uuid)
    AND agent.state = 'active'
ORDER BY agent.assistant_definition_version, agent.id
LIMIT sqlc.arg(limit_count);

-- name: GetAssistantCurrentConfig :one
-- The configuration the assistant runs now, and what in it is the assistant's own: its
-- model and the secret that holds its key. The address is the one it was last built with.
SELECT agent.current_config_id, definition.configured_model_id,
    definition.effective_definition_hash,
    coalesce(definition.compiled_definition #>> '{mcp,omnara,url}', '')::text AS mcp_url,
    coalesce(definition.compiled_definition #>> '{mcp,omnara,auth,secret_id}', '')::text AS secret_id
FROM agents agent
JOIN agent_configs config ON config.id = agent.current_config_id
JOIN agent_config_definitions definition ON definition.id = config.definition_id
WHERE agent.project_id = sqlc.arg(project_id) AND agent.id = sqlc.arg(agent_id);

-- name: DeleteUserAgentPanelPreferences :exec
DELETE FROM agent_panel_preferences WHERE user_id = sqlc.arg(user_id);
