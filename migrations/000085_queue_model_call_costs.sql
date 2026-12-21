-- +goose Up

ALTER TABLE model_call_contexts
    DROP CONSTRAINT model_call_contexts_check1,
    ADD CONSTRAINT model_call_contexts_input_split CHECK (
        input_tokens_total IS NULL
        OR input_tokens_total = coalesce(uncached_input_tokens, 0) + coalesce(cache_read_input_tokens, 0)
            + coalesce(cache_write_input_tokens, 0)
        OR (
            num_nulls(uncached_input_tokens, cache_read_input_tokens, cache_write_input_tokens) > 0
            AND input_tokens_total >= coalesce(uncached_input_tokens, 0) + coalesce(cache_read_input_tokens, 0)
                + coalesce(cache_write_input_tokens, 0)
        )
    ) NOT VALID;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION enforce_model_call_context_transition()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    receipt_columns constant text[] := ARRAY[
        'api_format', 'api_variant', 'provider_response_id',
        'input_tokens_total', 'uncached_input_tokens', 'cache_read_input_tokens',
        'cache_write_input_tokens', 'output_tokens_total', 'reasoning_output_tokens',
        'provider_reported_cost_usd', 'effective_cost_usd', 'effective_cost_kind'
    ];
    generation_columns constant text[] := ARRAY['api_format', 'api_variant', 'provider_response_id'];
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'model_call_contexts are immutable'
            USING ERRCODE = '25006';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.state <> 'started' THEN
            RAISE EXCEPTION 'model_call_contexts must be inserted in started state'
                USING ERRCODE = '23514';
        END IF;
        IF num_nonnulls(NEW.input_tokens_total, NEW.uncached_input_tokens, NEW.cache_read_input_tokens,
            NEW.cache_write_input_tokens, NEW.output_tokens_total, NEW.reasoning_output_tokens,
            NEW.provider_reported_cost_usd, NEW.effective_cost_usd, NEW.effective_cost_kind) > 0 THEN
            RAISE EXCEPTION 'model_call_contexts must be inserted without usage or cost'
                USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;

    IF OLD.id IS DISTINCT FROM NEW.id
       OR OLD.org_id IS DISTINCT FROM NEW.org_id
       OR OLD.project_id IS DISTINCT FROM NEW.project_id
       OR OLD.agent_id IS DISTINCT FROM NEW.agent_id
       OR OLD.operation_kind IS DISTINCT FROM NEW.operation_kind
       OR OLD.attempt_number IS DISTINCT FROM NEW.attempt_number
       OR OLD.agent_config_id IS DISTINCT FROM NEW.agent_config_id
       OR OLD.configured_model_revision_id IS DISTINCT FROM NEW.configured_model_revision_id
       OR OLD.input_event_sequence IS DISTINCT FROM NEW.input_event_sequence
       OR OLD.source_event_sequence_end IS DISTINCT FROM NEW.source_event_sequence_end
       OR OLD.runtime_lock_id IS DISTINCT FROM NEW.runtime_lock_id
       OR OLD.created_at IS DISTINCT FROM NEW.created_at THEN
        RAISE EXCEPTION 'model_call_context identity and runtime ownership are immutable'
            USING ERRCODE = '25006';
    END IF;

    IF OLD.state = 'started' AND NEW.state = 'started'
       AND (to_jsonb(OLD) - generation_columns) = (to_jsonb(NEW) - generation_columns)
       AND ((OLD.api_format = '' AND OLD.provider_response_id = '' AND NEW.provider_response_id <> '')
            OR (NEW.api_format = '' AND NEW.api_variant = '' AND NEW.provider_response_id = '')) THEN
        RETURN NEW;
    END IF;

    IF OLD.state IN ('failed', 'canceled')
       AND (to_jsonb(OLD) - receipt_columns) = (to_jsonb(NEW) - receipt_columns)
       AND (OLD.api_format = '' OR OLD.api_format = NEW.api_format)
       AND (OLD.api_variant = '' OR OLD.api_variant = NEW.api_variant)
       AND (OLD.provider_response_id = '' OR OLD.provider_response_id = NEW.provider_response_id)
       AND num_nonnulls(OLD.input_tokens_total, OLD.uncached_input_tokens, OLD.cache_read_input_tokens,
            OLD.cache_write_input_tokens, OLD.output_tokens_total, OLD.reasoning_output_tokens,
            OLD.provider_reported_cost_usd, OLD.effective_cost_usd, OLD.effective_cost_kind) = 0 THEN
        RETURN NEW;
    END IF;

    IF OLD.state IN ('succeeded', 'failed', 'canceled') THEN
        RAISE EXCEPTION 'terminal model_call_contexts are immutable'
            USING ERRCODE = '25006';
    END IF;

    IF OLD.state <> 'started' OR NEW.state NOT IN ('succeeded', 'failed', 'canceled') THEN
        RAISE EXCEPTION 'invalid model_call_context transition % -> %', OLD.state, NEW.state
            USING ERRCODE = '23514';
    END IF;

    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION queue_model_call_cost() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO pending_model_costs(
        model_call_context_id, org_id, project_id, agent_profile_id, agent_id, configured_model_revision_id, hour,
        effective_cost_usd, provider_reported_cost_usd, input_tokens_total, uncached_input_tokens,
        cache_read_input_tokens, cache_write_input_tokens, output_tokens_total, reasoning_output_tokens
    )
    SELECT NEW.id, NEW.org_id, NEW.project_id, root.agent_profile_id, NEW.agent_id, NEW.configured_model_revision_id,
           date_trunc('hour', NEW.created_at, 'UTC'), coalesce(NEW.effective_cost_usd, NEW.provider_reported_cost_usd),
           NEW.provider_reported_cost_usd, NEW.input_tokens_total, NEW.uncached_input_tokens,
           NEW.cache_read_input_tokens, NEW.cache_write_input_tokens, NEW.output_tokens_total,
           NEW.reasoning_output_tokens
    FROM agents agent
    JOIN agents root ON root.project_id = agent.project_id AND root.id = agent.root_agent_id
    WHERE agent.project_id = NEW.project_id AND agent.id = NEW.agent_id
    ON CONFLICT (model_call_context_id) DO UPDATE
    SET configured_model_revision_id = EXCLUDED.configured_model_revision_id, hour = EXCLUDED.hour,
        provider_reported_cost_usd = EXCLUDED.provider_reported_cost_usd,
        input_tokens_total = EXCLUDED.input_tokens_total, uncached_input_tokens = EXCLUDED.uncached_input_tokens,
        cache_read_input_tokens = EXCLUDED.cache_read_input_tokens,
        cache_write_input_tokens = EXCLUDED.cache_write_input_tokens,
        output_tokens_total = EXCLUDED.output_tokens_total, reasoning_output_tokens = EXCLUDED.reasoning_output_tokens
    WHERE pending_model_costs.hour IS NULL;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER model_call_contexts_queue_cost
    AFTER UPDATE OF input_tokens_total, uncached_input_tokens, cache_read_input_tokens, cache_write_input_tokens,
        output_tokens_total, reasoning_output_tokens, provider_reported_cost_usd ON model_call_contexts
    FOR EACH ROW
    WHEN (
        num_nonnulls(OLD.input_tokens_total, OLD.uncached_input_tokens, OLD.cache_read_input_tokens,
            OLD.cache_write_input_tokens, OLD.output_tokens_total, OLD.reasoning_output_tokens,
            OLD.provider_reported_cost_usd) = 0
        AND num_nonnulls(NEW.input_tokens_total, NEW.uncached_input_tokens, NEW.cache_read_input_tokens,
            NEW.cache_write_input_tokens, NEW.output_tokens_total, NEW.reasoning_output_tokens,
            NEW.provider_reported_cost_usd) > 0
    )
    EXECUTE FUNCTION queue_model_call_cost();

ALTER TABLE pending_model_costs
    ALTER COLUMN effective_cost_usd DROP NOT NULL,
    ALTER COLUMN day DROP NOT NULL,
    ADD COLUMN configured_model_revision_id uuid,
    ADD COLUMN hour timestamptz,
    ADD COLUMN provider_reported_cost_usd numeric(30, 15),
    ADD COLUMN input_tokens_total integer,
    ADD COLUMN uncached_input_tokens integer,
    ADD COLUMN cache_read_input_tokens integer,
    ADD COLUMN cache_write_input_tokens integer,
    ADD COLUMN output_tokens_total integer,
    ADD COLUMN reasoning_output_tokens integer;
