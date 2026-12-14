-- name: SumModelCallUsageByModel :many
-- @sqlc-vet-disable model-provider-configs-deleted-at configured-models-deleted-at
-- Usage must still resolve when the configured model or provider config is soft deleted.
SELECT revision.configured_model_id,
       configured_model.name AS configured_model_name,
       revision.provider_model_slug,
       provider_config.id AS model_provider_config_id,
       provider_config.name AS model_provider_config_name,
       sum(usage.model_calls)::bigint AS model_calls,
       sum(usage.model_calls_with_reported_cost)::bigint AS model_calls_with_reported_cost,
       sum(usage.model_calls_with_effective_cost)::bigint AS model_calls_with_effective_cost,
       sum(usage.input_tokens_total)::bigint AS input_tokens_total,
       sum(usage.uncached_input_tokens)::bigint AS uncached_input_tokens,
       sum(usage.cache_read_input_tokens)::bigint AS cache_read_input_tokens,
       sum(usage.cache_write_input_tokens)::bigint AS cache_write_input_tokens,
       sum(usage.output_tokens_total)::bigint AS output_tokens_total,
       sum(usage.reasoning_output_tokens)::bigint AS reasoning_output_tokens,
       sum(usage.provider_reported_cost_usd)::text AS provider_reported_cost_usd,
       sum(usage.effective_cost_usd)::text AS effective_cost_usd
FROM hourly_model_costs_with_pending usage
JOIN configured_model_revisions revision ON revision.org_id = usage.org_id
  AND revision.id = usage.configured_model_revision_id
JOIN configured_models configured_model ON configured_model.org_id = revision.org_id
  AND configured_model.id = revision.configured_model_id
JOIN model_provider_configs provider_config ON provider_config.org_id = revision.org_id
  AND provider_config.id = revision.model_provider_config_id
WHERE usage.org_id = sqlc.arg(org_id)
  AND usage.agent_profile_id IS NULL
  AND usage.agent_id IS NOT NULL
  AND (sqlc.narg(since)::timestamptz IS NULL OR usage.hour >= sqlc.narg(since)::timestamptz)
  AND (sqlc.narg(until)::timestamptz IS NULL OR usage.hour < sqlc.narg(until)::timestamptz)
  AND (sqlc.narg(project_id)::uuid IS NULL OR usage.project_id = sqlc.narg(project_id)::uuid)
  AND (
    sqlc.narg(include_project_ids)::uuid[] IS NULL
    OR usage.project_id = ANY(sqlc.narg(include_project_ids)::uuid[])
  )
  AND (
    sqlc.narg(exclude_project_ids)::uuid[] IS NULL
    OR usage.project_id <> ALL(sqlc.narg(exclude_project_ids)::uuid[])
  )
  AND (
    sqlc.narg(agent_profile_id)::uuid IS NULL
    OR usage.agent_id = ANY(ARRAY(
      SELECT member.id
      FROM agents root
      JOIN agents member ON member.project_id = root.project_id AND member.root_agent_id = root.id
      WHERE root.project_id = sqlc.narg(project_id)::uuid
        AND root.agent_profile_id = sqlc.narg(agent_profile_id)::uuid
        AND root.parent_agent_id IS NULL
        AND (sqlc.arg(include_profile_subagents)::boolean OR member.id = root.id)
    ))
  )
  AND (sqlc.narg(agent_ids)::uuid[] IS NULL OR usage.agent_id = ANY(sqlc.narg(agent_ids)::uuid[]))
GROUP BY revision.configured_model_id, configured_model.name, revision.provider_model_slug,
         provider_config.id, provider_config.name
ORDER BY provider_config.name, configured_model.name, revision.provider_model_slug;

