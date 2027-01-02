-- +goose NO TRANSACTION
-- +goose Up

-- The retired overview counted content across projects. Under stale statistics
-- this partial index can attract a full scan for a single agent's backlog.
-- Live backlog reads have an agent-leading index in migration 53.
DROP INDEX CONCURRENTLY IF EXISTS agent_inputs_content_project_queued_idx;
