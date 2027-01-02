-- +goose NO TRANSACTION
-- +goose Up

-- Migrations 110 and 111 cover the state-specific child pages. Retire
-- the previous index only once both concurrent builds have succeeded.
DROP INDEX CONCURRENTLY IF EXISTS agents_parent_state_archived_idx;
