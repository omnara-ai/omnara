-- +goose NO TRANSACTION
-- +goose Up

-- A failed concurrent build in migration 109 can be retried while the
-- previous indexes are still available to readers.
DROP INDEX CONCURRENTLY IF EXISTS agents_root_project_profile_idx;

DROP INDEX CONCURRENTLY IF EXISTS agents_parent_state_archived_idx;
