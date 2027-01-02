-- +goose NO TRANSACTION
-- +goose Up

-- Active child pages sort by creation time. Keep the full parent index
-- from migration 35 for traversal across both states.
DROP INDEX CONCURRENTLY IF EXISTS agents_active_child_created_idx;

CREATE INDEX CONCURRENTLY agents_active_child_created_idx
    ON agents(project_id, parent_agent_id, created_at, id)
    WHERE parent_agent_id IS NOT NULL AND state = 'active';
