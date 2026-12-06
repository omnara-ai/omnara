-- +goose Up

ALTER TABLE org_memberships
    ADD COLUMN omnara_assistant_agent_id uuid,
    ADD CONSTRAINT org_memberships_assistant_agent_fk
        FOREIGN KEY (omnara_assistant_agent_id) REFERENCES agents(id) ON DELETE SET NULL NOT VALID,
    ADD CONSTRAINT org_memberships_assistant_user_check
        CHECK (omnara_assistant_agent_id IS NULL OR user_id IS NOT NULL) NOT VALID;