-- name: SumModelCallUsageByBucket :many
-- @sqlc-vet-disable configured-models-deleted-at agent-profiles-deleted-at model-provider-configs-deleted-at projects-deleted-at
-- Usage must still resolve when its model, provider config, profile, or project is soft deleted.
-- Provider and project names tell apart same-named models and profiles.
WITH candidates AS NOT MATERIALIZED (
SELECT src.project_id, src.agent_id, src.configured_model_revision_id, src.hour, src.model_calls,
       src.model_calls_with_reported_cost, src.model_calls_with_effective_cost, src.input_tokens_total,
       src.uncached_input_tokens, src.cache_read_input_tokens, src.cache_write_input_tokens,
       src.output_tokens_total, src.reasoning_output_tokens, src.provider_reported_cost_usd,
       src.effective_cost_usd
FROM hourly_model_costs_with_pending src
WHERE src.org_id = sqlc.arg(org_id)
  AND src.agent_profile_id IS NULL
  AND src.agent_id IS NOT NULL
  AND src.hour >= sqlc.arg(since)::timestamptz
  AND src.hour < sqlc.arg(until)::timestamptz
  AND (sqlc.narg(project_ids)::uuid[] IS NULL OR src.project_id = ANY(sqlc.narg(project_ids)::uuid[]))
), scoped AS (
SELECT project_id, agent_id, configured_model_revision_id, hour, model_calls,
       model_calls_with_reported_cost, model_calls_with_effective_cost, input_tokens_total,
       uncached_input_tokens, cache_read_input_tokens, cache_write_input_tokens,
       output_tokens_total, reasoning_output_tokens, provider_reported_cost_usd,
       effective_cost_usd
FROM candidates
WHERE sqlc.narg(agent_profile_ids)::uuid[] IS NULL
UNION ALL
SELECT u.project_id, u.agent_id, u.configured_model_revision_id, u.hour, u.model_calls,
       u.model_calls_with_reported_cost, u.model_calls_with_effective_cost, u.input_tokens_total,
       u.uncached_input_tokens, u.cache_read_input_tokens, u.cache_write_input_tokens,
       u.output_tokens_total, u.reasoning_output_tokens, u.provider_reported_cost_usd,
       u.effective_cost_usd
FROM agents root
JOIN projects project ON project.id = root.project_id AND project.org_id = sqlc.arg(org_id)
CROSS JOIN LATERAL (
    SELECT a.id FROM agents a
    WHERE a.project_id = root.project_id AND a.root_agent_id = root.id
      AND (sqlc.arg(include_profile_subagents)::boolean OR a.id = root.id)
    ORDER BY a.id
) member
CROSS JOIN LATERAL (
    SELECT c.project_id, c.agent_id, c.configured_model_revision_id, c.hour, c.model_calls,
           c.model_calls_with_reported_cost, c.model_calls_with_effective_cost,
           c.input_tokens_total, c.uncached_input_tokens, c.cache_read_input_tokens,
           c.cache_write_input_tokens, c.output_tokens_total, c.reasoning_output_tokens,
           c.provider_reported_cost_usd, c.effective_cost_usd
    FROM candidates c
    WHERE c.project_id = root.project_id AND c.agent_id = member.id
    ORDER BY c.hour
) u
WHERE sqlc.narg(agent_profile_ids)::uuid[] IS NOT NULL
  AND root.parent_agent_id IS NULL
  AND root.agent_profile_id = ANY(sqlc.narg(agent_profile_ids)::uuid[])
  AND (sqlc.narg(project_ids)::uuid[] IS NULL OR root.project_id = ANY(sqlc.narg(project_ids)::uuid[]))
), usage_rollup AS MATERIALIZED (
SELECT width_bucket(usage.hour, sqlc.arg(bucket_starts)::timestamptz[])::integer AS bucket_number,
       usage.project_id,
       usage.agent_id,
       usage.configured_model_revision_id,
       sum(usage.model_calls)::bigint AS model_calls,
       sum(usage.model_calls_with_reported_cost)::bigint AS model_calls_with_reported_cost,
       sum(usage.model_calls_with_effective_cost)::bigint AS model_calls_with_effective_cost,
       sum(usage.input_tokens_total)::bigint AS input_tokens_total,
       sum(usage.uncached_input_tokens)::bigint AS uncached_input_tokens,
       sum(usage.cache_read_input_tokens)::bigint AS cache_read_input_tokens,
       sum(usage.cache_write_input_tokens)::bigint AS cache_write_input_tokens,
       sum(usage.output_tokens_total)::bigint AS output_tokens_total,
       sum(usage.reasoning_output_tokens)::bigint AS reasoning_output_tokens,
       sum(usage.provider_reported_cost_usd) AS provider_reported_cost_usd,
       sum(usage.effective_cost_usd) AS effective_cost_usd
FROM scoped usage
GROUP BY 1, 2, 3, 4
), agent_scope AS MATERIALIZED (
SELECT agent.id AS agent_id, agent.parent_agent_id IS NULL AS top_level, root.agent_profile_id
FROM agents agent
JOIN agents root ON root.project_id = agent.project_id AND root.id = agent.root_agent_id
WHERE agent.id IN (SELECT rollup.agent_id FROM usage_rollup rollup)
), profile_names AS MATERIALIZED (
SELECT profile.id AS agent_profile_id, profile.name AS agent_profile_name
FROM agent_profiles profile
WHERE profile.id = ANY(ARRAY(SELECT DISTINCT scope.agent_profile_id FROM agent_scope scope))
), model_names AS MATERIALIZED (
SELECT revision.id AS configured_model_revision_id, revision.configured_model_id,
       configured_model.name AS configured_model_name, provider_config.name AS model_provider_config_name
FROM configured_model_revisions revision
JOIN configured_models configured_model ON configured_model.org_id = revision.org_id
  AND configured_model.id = revision.configured_model_id
JOIN model_provider_configs provider_config ON provider_config.org_id = configured_model.org_id
  AND provider_config.id = configured_model.model_provider_config_id
WHERE revision.id = ANY(ARRAY(SELECT DISTINCT rollup.configured_model_revision_id FROM usage_rollup rollup))
), project_names AS MATERIALIZED (
SELECT project.id AS project_id, project.name AS project_name
FROM projects project
WHERE project.id = ANY(ARRAY(SELECT DISTINCT rollup.project_id FROM usage_rollup rollup))
)
SELECT usage.bucket_number,
       model.configured_model_id,
       model.configured_model_name,
       model.model_provider_config_name,
       scope.agent_profile_id,
       coalesce(profile.agent_profile_name, '')::text AS agent_profile_name,
       project.project_name,
       sum(usage.model_calls)::bigint AS model_calls,
       sum(usage.model_calls_with_reported_cost)::bigint AS model_calls_with_reported_cost,
       sum(usage.model_calls_with_effective_cost)::bigint AS model_calls_with_effective_cost,
       sum(usage.input_tokens_total)::bigint AS input_tokens_total,
       sum(usage.uncached_input_tokens)::bigint AS uncached_input_tokens,
       sum(usage.cache_read_input_tokens)::bigint AS cache_read_input_tokens,
       sum(usage.cache_write_input_tokens)::bigint AS cache_write_input_tokens,
       sum(usage.output_tokens_total)::bigint AS output_tokens_total,
       sum(usage.reasoning_output_tokens)::bigint AS reasoning_output_tokens,
       sum(usage.provider_reported_cost_usd)::text AS provider_reported_cost_usd,
       sum(usage.effective_cost_usd)::text AS effective_cost_usd,
       (SELECT count(*) FROM agent_scope WHERE agent_scope.top_level)::bigint AS active_agents
