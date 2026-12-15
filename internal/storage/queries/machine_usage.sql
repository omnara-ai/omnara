-- name: MergeHourlyMachineUsage :one
WITH pending AS (
    SELECT candidate.machine_id, candidate.asleep, candidate.started_at,
           sum(candidate.hours) OVER (
               ORDER BY candidate.machine_id, candidate.asleep, candidate.started_at
               ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING
           ) AS hours_before
    FROM (
        SELECT pending.machine_id, pending.asleep, pending.started_at,
               extract(epoch FROM date_trunc('hour', pending.ended_at - interval '1 microsecond', 'UTC')
                   - date_trunc('hour', pending.started_at, 'UTC')) / 3600 + 1 AS hours
        FROM pending_machine_usage pending
        ORDER BY pending.machine_id, pending.asleep, pending.started_at
        LIMIT sqlc.arg(hour_limit)::integer
    ) candidate
), periods AS (
    DELETE FROM pending_machine_usage period USING pending
    WHERE (SELECT pg_try_advisory_xact_lock(hashtextextended('hourly_machine_usage', 0)))
      AND coalesce(pending.hours_before, 0) < sqlc.arg(hour_limit)::integer
      AND period.machine_id = pending.machine_id
      AND period.asleep = pending.asleep
      AND period.started_at = pending.started_at
    RETURNING period.org_id, period.project_id, period.agent_profile_id, period.agent_id, period.machine_pool_id,
              period.asleep, period.started_at, period.ended_at
), pieces AS (
    SELECT periods.org_id, periods.project_id, periods.agent_profile_id, periods.agent_id, periods.machine_pool_id,
           periods.asleep, hour,
           (extract(epoch FROM least(periods.ended_at, hour + interval '1 hour')
               - greatest(periods.started_at, hour)) * 1000)::bigint AS ms
    FROM periods
    CROSS JOIN LATERAL generate_series(
        date_trunc('hour', periods.started_at, 'UTC'), periods.ended_at - interval '1 microsecond', interval '1 hour'
    ) AS hours(hour)
), merged AS (
    INSERT INTO hourly_machine_usage(
        org_id, project_id, agent_profile_id, agent_id, machine_pool_id, hour, active_ms, asleep_ms
    )
    SELECT pieces.org_id, pieces.project_id, scope.agent_profile_id, scope.agent_id, scope.machine_pool_id,
           pieces.hour, coalesce(sum(pieces.ms) FILTER (WHERE NOT pieces.asleep), 0),
           coalesce(sum(pieces.ms) FILTER (WHERE pieces.asleep), 0)
    FROM pieces
    CROSS JOIN LATERAL (VALUES
        (NULL::uuid, pieces.agent_id, pieces.machine_pool_id),
        (pieces.agent_profile_id, NULL::uuid, NULL::uuid)
    ) scope(agent_profile_id, agent_id, machine_pool_id)
    WHERE scope.agent_id IS NOT NULL OR scope.agent_profile_id IS NOT NULL
    GROUP BY pieces.org_id, pieces.project_id, scope.agent_profile_id, scope.agent_id, scope.machine_pool_id,
             pieces.hour
    ON CONFLICT (org_id, project_id, agent_profile_id, agent_id, hour, machine_pool_id) DO UPDATE
    SET active_ms = hourly_machine_usage.active_ms + EXCLUDED.active_ms,
        asleep_ms = hourly_machine_usage.asleep_ms + EXCLUDED.asleep_ms
)
SELECT count(*)::bigint FROM pieces;

-- name: CountPendingMachineUsage :one
SELECT count(*)::bigint FROM (SELECT 1 FROM pending_machine_usage LIMIT sqlc.arg(row_limit)) pending;

-- name: SumMachineUsageByPool :many
-- @sqlc-vet-disable machine-pools-deleted-at
-- Usage must still resolve when the machine pool is soft deleted.
SELECT pool.id AS machine_pool_id,
       pool.name AS machine_pool_name,
       sum(usage.active_ms)::bigint AS active_ms,
       sum(usage.asleep_ms)::bigint AS asleep_ms
FROM machine_usage_with_pending(
  sqlc.arg(org_id)::uuid, sqlc.narg(since)::timestamptz, sqlc.narg(until)::timestamptz
) usage
JOIN machine_pools pool ON pool.org_id = usage.org_id AND pool.id = usage.machine_pool_id
WHERE usage.agent_profile_id IS NULL
  AND usage.agent_id IS NOT NULL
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
GROUP BY pool.id, pool.name
ORDER BY pool.name, pool.id;

