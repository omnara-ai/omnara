-- +goose NO TRANSACTION
-- +goose Up

DROP INDEX CONCURRENTLY IF EXISTS tool_calls_agent_model_output_uniq;

CREATE UNIQUE INDEX CONCURRENTLY tool_calls_agent_model_output_uniq
    ON tool_calls(agent_id, model_output_id, id);
