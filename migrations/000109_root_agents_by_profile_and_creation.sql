-- +goose NO TRANSACTION
-- +goose Up

-- A peer page must be able to seek past the cursor without walking every
-- subagent that shares the profile. Keep the project/profile prefix for
-- overview counts and retire its narrower index only after the build.
DROP INDEX CONCURRENTLY IF EXISTS agents_root_profile_state_created_idx;

CREATE INDEX CONCURRENTLY agents_root_profile_state_created_idx
    ON agents(project_id, agent_profile_id, state, created_at, id)
    WHERE parent_agent_id IS NULL;

DROP INDEX CONCURRENTLY IF EXISTS agents_root_project_profile_idx;