-- name: SumMachineUsageByBucket :many
-- @sqlc-vet-disable machine-pools-deleted-at agent-profiles-deleted-at projects-deleted-at
-- Usage must still resolve when its machine pool, profile, or project is soft deleted.
-- Project names tell apart same-named profiles.
WITH candidates AS NOT MATERIALIZED (
SELECT src.project_id, src.agent_id, src.machine_pool_id, src.started_at, src.ended_at, src.active_ms,
       src.asleep_ms
FROM machine_usage_with_pending(
  sqlc.arg(org_id)::uuid, sqlc.arg(since)::timestamptz, sqlc.arg(until)::timestamptz
) src
WHERE src.agent_profile_id IS NULL
  AND src.agent_id IS NOT NULL
  AND (sqlc.narg(project_ids)::uuid[] IS NULL OR src.project_id = ANY(sqlc.narg(project_ids)::uuid[]))
), scoped AS (
SELECT project_id, agent_id, machine_pool_id, started_at, ended_at, active_ms, asleep_ms
FROM candidates
WHERE sqlc.narg(agent_profile_ids)::uuid[] IS NULL
UNION ALL
SELECT c.project_id, c.agent_id, c.machine_pool_id, c.started_at, c.ended_at, c.active_ms, c.asleep_ms
FROM candidates c
WHERE sqlc.narg(agent_profile_ids)::uuid[] IS NOT NULL
  AND c.agent_id = ANY(ARRAY(
    SELECT member.id
    FROM agents root
    JOIN projects project ON project.id = root.project_id AND project.org_id = sqlc.arg(org_id)::uuid
    JOIN agents member ON member.project_id = root.project_id AND member.root_agent_id = root.id
    WHERE root.parent_agent_id IS NULL
      AND root.agent_profile_id = ANY(sqlc.narg(agent_profile_ids)::uuid[])
      AND (sqlc.narg(project_ids)::uuid[] IS NULL OR root.project_id = ANY(sqlc.narg(project_ids)::uuid[]))
      AND (sqlc.arg(include_profile_subagents)::boolean OR member.id = root.id)
  ))
), usage_rollup AS MATERIALIZED (
SELECT bucket.number AS bucket_number,
       usage.project_id,
       usage.agent_id,
       usage.machine_pool_id,
       sum(usage.active_ms * bucket.seconds / bucket.span_seconds)::bigint AS active_ms,
       sum(usage.asleep_ms * bucket.seconds / bucket.span_seconds)::bigint AS asleep_ms
FROM scoped usage
CROSS JOIN LATERAL (
    SELECT number,
           extract(epoch FROM least(
               usage.ended_at, coalesce((sqlc.arg(bucket_starts)::timestamptz[])[number + 1], sqlc.arg(until)::timestamptz)
           ) - greatest(usage.started_at, (sqlc.arg(bucket_starts)::timestamptz[])[number])) AS seconds,
           extract(epoch FROM usage.ended_at - usage.started_at) AS span_seconds
    FROM generate_series(
        width_bucket(usage.started_at, sqlc.arg(bucket_starts)::timestamptz[]),
        width_bucket(usage.ended_at - interval '1 microsecond', sqlc.arg(bucket_starts)::timestamptz[])
    ) AS buckets(number)
) bucket
GROUP BY 1, 2, 3, 4
), agent_scope AS MATERIALIZED (
SELECT agent.id AS agent_id, root.agent_profile_id
FROM agents agent
JOIN agents root ON root.project_id = agent.project_id AND root.id = agent.root_agent_id
WHERE agent.id IN (SELECT rollup.agent_id FROM usage_rollup rollup)
), profile_names AS MATERIALIZED (
SELECT profile.id AS agent_profile_id, profile.name AS agent_profile_name
FROM agent_profiles profile
WHERE profile.id = ANY(ARRAY(SELECT DISTINCT scope.agent_profile_id FROM agent_scope scope))
), pool_names AS MATERIALIZED (
SELECT pool.id AS machine_pool_id, pool.name AS machine_pool_name
FROM machine_pools pool
WHERE pool.org_id = sqlc.arg(org_id)::uuid
  AND pool.id = ANY(ARRAY(SELECT DISTINCT rollup.machine_pool_id FROM usage_rollup rollup))
), project_names AS MATERIALIZED (
SELECT project.id AS project_id, project.name AS project_name
FROM projects project
WHERE project.id = ANY(ARRAY(SELECT DISTINCT rollup.project_id FROM usage_rollup rollup))
)
SELECT usage.bucket_number::integer AS bucket_number,
       pool.machine_pool_id,
       pool.machine_pool_name,
       usage.agent_profile_id,
       coalesce(profile.agent_profile_name, '')::text AS agent_profile_name,
       project.project_name,
       usage.active_ms,
       usage.asleep_ms