FROM usage_rollup usage
JOIN agent_scope scope ON scope.agent_id = usage.agent_id
JOIN model_names model ON model.configured_model_revision_id = usage.configured_model_revision_id
JOIN project_names project ON project.project_id = usage.project_id
LEFT JOIN profile_names profile ON profile.agent_profile_id = scope.agent_profile_id
GROUP BY usage.bucket_number, model.configured_model_id, model.configured_model_name, model.model_provider_config_name,
         scope.agent_profile_id, profile.agent_profile_name, usage.project_id, project.project_name
ORDER BY usage.bucket_number, model.configured_model_id, scope.agent_profile_id;

-- name: FirstModelCallUsageAt :one
SELECT usage.hour
FROM hourly_model_costs_with_pending usage
WHERE usage.org_id = sqlc.arg(org_id)
  AND usage.agent_profile_id IS NULL
  AND usage.agent_id IS NOT NULL
  AND (sqlc.narg(project_ids)::uuid[] IS NULL OR usage.project_id = ANY(sqlc.narg(project_ids)::uuid[]))
  AND usage.hour < sqlc.arg(until)::timestamptz
  AND (
    sqlc.narg(agent_profile_ids)::uuid[] IS NULL
    OR usage.agent_id = ANY(ARRAY(
      SELECT member.id
      FROM agents root
      JOIN agents member ON member.project_id = root.project_id AND member.root_agent_id = root.id
      WHERE (sqlc.narg(project_ids)::uuid[] IS NULL OR root.project_id = ANY(sqlc.narg(project_ids)::uuid[]))
        AND root.agent_profile_id = ANY(sqlc.narg(agent_profile_ids)::uuid[])
        AND root.parent_agent_id IS NULL
        AND (sqlc.arg(include_profile_subagents)::boolean OR member.id = root.id)
    ))
  )
