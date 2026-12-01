-- +goose Up

-- Drop the old unnamed CHECK on tool_calls that ties running to runtime_lock_id.
-- The rule is now embedded in tool_calls_caller_shape (model branch only).
-- +goose StatementBegin
DO $$
DECLARE
    con_name text;
BEGIN
    SELECT conname INTO con_name
    FROM pg_constraint
    WHERE conrelid = 'tool_calls'::regclass
      AND contype = 'c'
      AND pg_get_constraintdef(oid) ~ 'running.*runtime_lock_id'
      AND pg_get_constraintdef(oid) NOT LIKE '%caller%';
    IF con_name IS NOT NULL THEN
        EXECUTE format('ALTER TABLE tool_calls DROP CONSTRAINT %I', con_name);
    END IF;
END;
$$;
-- +goose StatementEnd

ALTER TABLE tool_calls
    ALTER COLUMN model_output_id DROP NOT NULL,
    ADD COLUMN caller text NOT NULL DEFAULT 'model',
    ADD COLUMN parent_tool_call_id uuid,
    ADD COLUMN program_claim_id uuid,
    ADD COLUMN program_claim_expires_at timestamptz,
    ADD CONSTRAINT tool_calls_caller_shape CHECK (
        (caller = 'model' AND model_output_id IS NOT NULL AND parent_tool_call_id IS NULL
            AND program_claim_id IS NULL AND program_claim_expires_at IS NULL
            AND ((state = 'running') = (runtime_lock_id IS NOT NULL)))
        OR (caller = 'program' AND model_output_id IS NULL AND parent_tool_call_id IS NOT NULL
            AND runtime_lock_id IS NULL AND state <> 'waiting'
            AND (program_claim_id IS NULL) = (program_claim_expires_at IS NULL)
            AND (program_claim_id IS NOT NULL OR state <> 'running')
            AND (program_claim_id IS NULL OR state IN ('awaiting_authorization', 'ready', 'running')))
    ) NOT VALID,
    ADD CONSTRAINT tool_calls_program_process_fkey
        FOREIGN KEY (agent_id, parent_tool_call_id) REFERENCES processes(agent_id, tool_call_id) NOT VALID,
    ADD CONSTRAINT tool_calls_agent_model_output_uniq UNIQUE USING INDEX tool_calls_agent_model_output_uniq;