FROM (
    SELECT rollup.bucket_number, rollup.project_id, rollup.machine_pool_id, scope.agent_profile_id,
           sum(rollup.active_ms)::bigint AS active_ms, sum(rollup.asleep_ms)::bigint AS asleep_ms
    FROM usage_rollup rollup
    JOIN agent_scope scope ON scope.agent_id = rollup.agent_id
    GROUP BY 1, 2, 3, 4
) usage
JOIN pool_names pool ON pool.machine_pool_id = usage.machine_pool_id
JOIN project_names project ON project.project_id = usage.project_id
LEFT JOIN profile_names profile ON profile.agent_profile_id = usage.agent_profile_id
ORDER BY usage.bucket_number, pool.machine_pool_id, usage.agent_profile_id;

-- name: FirstMachineUsageAt :one
SELECT date_trunc('hour', usage.started_at, 'UTC')::timestamptz AS hour
FROM machine_usage_with_pending(sqlc.arg(org_id)::uuid, NULL::timestamptz, sqlc.arg(until)::timestamptz) usage
WHERE usage.agent_profile_id IS NULL
  AND usage.agent_id IS NOT NULL
  AND (sqlc.narg(project_ids)::uuid[] IS NULL OR usage.project_id = ANY(sqlc.narg(project_ids)::uuid[]))
  AND (
    sqlc.narg(agent_profile_ids)::uuid[] IS NULL
    OR usage.agent_id = ANY(ARRAY(
      SELECT member.id
      FROM agents root
      JOIN agents member ON member.project_id = root.project_id AND member.root_agent_id = root.id
      WHERE root.org_id = sqlc.arg(org_id)::uuid
        AND (sqlc.narg(project_ids)::uuid[] IS NULL OR root.project_id = ANY(sqlc.narg(project_ids)::uuid[]))
        AND root.agent_profile_id = ANY(sqlc.narg(agent_profile_ids)::uuid[])
        AND root.parent_agent_id IS NULL
        AND (sqlc.arg(include_profile_subagents)::boolean OR member.id = root.id)
    ))
  )
ORDER BY usage.started_at
LIMIT 1;

-- name: SumMachineUsageByAgentProfile :many
-- Each profile's machine usage by its top-level agents and their subagents, for a page of profiles at once.
SELECT usage.agent_profile_id::uuid AS agent_profile_id,
       sum(usage.active_ms)::bigint AS active_ms,
       sum(usage.asleep_ms)::bigint AS asleep_ms
FROM machine_usage_with_pending(sqlc.arg(org_id)::uuid, sqlc.narg(since)::timestamptz, NULL::timestamptz) usage
WHERE usage.project_id = ANY(sqlc.arg(project_ids)::uuid[])
  AND usage.agent_profile_id = ANY(sqlc.arg(agent_profile_ids)::uuid[])
  AND usage.agent_id IS NULL
GROUP BY usage.agent_profile_id;

-- name: SumMachineUsageByAgentTree :many
-- Each agent's machine usage by itself and its subagents, for a page of agents at once.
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
       sum(usage.active_ms)::bigint AS active_ms,
       sum(usage.asleep_ms)::bigint AS asleep_ms
FROM machine_usage_with_pending(sqlc.arg(org_id)::uuid, NULL::timestamptz, NULL::timestamptz) usage
JOIN agent_trees ON agent_trees.id = usage.agent_id
WHERE usage.agent_profile_id IS NULL
  AND usage.project_id = ANY(sqlc.arg(project_ids)::uuid[])
  AND usage.agent_id = ANY(ARRAY(SELECT agent_trees.id FROM agent_trees))
GROUP BY agent_trees.root_agent_id;
