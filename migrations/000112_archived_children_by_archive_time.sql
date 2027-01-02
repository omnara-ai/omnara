-- +goose NO TRANSACTION
-- +goose Up

-- The archived tree page uses archive time. This range is disjoint from
-- the active child index built in migration 110.
DROP INDEX CONCURRENTLY IF EXISTS agents_archived_child_archived_idx;

CREATE INDEX CONCURRENTLY agents_archived_child_archived_idx
    ON agents(project_id, parent_agent_id, archived_at, id)
    WHERE parent_agent_id IS NOT NULL AND state = 'archived';
