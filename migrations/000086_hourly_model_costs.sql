-- +goose Up

SELECT pg_advisory_xact_lock(hashtextextended('daily_model_costs', 0));
SELECT pg_advisory_xact_lock(hashtextextended('hourly_model_costs', 0));

UPDATE pending_model_costs pending
SET configured_model_revision_id = call.configured_model_revision_id,
    hour = date_trunc('hour', call.created_at, 'UTC'),
    provider_reported_cost_usd = call.provider_reported_cost_usd,
    input_tokens_total = call.input_tokens_total, uncached_input_tokens = call.uncached_input_tokens,
    cache_read_input_tokens = call.cache_read_input_tokens, cache_write_input_tokens = call.cache_write_input_tokens,
    output_tokens_total = call.output_tokens_total, reasoning_output_tokens = call.reasoning_output_tokens
FROM model_call_contexts call
WHERE call.id = pending.model_call_context_id AND pending.hour IS NULL;

CREATE TABLE hourly_model_costs (
    org_id uuid NOT NULL,
    project_id uuid,
    agent_profile_id uuid,
    agent_id uuid,
    configured_model_revision_id uuid,
    hour timestamptz NOT NULL,
    effective_cost_usd numeric NOT NULL,
    provider_reported_cost_usd numeric NOT NULL DEFAULT 0,
    model_calls bigint NOT NULL DEFAULT 0,
    model_calls_with_effective_cost bigint NOT NULL DEFAULT 0,
    model_calls_with_reported_cost bigint NOT NULL DEFAULT 0,
    input_tokens_total bigint NOT NULL DEFAULT 0,
    uncached_input_tokens bigint NOT NULL DEFAULT 0,
    cache_read_input_tokens bigint NOT NULL DEFAULT 0,
    cache_write_input_tokens bigint NOT NULL DEFAULT 0,
    output_tokens_total bigint NOT NULL DEFAULT 0,
    reasoning_output_tokens bigint NOT NULL DEFAULT 0,
    CHECK (hour = date_trunc('hour', hour, 'UTC')),
    CHECK (
        effective_cost_usd <> 'NaN'::numeric AND effective_cost_usd <> 'Infinity'::numeric AND effective_cost_usd >= 0
        AND provider_reported_cost_usd <> 'NaN'::numeric AND provider_reported_cost_usd <> 'Infinity'::numeric
        AND provider_reported_cost_usd >= 0
    ),
    CHECK (
        model_calls_with_effective_cost BETWEEN 0 AND model_calls
        AND model_calls_with_reported_cost BETWEEN 0 AND model_calls
        AND least(input_tokens_total, uncached_input_tokens, cache_read_input_tokens, cache_write_input_tokens,
            output_tokens_total, reasoning_output_tokens) >= 0
    ),
    CHECK (num_nonnulls(agent_profile_id, agent_id) <= 1),
    CHECK (project_id IS NOT NULL OR num_nonnulls(agent_profile_id, agent_id) = 0),
    CHECK ((agent_id IS NULL) = (configured_model_revision_id IS NULL))
);

INSERT INTO hourly_model_costs(
    org_id, project_id, agent_profile_id, agent_id, configured_model_revision_id, hour, effective_cost_usd,
    provider_reported_cost_usd, model_calls, model_calls_with_effective_cost, model_calls_with_reported_cost,
    input_tokens_total, uncached_input_tokens, cache_read_input_tokens, cache_write_input_tokens,
    output_tokens_total, reasoning_output_tokens
)
SELECT call.org_id, scope.project_id, scope.agent_profile_id, scope.agent_id, scope.configured_model_revision_id,
       date_trunc('hour', call.created_at, 'UTC'),
       coalesce(sum(coalesce(call.effective_cost_usd, call.provider_reported_cost_usd)), 0),
       coalesce(sum(call.provider_reported_cost_usd), 0),
       count(*), count(coalesce(call.effective_cost_usd, call.provider_reported_cost_usd)),
       count(call.provider_reported_cost_usd),
       sum(coalesce(call.input_tokens_total, coalesce(call.uncached_input_tokens, 0)::bigint
           + coalesce(call.cache_read_input_tokens, 0) + coalesce(call.cache_write_input_tokens, 0))),
       coalesce(sum(call.uncached_input_tokens), 0),
       coalesce(sum(call.cache_read_input_tokens), 0), coalesce(sum(call.cache_write_input_tokens), 0),
       sum(coalesce(call.output_tokens_total, call.reasoning_output_tokens, 0)),
       coalesce(sum(call.reasoning_output_tokens), 0)
