-- name: MergeHourlyMachineUsage :one
WITH candidates AS (
    SELECT machine_id, period_kind, started_at, ended_at, merged_until,
           date_trunc('hour', merged_until, 'UTC') AS first_hour,
           date_trunc('hour', ended_at - interval '1 microsecond', 'UTC') AS last_hour
    FROM machine_usage_periods
    WHERE merged_until < ended_at
      AND (SELECT pg_try_advisory_xact_lock(hashtextextended('hourly_machine_usage', 0)))
    ORDER BY machine_id, period_kind, started_at
    LIMIT sqlc.arg(hour_limit)::integer
), budget AS (
    SELECT machine_id, period_kind, started_at, ended_at, merged_until, first_hour,
           sqlc.arg(hour_limit)::integer - coalesce(sum(extract(epoch FROM last_hour - first_hour) / 3600 + 1)
               OVER (ORDER BY machine_id, period_kind, started_at ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING), 0)
               AS remaining
    FROM candidates
), selected AS MATERIALIZED (
    SELECT machine_id, period_kind, started_at, merged_until,
           least(ended_at, first_hour + remaining::integer * interval '1 hour') AS cut
    FROM budget WHERE remaining > 0
), periods AS (
    UPDATE machine_usage_periods p SET merged_until = s.cut FROM selected s
    WHERE (p.machine_id, p.period_kind, p.started_at) = (s.machine_id, s.period_kind, s.started_at)
      AND p.merged_until = s.merged_until AND p.merged_until < p.ended_at
    RETURNING p.org_id, p.project_id, p.agent_profile_id, p.agent_id, p.machine_pool_id,
              p.period_kind, s.merged_until AS started_at, s.cut AS ended_at
), pieces AS (
    SELECT periods.org_id, periods.project_id, periods.agent_profile_id, periods.agent_id, periods.machine_pool_id,
           periods.period_kind, hour,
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
           pieces.hour, coalesce(sum(pieces.ms) FILTER (WHERE pieces.period_kind = 'active'), 0),
           coalesce(sum(pieces.ms) FILTER (WHERE pieces.period_kind = 'asleep'), 0)
    FROM pieces
    CROSS JOIN LATERAL (VALUES
        (NULL::uuid, pieces.agent_id, pieces.machine_pool_id),
        (pieces.agent_profile_id, NULL::uuid, NULL::uuid)
    ) scope(agent_profile_id, agent_id, machine_pool_id)
    GROUP BY pieces.org_id, pieces.project_id, scope.agent_profile_id, scope.agent_id, scope.machine_pool_id,
             pieces.hour
    ORDER BY scope.agent_id IS NOT NULL, pieces.project_id, scope.agent_profile_id, scope.agent_id
    ON CONFLICT (org_id, project_id, agent_profile_id, agent_id, hour, machine_pool_id) DO UPDATE
    SET active_ms = hourly_machine_usage.active_ms + EXCLUDED.active_ms,
        asleep_ms = hourly_machine_usage.asleep_ms + EXCLUDED.asleep_ms
)
SELECT count(*)::bigint FROM pieces;

-- name: CountPendingMachineUsage :one
SELECT count(*)::bigint FROM (
    SELECT 1 FROM machine_usage_periods WHERE (merged_until < ended_at) IS TRUE LIMIT sqlc.arg(row_limit)
) pending;

-- name: SumMachineUsage :many
-- @sqlc-vet-disable machine-pools-deleted-at
WITH scoped AS (
    SELECT usage.machine_pool_id, usage.active_ms, usage.asleep_ms
    FROM machine_usage_for_series(
        sqlc.arg(org_id)::uuid, sqlc.narg(since)::timestamptz, sqlc.narg(until)::timestamptz,
        sqlc.narg(project_ids)::uuid[], sqlc.narg(agent_profile_ids)::uuid[], sqlc.arg(include_profile_subagents)::boolean,
        sqlc.arg(by_pool)::boolean
    ) usage
    WHERE (sqlc.narg(exclude_project_ids)::uuid[] IS NULL OR usage.project_id <> ALL(sqlc.narg(exclude_project_ids)::uuid[]))
      AND sqlc.narg(agent_ids)::uuid[] IS NULL
    UNION ALL
    SELECT usage.machine_pool_id, usage.active_ms, usage.asleep_ms
    FROM machine_usage_with_pending(sqlc.arg(org_id), sqlc.narg(since), sqlc.narg(until)) usage
    WHERE sqlc.narg(agent_ids)::uuid[] IS NOT NULL
      AND usage.project_id = (sqlc.narg(project_ids)::uuid[])[1]
      AND usage.agent_profile_id IS NULL AND usage.agent_id IS NOT NULL
      AND usage.agent_id = ANY(ARRAY(SELECT unnest(sqlc.narg(agent_ids)::uuid[])))
), totals AS (
    SELECT CASE WHEN sqlc.arg(by_pool)::boolean THEN machine_pool_id END AS pool_id,
           sum(active_ms)::bigint AS active_ms, sum(asleep_ms)::bigint AS asleep_ms
    FROM scoped
    GROUP BY 1
)
SELECT pool.id AS machine_pool_id, coalesce(pool.name, '')::text AS machine_pool_name, t.active_ms, t.asleep_ms
FROM totals t
LEFT JOIN machine_pools pool ON pool.org_id = sqlc.arg(org_id) AND pool.id = t.pool_id AND sqlc.arg(by_pool)::boolean
ORDER BY pool.name, pool.id;

