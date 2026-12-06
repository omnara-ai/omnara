-- +goose Up

ALTER TABLE agents RENAME COLUMN assistant_definition_version TO omnara_assistant_definition_version;

ALTER TABLE org_memberships
    ADD COLUMN omnara_assistant_agent_id uuid REFERENCES agents(id) ON DELETE SET NULL,
    ADD CHECK (omnara_assistant_agent_id IS NULL OR user_id IS NOT NULL);

CREATE INDEX org_memberships_assistant_idx ON org_memberships(omnara_assistant_agent_id)
    WHERE omnara_assistant_agent_id IS NOT NULL;

UPDATE org_memberships membership
SET omnara_assistant_agent_id = agent.id
FROM agent_panel_preferences preference
JOIN agents agent ON agent.id = preference.agent_id
WHERE membership.user_id = preference.user_id AND membership.org_id = agent.org_id
    AND agent.omnara_assistant_definition_version IS NOT NULL;

DROP TABLE agent_panel_preferences;

ALTER TABLE default_model_provider_provisioning_jobs ADD COLUMN installed_provider_id uuid;