FROM model_call_contexts call
JOIN agents agent ON agent.project_id = call.project_id AND agent.id = call.agent_id
JOIN agents root ON root.project_id = agent.project_id AND root.id = agent.root_agent_id
CROSS JOIN LATERAL (VALUES
    (NULL::uuid, NULL::uuid, NULL::uuid, NULL::uuid, true),
    (call.project_id, NULL, NULL, NULL, true),
    (call.project_id, root.agent_profile_id, NULL, NULL, root.agent_profile_id IS NOT NULL),
    (call.project_id, NULL, call.agent_id, call.configured_model_revision_id, true)
) scope(project_id, agent_profile_id, agent_id, configured_model_revision_id, applies)
WHERE scope.applies
  AND num_nonnulls(call.input_tokens_total, call.uncached_input_tokens, call.cache_read_input_tokens,
      call.cache_write_input_tokens, call.output_tokens_total, call.reasoning_output_tokens,
      call.provider_reported_cost_usd) > 0
  AND NOT EXISTS (SELECT 1 FROM pending_model_costs pending WHERE pending.model_call_context_id = call.id)
GROUP BY call.org_id, scope.project_id, scope.agent_profile_id, scope.agent_id, scope.configured_model_revision_id,
         date_trunc('hour', call.created_at, 'UTC');

CREATE UNIQUE INDEX hourly_model_costs_scope_hour_idx
    ON hourly_model_costs(org_id, project_id, agent_profile_id, agent_id, hour, configured_model_revision_id)
    INCLUDE (effective_cost_usd) NULLS NOT DISTINCT;

CREATE INDEX hourly_model_costs_agent_usage_idx ON hourly_model_costs(org_id, hour) WHERE agent_id IS NOT NULL;

ANALYZE hourly_model_costs;

CREATE VIEW hourly_model_costs_with_pending AS
SELECT org_id, project_id, agent_profile_id, agent_id, configured_model_revision_id, hour, effective_cost_usd,
       provider_reported_cost_usd, model_calls, model_calls_with_effective_cost, model_calls_with_reported_cost,
       input_tokens_total, uncached_input_tokens, cache_read_input_tokens, cache_write_input_tokens,
       output_tokens_total, reasoning_output_tokens
FROM hourly_model_costs
UNION ALL
SELECT org_id, project_id, agent_profile_id, agent_id, configured_model_revision_id, hour,
       coalesce(effective_cost_usd, 0)::numeric, coalesce(provider_reported_cost_usd, 0)::numeric, 1::bigint,
       (effective_cost_usd IS NOT NULL)::integer::bigint, (provider_reported_cost_usd IS NOT NULL)::integer::bigint,
       coalesce(input_tokens_total, coalesce(uncached_input_tokens, 0)::bigint
           + coalesce(cache_read_input_tokens, 0) + coalesce(cache_write_input_tokens, 0)),
       coalesce(uncached_input_tokens, 0)::bigint,
       coalesce(cache_read_input_tokens, 0)::bigint, coalesce(cache_write_input_tokens, 0)::bigint,
       coalesce(output_tokens_total, reasoning_output_tokens, 0)::bigint, coalesce(reasoning_output_tokens, 0)::bigint
