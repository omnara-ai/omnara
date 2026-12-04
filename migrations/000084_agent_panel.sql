-- +goose Up

CREATE TABLE agent_panel_preferences (
    user_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    agent_id uuid REFERENCES agents(id) ON DELETE SET NULL,
    revision bigint NOT NULL DEFAULT 0 CHECK (revision >= 0),
    pending_project_id uuid REFERENCES projects(id) ON DELETE SET NULL
);

CREATE INDEX agent_panel_preferences_agent_idx ON agent_panel_preferences(agent_id)
    WHERE agent_id IS NOT NULL;
CREATE INDEX agent_panel_preferences_pending_project_idx ON agent_panel_preferences(pending_project_id)
    WHERE pending_project_id IS NOT NULL;

ALTER TABLE agents ADD COLUMN assistant_definition_version integer;
