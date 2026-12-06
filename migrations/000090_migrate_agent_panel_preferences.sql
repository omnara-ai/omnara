-- +goose Up

UPDATE org_memberships membership
SET omnara_assistant_agent_id = agent.id
FROM agent_panel_preferences preference
JOIN agents agent ON agent.id = preference.agent_id
WHERE membership.user_id = preference.user_id AND membership.org_id = agent.org_id
    AND agent.omnara_assistant_definition_version IS NOT NULL;

DROP TABLE agent_panel_preferences;
