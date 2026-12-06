-- +goose NO TRANSACTION
-- +goose Up

DROP INDEX CONCURRENTLY IF EXISTS org_memberships_assistant_idx;

CREATE INDEX CONCURRENTLY org_memberships_assistant_idx
    ON org_memberships(omnara_assistant_agent_id)
    WHERE omnara_assistant_agent_id IS NOT NULL;

ALTER TABLE org_memberships
    VALIDATE CONSTRAINT org_memberships_assistant_agent_fk,
    VALIDATE CONSTRAINT org_memberships_assistant_user_check;
