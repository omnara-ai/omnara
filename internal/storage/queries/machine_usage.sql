-- name: MergeHourlyMachineUsage :one
WITH candidates AS (
    SELECT machine_id, asleep, started_at, ended_at,
           date_trunc('hour', started_at, 'UTC') AS first_hour,
           date_trunc('hour', ended_at - interval '1 microsecond', 'UTC') AS last_hour
    FROM pending_machine_usage
    WHERE (SELECT pg_try_advisory_xact_lock(hashtextextended('hourly_machine_usage', 0)))
    ORDER BY machine_id, asleep, started_at
    LIMIT sqlc.arg(hour_limit)::integer
), budget AS (
    SELECT machine_id, asleep, started_at, ended_at, first_hour,
           sqlc.arg(hour_limit)::integer - coalesce(sum(extract(epoch FROM last_hour - first_hour) / 3600 + 1)
               OVER (ORDER BY machine_id, asleep, started_at ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING), 0)
               AS remaining
    FROM candidates
), selected AS MATERIALIZED (
    SELECT machine_id, asleep, started_at, ended_at,
           least(ended_at, first_hour + remaining::integer * interval '1 hour') AS cut
    FROM budget WHERE remaining > 0
), drained AS (
    DELETE FROM pending_machine_usage p USING selected s
    WHERE (p.machine_id, p.asleep, p.started_at) = (s.machine_id, s.asleep, s.started_at)
      AND s.cut = s.ended_at
    RETURNING p.org_id, p.project_id, p.agent_profile_id, p.agent_id, p.machine_pool_id,
              p.asleep, p.started_at, p.ended_at
), advanced AS (
    UPDATE pending_machine_usage p SET started_at = s.cut FROM selected s
    WHERE (p.machine_id, p.asleep, p.started_at) = (s.machine_id, s.asleep, s.started_at)
      AND s.cut < s.ended_at
    RETURNING p.org_id, p.project_id, p.agent_profile_id, p.agent_id, p.machine_pool_id,
              p.asleep, s.started_at, s.cut AS ended_at
), periods AS (
    SELECT org_id, project_id, agent_profile_id, agent_id, machine_pool_id, asleep, started_at, ended_at FROM drained
    UNION ALL
    SELECT org_id, project_id, agent_profile_id, agent_id, machine_pool_id, asleep, started_at, ended_at FROM advanced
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
    ORDER BY scope.agent_id IS NOT NULL, pieces.project_id, scope.agent_profile_id, scope.agent_id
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
FROM machine_usage_for_series(
  sqlc.arg(org_id)::uuid, sqlc.narg(since)::timestamptz, sqlc.narg(until)::timestamptz,
  sqlc.narg(project_ids)::uuid[], sqlc.narg(agent_profile_ids)::uuid[], sqlc.arg(include_profile_subagents)::boolean
) usage
JOIN machine_pools pool ON pool.org_id = usage.org_id AND pool.id = usage.machine_pool_id
WHERE (sqlc.narg(exclude_project_ids)::uuid[] IS NULL OR usage.project_id <> ALL(sqlc.narg(exclude_project_ids)::uuid[]))
  AND (sqlc.narg(agent_ids)::uuid[] IS NULL OR usage.agent_id = ANY(sqlc.narg(agent_ids)::uuid[]))
GROUP BY pool.id, pool.name
ORDER BY pool.name, pool.id;

-- name: SumMachineUsageTotals :one
SELECT coalesce(sum(active_ms), 0)::bigint AS active_ms, coalesce(sum(asleep_ms), 0)::bigint AS asleep_ms
FROM machine_usage_for_series(
  sqlc.arg(org_id)::uuid, sqlc.arg(since)::timestamptz, sqlc.arg(until)::timestamptz,
  sqlc.narg(project_ids)::uuid[], sqlc.narg(agent_profile_ids)::uuid[], sqlc.arg(include_profile_subagents)::boolean
) usage;

-- name: SumMachineUsageByBucket :many
-- @sqlc-vet-disable machine-pools-deleted-at agent-profiles-deleted-at projects-deleted-at
-- Usage must still resolve when its machine pool, profile, or project is soft deleted.
-- Project names tell apart same-named profiles.
WITH scoped AS (
SELECT agent_id, machine_pool_id, started_at, ended_at, active_ms, asleep_ms
FROM machine_usage_for_series(
  sqlc.arg(org_id)::uuid, sqlc.arg(since)::timestamptz, sqlc.arg(until)::timestamptz,
  sqlc.narg(project_ids)::uuid[], sqlc.narg(agent_profile_ids)::uuid[], sqlc.arg(include_profile_subagents)::boolean
) usage
), usage_rollup AS MATERIALIZED (
SELECT bucket.number AS bucket_number,
       CASE WHEN sqlc.arg(group_by)::text = 'machine_pool' THEN usage.machine_pool_id END AS machine_pool_id,
       CASE WHEN sqlc.arg(group_by)::text = 'profile' THEN usage.agent_id END AS agent_id,
       sum(usage.active_ms * bucket.seconds / bucket.span_seconds)::bigint AS active_ms,
       sum(usage.asleep_ms * bucket.seconds / bucket.span_seconds)::bigint AS asleep_ms
FROM scoped usage
CROSS JOIN LATERAL (
    SELECT number,
           extract(epoch FROM least(
               usage.ended_at, coalesce((sqlc.arg(bucket_starts)::timestamptz[])[number + 1], sqlc.arg(until)::timestamptz)
           ) - greatest(usage.started_at, (sqlc.arg(bucket_starts)::timestamptz[])[number])) AS seconds,
           extract(epoch FROM usage.ended_at - usage.started_at) AS span_seconds
    FROM unnest((ARRAY(SELECT generate_subscripts(sqlc.arg(bucket_starts)::timestamptz[], 1)))[
        width_bucket(usage.started_at, sqlc.arg(bucket_starts)::timestamptz[]) :
        width_bucket(usage.ended_at - interval '1 microsecond', sqlc.arg(bucket_starts)::timestamptz[])
    ]) AS buckets(number)
) bucket
GROUP BY 1, 2, 3
), agent_scope AS MATERIALIZED (
SELECT agent.id AS agent_id, root.agent_profile_id
FROM agents agent
JOIN agents root ON root.project_id = agent.project_id AND root.id = agent.root_agent_id
WHERE sqlc.arg(group_by)::text = 'profile'
  AND agent.id IN (SELECT rollup.agent_id FROM usage_rollup rollup)
), grouped AS MATERIALIZED (
SELECT rollup.bucket_number, rollup.machine_pool_id, scope.agent_profile_id,
       sum(rollup.active_ms)::bigint AS active_ms, sum(rollup.asleep_ms)::bigint AS asleep_ms
FROM usage_rollup rollup
LEFT JOIN agent_scope scope ON scope.agent_id = rollup.agent_id
GROUP BY 1, 2, 3
), profile_names AS MATERIALIZED (
SELECT profile.id AS agent_profile_id, profile.name AS agent_profile_name, project.name AS project_name
FROM agent_profiles profile
JOIN projects project ON project.id = profile.project_id
WHERE sqlc.arg(group_by)::text = 'profile'
  AND profile.id = ANY(ARRAY(SELECT DISTINCT g.agent_profile_id FROM grouped g))
), pool_names AS MATERIALIZED (
SELECT pool.id AS machine_pool_id, pool.name AS machine_pool_name
FROM machine_pools pool
WHERE sqlc.arg(group_by)::text = 'machine_pool' AND pool.org_id = sqlc.arg(org_id)::uuid
  AND pool.id = ANY(ARRAY(SELECT DISTINCT g.machine_pool_id FROM grouped g))
)
SELECT g.bucket_number::integer AS bucket_number,
       pool.machine_pool_id,
       coalesce(pool.machine_pool_name, '')::text AS machine_pool_name,
       g.agent_profile_id,
       coalesce(profile.agent_profile_name, '')::text AS agent_profile_name,
       coalesce(profile.project_name, '')::text AS project_name,
       g.active_ms, g.asleep_ms
FROM grouped g
LEFT JOIN pool_names pool ON pool.machine_pool_id = g.machine_pool_id
LEFT JOIN profile_names profile ON profile.agent_profile_id = g.agent_profile_id
ORDER BY g.bucket_number, pool.machine_pool_id, g.agent_profile_id;

-- name: FirstMachineUsageAt :one
-- @sqlc-vet-disable agent-profiles-deleted-at
SELECT date_trunc('hour', first_use.started_at, 'UTC')::timestamptz AS hour
FROM (
    (SELECT hour AS started_at
     FROM hourly_machine_usage
     WHERE org_id = sqlc.arg(org_id)::uuid AND hour < sqlc.arg(until)::timestamptz
       AND sqlc.narg(project_ids)::uuid[] IS NULL AND sqlc.narg(agent_profile_ids)::uuid[] IS NULL
       AND agent_id IS NOT NULL
     ORDER BY hour LIMIT 1)
    UNION ALL
    SELECT first_project.hour
    FROM (SELECT DISTINCT unnest(sqlc.narg(project_ids)::uuid[]) AS project_id) requested
    CROSS JOIN LATERAL (
        SELECT h.hour FROM hourly_machine_usage h
        WHERE h.org_id = sqlc.arg(org_id)::uuid AND h.project_id = requested.project_id
          AND h.machine_pool_id IS NOT NULL AND h.hour < sqlc.arg(until)::timestamptz
        ORDER BY h.hour LIMIT 1
    ) first_project
    WHERE sqlc.narg(agent_profile_ids)::uuid[] IS NULL
    UNION ALL
    SELECT CASE WHEN sqlc.arg(include_profile_subagents)::boolean OR EXISTS (
        SELECT 1 FROM hourly_machine_usage h
        WHERE h.org_id = sqlc.arg(org_id)::uuid AND h.project_id = profile.project_id
          AND h.agent_profile_id IS NULL AND h.agent_id = ANY(roots.ids) AND h.hour = first_profile.hour
    ) THEN first_profile.hour ELSE (
        SELECT min(first_root.hour)
        FROM unnest(roots.ids) AS root(id)
        CROSS JOIN LATERAL (
            SELECT h.hour FROM hourly_machine_usage h
            WHERE h.org_id = sqlc.arg(org_id)::uuid AND h.project_id = profile.project_id
              AND h.agent_profile_id IS NULL AND h.agent_id = root.id AND h.hour < sqlc.arg(until)::timestamptz
            ORDER BY h.agent_profile_id, h.hour LIMIT 1
        ) first_root
    ) END AS hour
    FROM agent_profiles profile
    CROSS JOIN LATERAL (
        SELECT h.hour FROM hourly_machine_usage h
        WHERE h.org_id = sqlc.arg(org_id)::uuid AND h.project_id = profile.project_id
          AND h.agent_profile_id = profile.id AND h.agent_id IS NULL AND h.hour < sqlc.arg(until)::timestamptz
        ORDER BY h.agent_id, h.hour LIMIT 1
    ) first_profile
    CROSS JOIN LATERAL (
        SELECT array_agg(root.id) AS ids
        FROM agents root
        WHERE NOT sqlc.arg(include_profile_subagents)::boolean
          AND root.org_id = sqlc.arg(org_id)::uuid AND root.project_id = profile.project_id
          AND root.parent_agent_id IS NULL AND root.agent_profile_id = profile.id
    ) roots
    WHERE profile.id = ANY(sqlc.narg(agent_profile_ids)::uuid[])
      AND (sqlc.narg(project_ids)::uuid[] IS NULL OR profile.project_id = ANY(sqlc.narg(project_ids)::uuid[]))
    UNION ALL
    SELECT min(usage.started_at)
    FROM machine_usage_for_series(
        sqlc.arg(org_id)::uuid, NULL::timestamptz, sqlc.arg(until)::timestamptz,
        sqlc.narg(project_ids)::uuid[], sqlc.narg(agent_profile_ids)::uuid[], sqlc.arg(include_profile_subagents)::boolean,
        p_include_hourly => false
    ) usage
    ORDER BY started_at
    LIMIT 1
) first_use
WHERE first_use.started_at IS NOT NULL;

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
