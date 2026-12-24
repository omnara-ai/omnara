-- +goose NO TRANSACTION
-- +goose Up

DROP INDEX CONCURRENTLY IF EXISTS agents_active_root_project_created_idx;

CREATE INDEX CONCURRENTLY agents_active_root_project_created_idx
    ON agents(project_id, created_at DESC, id DESC)
    WHERE state = 'active' AND parent_agent_id IS NULL;
