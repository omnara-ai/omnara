-- +goose NO TRANSACTION
-- +goose Up

-- A peer page must be able to seek past the cursor without walking every
-- subagent that shares the profile. Keep the project/profile prefix for
-- overview counts. Migration 110 retires the superseded indexes.
DROP INDEX CONCURRENTLY IF EXISTS agents_root_profile_state_created_idx;

CREATE INDEX CONCURRENTLY agents_root_profile_state_created_idx
    ON agents(project_id, agent_profile_id, state, created_at, id)
    WHERE parent_agent_id IS NULL;

-- Active pages sort by creation time. Archived tree pages sort by archive
-- time. Split the state index into disjoint ranges, retaining the general
-- parent index from migration 35 for queries that include both states.
DROP INDEX CONCURRENTLY IF EXISTS agents_active_child_created_idx;

CREATE INDEX CONCURRENTLY agents_active_child_created_idx
    ON agents(project_id, parent_agent_id, created_at, id)
    WHERE parent_agent_id IS NOT NULL AND state = 'active';

DROP INDEX CONCURRENTLY IF EXISTS agents_archived_child_archived_idx;

CREATE INDEX CONCURRENTLY agents_archived_child_archived_idx
    ON agents(project_id, parent_agent_id, archived_at, id)
    WHERE parent_agent_id IS NOT NULL AND state = 'archived';