-- name: SumMachineUsageByBucket :many
-- @sqlc-vet-disable machine-pools-deleted-at
WITH grouped AS MATERIALIZED (
    SELECT b.bucket_number::integer AS bucket_number, b.group_id::uuid AS group_id,
           b.active_ms::bigint AS active_ms, b.asleep_ms::bigint AS asleep_ms
    FROM machine_usage_buckets(
        sqlc.arg(org_id)::uuid, sqlc.arg(since)::timestamptz, sqlc.arg(until)::timestamptz,
        sqlc.narg(project_ids)::uuid[], sqlc.narg(agent_profile_ids)::uuid[], sqlc.arg(include_profile_subagents)::boolean,
        sqlc.arg(bucket_starts)::timestamptz[], false, sqlc.arg(by_pool)::boolean
    ) b
), names AS MATERIALIZED (
    SELECT pool.id, pool.name FROM machine_pools pool
    WHERE sqlc.arg(by_pool)::boolean AND pool.org_id = sqlc.arg(org_id)
      AND pool.id = ANY(ARRAY(SELECT DISTINCT group_id FROM grouped))
)
SELECT g.bucket_number, names.id AS machine_pool_id, coalesce(names.name, '')::text AS machine_pool_name,
       g.active_ms, g.asleep_ms
FROM grouped g LEFT JOIN names ON names.id = g.group_id
ORDER BY g.bucket_number, names.id;

-- name: SumMachineUsageByProfileBucket :many
-- @sqlc-vet-disable agent-profiles-deleted-at projects-deleted-at
WITH grouped AS MATERIALIZED (
    SELECT b.bucket_number::integer AS bucket_number, b.group_id::uuid AS group_id,
           b.active_ms::bigint AS active_ms, b.asleep_ms::bigint AS asleep_ms
    FROM machine_usage_buckets(
        sqlc.arg(org_id)::uuid, sqlc.arg(since)::timestamptz, sqlc.arg(until)::timestamptz,
        sqlc.narg(project_ids)::uuid[], sqlc.narg(agent_profile_ids)::uuid[], sqlc.arg(include_profile_subagents)::boolean,
        sqlc.arg(bucket_starts)::timestamptz[], true, false
    ) b
), names AS MATERIALIZED (
    SELECT profile.id, profile.name, project.name AS project_name FROM agent_profiles profile
    JOIN projects project ON project.id = profile.project_id
    WHERE profile.id = ANY(ARRAY(SELECT DISTINCT group_id FROM grouped))
)
SELECT g.bucket_number, names.id AS agent_profile_id, coalesce(names.name, '')::text AS agent_profile_name,
       coalesce(names.project_name, '')::text AS project_name, g.active_ms, g.asleep_ms
FROM grouped g LEFT JOIN names ON names.id = g.group_id
ORDER BY g.bucket_number, names.id;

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
          AND h.agent_profile_id IS NULL AND h.agent_id = ANY(roots.ids)
          AND h.hour >= first_profile.hour AND h.hour < first_profile.hour + interval '1 hour'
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
          AND root.agent_profile_id BETWEEN (array_sort(sqlc.narg(agent_profile_ids)::uuid[]))[1]
              AND (array_sort(sqlc.narg(agent_profile_ids)::uuid[], true, false))[1]
    ) roots
    WHERE profile.id = ANY(sqlc.narg(agent_profile_ids)::uuid[])
      AND (sqlc.narg(project_ids)::uuid[] IS NULL OR profile.project_id = ANY(sqlc.narg(project_ids)::uuid[]))
    UNION ALL
    SELECT min(usage.started_at)
    FROM machine_usage_for_series(
        sqlc.arg(org_id)::uuid, NULL::timestamptz, sqlc.arg(until)::timestamptz,
        sqlc.narg(project_ids)::uuid[], sqlc.narg(agent_profile_ids)::uuid[], sqlc.arg(include_profile_subagents)::boolean,
        p_by_pool => false, p_include_hourly => false
    ) usage
    ORDER BY started_at
    LIMIT 1
) first_use
WHERE first_use.started_at IS NOT NULL;
