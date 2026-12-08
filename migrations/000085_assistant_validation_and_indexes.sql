-- +goose NO TRANSACTION
-- +goose Up

DROP INDEX CONCURRENTLY IF EXISTS agents_assistant_idx;

CREATE INDEX CONCURRENTLY agents_assistant_idx
    ON agents(id)
    WHERE omnara_assistant_definition_version IS NOT NULL;

DROP INDEX CONCURRENTLY IF EXISTS org_memberships_assistant_idx;

CREATE INDEX CONCURRENTLY org_memberships_assistant_idx
    ON org_memberships(omnara_assistant_agent_id)
    WHERE omnara_assistant_agent_id IS NOT NULL;

DROP INDEX CONCURRENTLY IF EXISTS agent_inputs_content_actor_idx;

CREATE INDEX CONCURRENTLY agent_inputs_content_actor_idx
    ON agent_inputs(agent_id, actor_id)
    WHERE input_kind = 'content';

DROP INDEX CONCURRENTLY IF EXISTS tool_calls_custom_expiry_idx;

CREATE INDEX CONCURRENTLY tool_calls_custom_expiry_idx
    ON tool_calls(expires_at, id)
    WHERE state = 'ready' AND type = 'custom' AND expires_at IS NOT NULL;

ALTER TABLE org_memberships
    VALIDATE CONSTRAINT org_memberships_assistant_agent_fk,
    VALIDATE CONSTRAINT org_memberships_assistant_user_check;

ALTER TABLE tool_calls
    VALIDATE CONSTRAINT tool_calls_timeout_shape,
    VALIDATE CONSTRAINT tool_calls_expiry_shape;