FROM (
    SELECT org_id, NULL::uuid AS project_id, NULL::uuid AS agent_profile_id, NULL::uuid AS agent_id,
           NULL::uuid AS configured_model_revision_id, hour, effective_cost_usd, provider_reported_cost_usd,
           input_tokens_total, uncached_input_tokens, cache_read_input_tokens, cache_write_input_tokens,
           output_tokens_total, reasoning_output_tokens
    FROM pending_model_costs
    UNION ALL
    SELECT org_id, project_id, NULL::uuid, NULL::uuid, NULL::uuid, hour, effective_cost_usd,
           provider_reported_cost_usd, input_tokens_total, uncached_input_tokens, cache_read_input_tokens,
           cache_write_input_tokens, output_tokens_total, reasoning_output_tokens
    FROM pending_model_costs
    UNION ALL
    SELECT org_id, project_id, agent_profile_id, NULL::uuid, NULL::uuid, hour, effective_cost_usd,
           provider_reported_cost_usd, input_tokens_total, uncached_input_tokens, cache_read_input_tokens,
           cache_write_input_tokens, output_tokens_total, reasoning_output_tokens
    FROM pending_model_costs
    WHERE agent_profile_id IS NOT NULL
    UNION ALL
    SELECT org_id, project_id, NULL::uuid, agent_id, configured_model_revision_id, hour, effective_cost_usd,
           provider_reported_cost_usd, input_tokens_total, uncached_input_tokens, cache_read_input_tokens,
           cache_write_input_tokens, output_tokens_total, reasoning_output_tokens
    FROM pending_model_costs
) pending;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION budget_interval_cost(
    p_org_id uuid, p_project_id uuid, p_agent_profile_id uuid, p_agent_id uuid, p_interval text
)
RETURNS TABLE (effective_cost_usd numeric)
LANGUAGE sql STABLE PARALLEL SAFE
AS $$
    SELECT coalesce(CASE
        WHEN p_agent_id IS NOT NULL THEN (
            SELECT sum(cost.effective_cost_usd) FROM agents family
            JOIN hourly_model_costs cost ON cost.org_id = p_org_id AND cost.project_id = family.project_id
              AND cost.agent_profile_id IS NULL AND cost.agent_id = family.id AND cost.hour >= bounds.since
            WHERE family.project_id = p_project_id AND family.root_agent_id = p_agent_id
        )
        WHEN p_agent_profile_id IS NOT NULL THEN (
            SELECT sum(cost.effective_cost_usd) FROM hourly_model_costs cost
            WHERE cost.org_id = p_org_id AND cost.project_id = p_project_id
              AND cost.agent_profile_id = p_agent_profile_id AND cost.agent_id IS NULL
              AND cost.hour >= bounds.since
        )
        WHEN p_project_id IS NOT NULL THEN (
            SELECT sum(cost.effective_cost_usd) FROM hourly_model_costs cost
            WHERE cost.org_id = p_org_id AND cost.project_id = p_project_id
              AND cost.agent_profile_id IS NULL AND cost.agent_id IS NULL AND cost.hour >= bounds.since
        )
        ELSE (
            SELECT sum(cost.effective_cost_usd) FROM hourly_model_costs cost
            WHERE cost.org_id = p_org_id AND cost.project_id IS NULL
              AND cost.agent_profile_id IS NULL AND cost.agent_id IS NULL AND cost.hour >= bounds.since
        )
    END, 0) + coalesce((
        SELECT sum(pending.effective_cost_usd) FROM pending_model_costs pending
        WHERE pending.org_id = p_org_id
          AND (p_project_id IS NULL OR pending.project_id = p_project_id)
          AND (p_agent_profile_id IS NULL OR pending.agent_profile_id = p_agent_profile_id)
          AND (p_agent_id IS NULL OR pending.agent_id IN (
              SELECT family.id FROM agents family
              WHERE family.project_id = p_project_id AND family.root_agent_id = p_agent_id
          ))
          AND pending.hour >= bounds.since
    ), 0)
    FROM (
        SELECT CASE p_interval
            WHEN 'day' THEN date_trunc('day', statement_timestamp(), 'UTC')
            WHEN 'week' THEN date_trunc('week', statement_timestamp(), 'UTC')
            WHEN 'month' THEN date_trunc('month', statement_timestamp(), 'UTC')
            ELSE '-infinity'::timestamptz
        END AS since
    ) bounds
$$;
-- +goose StatementEnd

DROP INDEX daily_model_costs_scope_day_idx;
