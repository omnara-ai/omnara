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
    org_api_key_id, secret_id, requested_model_id, automatic, definition_version
FROM assistant_agent_creations
WHERE user_id = sqlc.arg(user_id) AND request_id = sqlc.arg(request_id);

-- name: IsOwnAssistantAgent :one
SELECT EXISTS (
    SELECT 1 FROM assistant_agent_creations
    WHERE agent_id = sqlc.arg(agent_id) AND user_id = sqlc.arg(user_id)
)::boolean;

-- name: IsAssistantAgent :one
SELECT EXISTS (
    SELECT 1 FROM assistant_agent_creations WHERE agent_id = sqlc.arg(agent_id)
)::boolean;

-- name: RecordAssistantAgentCreation :exec
INSERT INTO assistant_agent_creations(
    user_id, request_id, org_id, project_id, agent_id, org_api_key_id,
    secret_id, requested_model_id, automatic, definition_version
) VALUES (
    sqlc.arg(user_id), sqlc.arg(request_id), sqlc.arg(org_id), sqlc.arg(project_id),
    sqlc.arg(agent_id), sqlc.arg(org_api_key_id), sqlc.arg(secret_id),
    sqlc.narg(requested_model_id), sqlc.arg(automatic), sqlc.arg(definition_version)
);

-- name: RemoveAssistantKeyMembershipsForProject :exec
-- A revoked key keeps no roles. Its project roles go with its organization membership.
DELETE FROM org_memberships membership
USING assistant_agent_creations creation
WHERE membership.org_id = creation.org_id AND membership.org_api_key_id = creation.org_api_key_id
    AND creation.org_id = sqlc.arg(org_id) AND creation.project_id = sqlc.arg(project_id);

-- name: RevokeAssistantKeysForProject :exec
UPDATE org_api_keys key
SET revoked_at = transaction_timestamp(), updated_at = transaction_timestamp()
FROM assistant_agent_creations creation
WHERE key.id = creation.org_api_key_id AND key.revoked_at IS NULL
    AND creation.org_id = sqlc.arg(org_id) AND creation.project_id = sqlc.arg(project_id);

-- name: ListAssistantsBehindDefinition :many
-- Assistants still able to run whose configuration was built from an older definition.
SELECT creation.org_id, creation.project_id, creation.agent_id, creation.secret_id,
    agent.current_config_id, definition.configured_model_id, definition.effective_definition_hash,
    coalesce(definition.compiled_definition #>> '{mcp,omnara,url}', '')::text AS mcp_url
FROM assistant_agent_creations creation
JOIN agents agent ON agent.project_id = creation.project_id AND agent.id = creation.agent_id
JOIN projects project ON project.id = creation.project_id AND project.deleted_at IS NULL
JOIN orgs org ON org.id = creation.org_id AND org.deleted_at IS NULL
JOIN agent_configs config ON config.id = agent.current_config_id
JOIN agent_config_definitions definition ON definition.id = config.definition_id
WHERE creation.definition_version < sqlc.arg(definition_version)
    AND agent.state = 'active'
ORDER BY creation.definition_version, creation.agent_id
LIMIT sqlc.arg(limit_count);

-- name: RaiseAssistantDefinitionVersion :exec
UPDATE assistant_agent_creations SET definition_version = sqlc.arg(definition_version)
WHERE agent_id = sqlc.arg(agent_id) AND definition_version < sqlc.arg(definition_version);

-- name: DeleteUserAgentPanelPreferences :exec
DELETE FROM agent_panel_preferences WHERE user_id = sqlc.arg(user_id);
