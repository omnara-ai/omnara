-- +goose Up

CREATE TEMPORARY TABLE machine_usage_backfill ON COMMIT DROP AS
SELECT m.org_id, m.id, m.machine_pool_id, m.active_started_at, cutoff.captured_at
FROM machines m
CROSS JOIN machine_usage_cutoff cutoff
WHERE m.source_kind = 'pool' AND m.active_started_at <= cutoff.captured_at;

ANALYZE machine_usage_backfill;

INSERT INTO pending_machine_usage
SELECT usage.*
FROM (
    SELECT online.org_id, online.machine_id, online.ended_at, online.end_reason_code,
           lead(online.started_at) OVER (
               PARTITION BY online.org_id, online.machine_id ORDER BY online.started_at, online.id
           ) AS woke_at
    FROM machine_online_intervals online
    WHERE (online.org_id, online.machine_id) IN (SELECT org_id, id FROM machine_usage_backfill)
) online
JOIN machine_usage_backfill machine ON machine.org_id = online.org_id AND machine.id = online.machine_id
CROSS JOIN LATERAL machine_usage_periods(
    machine.org_id, machine.id, machine.machine_pool_id, NULL, NULL,
    greatest(online.ended_at, machine.active_started_at), online.woke_at
) usage
WHERE online.end_reason_code = 'machine_asleep'
  AND online.woke_at < machine.captured_at
ON CONFLICT DO NOTHING;

DROP TABLE machine_usage_cutoff;
