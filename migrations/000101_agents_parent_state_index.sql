-- +goose NO TRANSACTION
-- +goose Up

DROP INDEX CONCURRENTLY IF EXISTS agents_parent_state_archived_idx;

CREATE INDEX CONCURRENTLY agents_parent_state_archived_idx
    ON agents(project_id, parent_agent_id, state, archived_at, id)
    WHERE parent_agent_id IS NOT NULL;