-- Replace the simple (agent_id, tool_call_id) FK on content_blocks with one that also
-- carries owner_model_output_id.  Under MATCH SIMPLE any NULL column skips the check,
-- so only tool_call content blocks (where both owner_model_output_id and tool_call_id
-- are NOT NULL) are verified.  Because program tool calls have model_output_id IS NULL
-- they can never match, structurally preventing content_blocks for program calls.
ALTER TABLE content_blocks
    DROP CONSTRAINT content_blocks_agent_id_tool_call_id_fkey,
    ADD CONSTRAINT content_blocks_tool_call_model_output_fkey
        FOREIGN KEY (agent_id, owner_model_output_id, tool_call_id)
        REFERENCES tool_calls(agent_id, model_output_id, id) NOT VALID;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION enforce_tool_call_transition()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.state <> 'awaiting_authorization' THEN
            RAISE EXCEPTION 'tool_calls must be inserted in awaiting_authorization state'
                USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;

    IF NEW.state = 'running' AND NEW.caller = 'model' AND NOT EXISTS (
        SELECT 1
        FROM agent_runtime_locks runtime_lock
        WHERE runtime_lock.agent_id = NEW.agent_id
          AND runtime_lock.id = NEW.runtime_lock_id
    ) THEN
        RAISE EXCEPTION 'running model tool_call must be owned by its agent runtime lock'
            USING ERRCODE = '23514';
    END IF;

    -- A program call's claim names the server that may run it.  A live claim cannot be
    -- taken over, and a call starts only under the live claim that already holds it, so
    -- a server that lost its claim can never begin running the call.
    IF NEW.caller = 'program' AND OLD.program_claim_id IS NOT NULL
        AND NEW.program_claim_id IS NOT NULL
        AND NEW.program_claim_id IS DISTINCT FROM OLD.program_claim_id
        AND OLD.program_claim_expires_at > statement_timestamp() THEN
        RAISE EXCEPTION 'program tool_call claim is still held'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.caller = 'program' AND NEW.state = 'running' AND OLD.state <> 'running' AND (
        OLD.program_claim_id IS NULL
        OR NEW.program_claim_id IS DISTINCT FROM OLD.program_claim_id
        OR OLD.program_claim_expires_at <= statement_timestamp()
    ) THEN
        RAISE EXCEPTION 'program tool_call must start under its live claim'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.state IS NOT DISTINCT FROM OLD.state THEN
        IF NEW.runtime_lock_id IS DISTINCT FROM OLD.runtime_lock_id THEN
            RAISE EXCEPTION 'tool_call runtime ownership may change only with state'
                USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;

    IF OLD.state = 'completed' THEN
        RAISE EXCEPTION 'completed tool_calls are immutable'
            USING ERRCODE = '25006';
    END IF;

    IF NOT (
        (OLD.state = 'awaiting_authorization' AND NEW.state IN ('awaiting_permission', 'ready', 'completed'))
        OR (OLD.state = 'awaiting_permission' AND NEW.state IN ('ready', 'completed'))
        OR (OLD.state = 'ready' AND NEW.state IN ('running', 'waiting', 'completed'))
        OR (OLD.state = 'running' AND NEW.state IN ('ready', 'waiting', 'completed'))
        OR (OLD.state = 'waiting' AND NEW.state = 'completed')
    ) THEN
        RAISE EXCEPTION 'invalid tool_call transition % -> %', OLD.state, NEW.state
            USING ERRCODE = '23514';
    END IF;

    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION enforce_program_tool_call_parent()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM tool_calls parent
        WHERE parent.agent_id = NEW.agent_id AND parent.id = NEW.parent_tool_call_id
          AND parent.caller = 'model'
    ) THEN
        RAISE EXCEPTION 'program tool call % requires a model-called parent', NEW.id
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tool_calls_program_parent_valid
BEFORE INSERT ON tool_calls
FOR EACH ROW WHEN (NEW.caller = 'program')
EXECUTE FUNCTION enforce_program_tool_call_parent();

DROP TRIGGER tool_call_facts_immutable ON tool_calls;
CREATE TRIGGER tool_call_facts_immutable
BEFORE UPDATE OF
    id, project_id, agent_id, model_output_id, provider_call_id,
    name, input, type, created_at, caller, parent_tool_call_id
OR DELETE ON tool_calls
FOR EACH ROW EXECUTE FUNCTION prevent_tool_call_fact_mutation();

-- Remove the program branch from the content block check.  The FK on content_blocks now
-- structurally prevents content blocks for program calls, and the WHEN clause on the
-- trigger skips program inserts entirely.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION enforce_tool_call_content_block()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM content_blocks block
        WHERE block.agent_id = NEW.agent_id
          AND block.owner_kind = 'model_output'
          AND block.owner_model_output_id = NEW.model_output_id
          AND block.block_kind = 'tool_call'
          AND block.tool_call_id = NEW.id
    ) THEN
        RAISE EXCEPTION 'tool call % must have exactly one matching model-output content block', NEW.id
            USING ERRCODE = '23514';
    END IF;

    RETURN NEW;
END;
$$;
-- +goose StatementEnd

DROP TRIGGER tool_call_content_block_required ON tool_calls;
CREATE CONSTRAINT TRIGGER tool_call_content_block_required
AFTER INSERT ON tool_calls
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW WHEN (NEW.caller = 'model')
EXECUTE FUNCTION enforce_tool_call_content_block();

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION enforce_tool_call_result_typed_event()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    has_event boolean;
BEGIN
    SELECT EXISTS (
        SELECT 1
        FROM agent_events event
        WHERE event.agent_id = NEW.agent_id
          AND event.tool_call_result_id = NEW.id
          AND event.event_kind = 'tool_result'
    ) INTO has_event;

    IF EXISTS (
        SELECT 1 FROM tool_calls call
        WHERE call.agent_id = NEW.agent_id AND call.id = NEW.tool_call_id AND call.caller = 'program'
    ) THEN
        IF has_event THEN
            RAISE EXCEPTION 'program tool call result % must not have an agent event', NEW.id
                USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;

    IF NOT has_event THEN
        RAISE EXCEPTION 'tool call result % must have a typed tool_result agent event', NEW.id
            USING ERRCODE = '23514';
    END IF;

    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- Model calls and program calls reach their source model output differently, so each
