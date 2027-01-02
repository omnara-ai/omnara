-- +goose NO TRANSACTION
-- +goose Up

DROP INDEX CONCURRENTLY IF EXISTS context_checkpoints_agent_frontier_idx;

CREATE INDEX CONCURRENTLY context_checkpoints_agent_frontier_idx
    ON context_checkpoints(agent_id, summarized_through_event_sequence DESC) INCLUDE (id);