ORDER BY usage.hour
LIMIT 1;

-- name: SumModelCallUsageByAgentProfile :many
-- Each profile's usage by its top-level agents and their subagents, for a page of profiles at once.
SELECT usage.agent_profile_id::uuid AS agent_profile_id,
       sum(usage.model_calls)::bigint AS model_calls,
       sum(usage.model_calls_with_reported_cost)::bigint AS model_calls_with_reported_cost,
       sum(usage.model_calls_with_effective_cost)::bigint AS model_calls_with_effective_cost,
       sum(usage.input_tokens_total)::bigint AS input_tokens_total,
       sum(usage.uncached_input_tokens)::bigint AS uncached_input_tokens,
       sum(usage.cache_read_input_tokens)::bigint AS cache_read_input_tokens,
       sum(usage.cache_write_input_tokens)::bigint AS cache_write_input_tokens,
       sum(usage.output_tokens_total)::bigint AS output_tokens_total,
       sum(usage.reasoning_output_tokens)::bigint AS reasoning_output_tokens,
       sum(usage.provider_reported_cost_usd)::text AS provider_reported_cost_usd,
       sum(usage.effective_cost_usd)::text AS effective_cost_usd
FROM hourly_model_costs_with_pending usage
WHERE usage.org_id = sqlc.arg(org_id)
  AND usage.project_id = ANY(sqlc.arg(project_ids)::uuid[])
  AND usage.agent_profile_id = ANY(sqlc.arg(agent_profile_ids)::uuid[])
  AND usage.agent_id IS NULL
  AND (sqlc.narg(since)::timestamptz IS NULL OR usage.hour >= sqlc.narg(since)::timestamptz)
GROUP BY usage.agent_profile_id;

-- name: SumModelCallUsageByAgentTree :many
-- Each agent's usage by itself and its subagents, for a page of agents at once.
WITH RECURSIVE agent_trees AS (
  SELECT agent.id, agent.id AS root_agent_id, 1 AS depth
  FROM agents agent
  WHERE agent.project_id = ANY(sqlc.arg(project_ids)::uuid[])
    AND agent.id = ANY(sqlc.arg(agent_ids)::uuid[])
  UNION ALL
  SELECT child.id, agent_trees.root_agent_id, agent_trees.depth + 1
  FROM agents child
  JOIN agent_trees ON child.parent_agent_id = agent_trees.id
  WHERE child.project_id = ANY(sqlc.arg(project_ids)::uuid[])
    AND agent_trees.depth < 64
)
SELECT agent_trees.root_agent_id::uuid AS agent_id,
       sum(usage.model_calls)::bigint AS model_calls,
       sum(usage.model_calls_with_reported_cost)::bigint AS model_calls_with_reported_cost,
       sum(usage.model_calls_with_effective_cost)::bigint AS model_calls_with_effective_cost,
       sum(usage.input_tokens_total)::bigint AS input_tokens_total,
       sum(usage.uncached_input_tokens)::bigint AS uncached_input_tokens,
       sum(usage.cache_read_input_tokens)::bigint AS cache_read_input_tokens,
       sum(usage.cache_write_input_tokens)::bigint AS cache_write_input_tokens,
       sum(usage.output_tokens_total)::bigint AS output_tokens_total,
       sum(usage.reasoning_output_tokens)::bigint AS reasoning_output_tokens,
       sum(usage.provider_reported_cost_usd)::text AS provider_reported_cost_usd,
       sum(usage.effective_cost_usd)::text AS effective_cost_usd
FROM hourly_model_costs_with_pending usage
JOIN agent_trees ON agent_trees.id = usage.agent_id
WHERE usage.org_id = sqlc.arg(org_id)
  AND usage.agent_profile_id IS NULL
  AND usage.project_id = ANY(sqlc.arg(project_ids)::uuid[])
  AND usage.agent_id = ANY(ARRAY(SELECT agent_trees.id FROM agent_trees))
GROUP BY agent_trees.root_agent_id;