-- has its own branch.  Filters on the call (id, agent, parent) and on its source event
-- (turn, sequence) push into both branches and use indexes; neither branch hides the
-- join key behind an expression.  Branches with joins are not flattened into the
-- outer query, so callers that look calls up from another table join through
-- LATERAL ... LIMIT 1 to keep the lookup parameterized.
CREATE OR REPLACE VIEW tool_call_read_projection AS
SELECT tool_call.id,
       tool_call.project_id,
       tool_call.agent_id,
       source_event.turn_id,
       source_event.id AS source_event_id,
       source_event.sequence AS source_event_sequence,
       model_output.model_call_context_id,
       tool_call.model_output_id,
       tool_call.provider_call_id,
       tool_call.name,
       tool_call.input,
       tool_call.type,
       tool_call.state,
       tool_call.runtime_lock_id,
       tool_call.created_at,
       tool_call.caller,
       tool_call.parent_tool_call_id
FROM tool_calls tool_call
JOIN model_outputs model_output ON model_output.agent_id = tool_call.agent_id
  AND model_output.id = tool_call.model_output_id
JOIN agent_events source_event ON source_event.agent_id = tool_call.agent_id
  AND source_event.model_output_id = tool_call.model_output_id
  AND source_event.event_kind = 'model_output'
WHERE tool_call.caller = 'model'
UNION ALL
SELECT tool_call.id,
       tool_call.project_id,
       tool_call.agent_id,
       source_event.turn_id,
       source_event.id,
       source_event.sequence,
       model_output.model_call_context_id,
       tool_call.model_output_id,
       tool_call.provider_call_id,
       tool_call.name,
       tool_call.input,
       tool_call.type,
       tool_call.state,
       tool_call.runtime_lock_id,
       tool_call.created_at,
       tool_call.caller,
       tool_call.parent_tool_call_id
FROM tool_calls tool_call
JOIN tool_calls parent ON parent.agent_id = tool_call.agent_id
  AND parent.id = tool_call.parent_tool_call_id
JOIN model_outputs model_output ON model_output.agent_id = parent.agent_id
  AND model_output.id = parent.model_output_id
JOIN agent_events source_event ON source_event.agent_id = parent.agent_id
  AND source_event.model_output_id = parent.model_output_id
  AND source_event.event_kind = 'model_output'
WHERE tool_call.caller = 'program';

ALTER TABLE agent_interactions
    ADD COLUMN resolved_by_actor_id uuid,
    ADD CONSTRAINT agent_interactions_resolved_by_actor_id_fkey
        FOREIGN KEY (project_id, resolved_by_actor_id) REFERENCES actors(project_id, id) NOT VALID,
    ADD CONSTRAINT agent_interactions_resolved_by_actor_check CHECK (
        resolved_by_actor_id IS NULL OR (state = 'resolved' AND resolved_by_input_id IS NULL)
    ) NOT VALID;

CREATE OR REPLACE VIEW agent_interaction_read_projection AS
SELECT interaction.id,
       tool_call.project_id,
       interaction.agent_id,
       tool_call.turn_id,
       tool_call.model_call_context_id,
       interaction.tool_call_id,
       tool_call.provider_call_id,
       interaction.interaction_kind,
       interaction.state,
       interaction.request,
       interaction.resolution,
       interaction.resolved_by_input_id,
       interaction.created_at,
       interaction.resolved_at,
       interaction.destination,
       interaction.presentation_receipt,
       interaction.resolved_by_actor_id
FROM agent_interactions interaction
CROSS JOIN LATERAL (
    SELECT call.project_id, call.turn_id, call.model_call_context_id, call.provider_call_id
    FROM tool_call_read_projection call
    WHERE call.agent_id = interaction.agent_id
      AND call.id = interaction.tool_call_id
    LIMIT 1
) tool_call;
