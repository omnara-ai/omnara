-- +goose NO TRANSACTION
-- +goose Up

DROP INDEX CONCURRENTLY IF EXISTS tool_calls_program_key_idx;

CREATE UNIQUE INDEX CONCURRENTLY tool_calls_program_key_idx
    ON tool_calls(agent_id, provider_call_id) WHERE caller = 'program';

DROP INDEX CONCURRENTLY IF EXISTS tool_calls_program_parent_idx;

CREATE INDEX CONCURRENTLY tool_calls_program_parent_idx
    ON tool_calls(agent_id, parent_tool_call_id, created_at, id) WHERE caller = 'program';

DROP INDEX CONCURRENTLY IF EXISTS tool_calls_program_running_idx;

-- Only running calls can be lost by their server; calls waiting for approval, a
-- custom result, or a server to claim them never need cleanup.
CREATE INDEX CONCURRENTLY tool_calls_program_running_idx ON tool_calls(program_claim_expires_at, id)
    WHERE caller = 'program' AND state = 'running';

DROP INDEX CONCURRENTLY IF EXISTS tool_calls_program_runnable_idx;

CREATE INDEX CONCURRENTLY tool_calls_program_runnable_idx ON tool_calls(created_at, id)
    WHERE caller = 'program'
        AND (state = 'awaiting_authorization' OR (state = 'ready' AND type <> 'custom'));

ALTER TABLE tool_calls VALIDATE CONSTRAINT tool_calls_caller_shape;

ALTER TABLE tool_calls VALIDATE CONSTRAINT tool_calls_program_process_fkey;

ALTER TABLE content_blocks VALIDATE CONSTRAINT content_blocks_tool_call_model_output_fkey;

ALTER TABLE agent_interactions VALIDATE CONSTRAINT agent_interactions_resolved_by_actor_id_fkey;

ALTER TABLE agent_interactions VALIDATE CONSTRAINT agent_interactions_resolved_by_actor_check;
