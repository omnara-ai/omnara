-- +goose NO TRANSACTION
-- +goose Up

DROP INDEX CONCURRENTLY IF EXISTS tool_call_results_agent_succeeded_idx;

CREATE INDEX CONCURRENTLY tool_call_results_agent_succeeded_idx
    ON tool_call_results(agent_id, completed_at DESC, id DESC)
    WHERE outcome = 'succeeded';
