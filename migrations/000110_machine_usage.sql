-- +goose Up

ALTER TABLE machines
    ADD COLUMN active_started_at timestamptz,
    ADD COLUMN active_ended_at timestamptz;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION machines_reject_authority_change() RETURNS trigger AS $$
BEGIN
    IF OLD.id IS DISTINCT FROM NEW.id
       OR OLD.org_id IS DISTINCT FROM NEW.org_id
       OR OLD.source_kind <> NEW.source_kind
       OR OLD.machine_pool_id IS DISTINCT FROM NEW.machine_pool_id
       OR OLD.provider <> NEW.provider
       OR OLD.provider_options IS DISTINCT FROM NEW.provider_options
       OR (OLD.active_started_at IS NOT NULL AND OLD.active_started_at IS DISTINCT FROM NEW.active_started_at)
       OR (OLD.active_ended_at IS NOT NULL AND OLD.active_ended_at IS DISTINCT FROM NEW.active_ended_at)
       OR (
           (OLD.cpu IS DISTINCT FROM NEW.cpu OR OLD.memory_mb IS DISTINCT FROM NEW.memory_mb)
           AND NOT (
               OLD.source_kind = 'pool'
               AND OLD.lifecycle_state = 'provisioning'
               AND NEW.lifecycle_state = 'provisioning'
               AND (OLD.cpu IS NULL OR OLD.cpu IS NOT DISTINCT FROM NEW.cpu)
               AND (OLD.memory_mb IS NULL OR OLD.memory_mb IS NOT DISTINCT FROM NEW.memory_mb)
               AND (NEW.cpu IS NULL OR NEW.cpu > 0)
               AND (NEW.memory_mb IS NULL OR NEW.memory_mb > 0)
           )
       ) THEN
        RAISE EXCEPTION 'machine authority and provisioning columns are immutable'
            USING ERRCODE = '25006';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE OR REPLACE TRIGGER machines_authority_immutable
    BEFORE UPDATE OF id, org_id, source_kind, machine_pool_id, provider, provider_options, cpu, memory_mb,
        active_started_at, active_ended_at ON machines
    FOR EACH ROW
    EXECUTE FUNCTION machines_reject_authority_change();

CREATE TABLE machine_usage_periods (
    machine_id uuid NOT NULL,
    period_kind text NOT NULL CHECK (period_kind IN ('active', 'asleep')),
    started_at timestamptz NOT NULL,
    ended_at timestamptz NOT NULL,
    org_id uuid NOT NULL,
    project_id uuid NOT NULL,
    machine_pool_id uuid NOT NULL,
    agent_id uuid NOT NULL,
    agent_profile_id uuid,
    merged_until timestamptz NOT NULL,
    PRIMARY KEY (machine_id, period_kind, started_at),
    CHECK (
        ended_at > started_at
        AND started_at = date_trunc('milliseconds', started_at)
        AND ended_at = date_trunc('milliseconds', ended_at)
    ),
    CHECK (
        merged_until BETWEEN started_at AND ended_at
        AND (merged_until IN (started_at, ended_at) OR merged_until = date_trunc('hour', merged_until, 'UTC'))
    )
);

CREATE INDEX machine_usage_periods_agent_idx ON machine_usage_periods(org_id, project_id, agent_id)
    WHERE (merged_until < ended_at) IS TRUE;

CREATE INDEX machine_usage_periods_profile_idx ON machine_usage_periods(org_id, project_id, agent_profile_id)
    WHERE agent_profile_id IS NOT NULL AND (merged_until < ended_at) IS TRUE;

CREATE INDEX machine_usage_periods_merge_idx ON machine_usage_periods(machine_id, period_kind, started_at)
    WHERE merged_until < ended_at;

CREATE STATISTICS machine_usage_periods_pending_stats ON (merged_until < ended_at) FROM machine_usage_periods;

-- +goose StatementBegin
CREATE FUNCTION validate_machine_usage_period() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.merged_until IS DISTINCT FROM NEW.started_at THEN
            RAISE EXCEPTION 'machine usage periods must start unmerged' USING ERRCODE = '23514';
        END IF;
    ELSIF TG_OP = 'DELETE' OR NEW.merged_until <= OLD.merged_until
       OR (NEW.machine_id, NEW.period_kind, NEW.started_at, NEW.ended_at, NEW.org_id, NEW.project_id,
           NEW.machine_pool_id, NEW.agent_id, NEW.agent_profile_id) IS DISTINCT FROM
          (OLD.machine_id, OLD.period_kind, OLD.started_at, OLD.ended_at, OLD.org_id, OLD.project_id,
           OLD.machine_pool_id, OLD.agent_id, OLD.agent_profile_id) THEN
        RAISE EXCEPTION 'only machine usage merge progress may advance' USING ERRCODE = '25006';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER machine_usage_periods_validate
    BEFORE INSERT OR UPDATE OR DELETE ON machine_usage_periods
    FOR EACH ROW EXECUTE FUNCTION validate_machine_usage_period();

CREATE VIEW machine_usage_owners AS
SELECT binding.org_id, binding.machine_id, binding.project_id, binding.agent_id, root.agent_profile_id, binding.state
FROM agent_machine_bindings binding
LEFT JOIN agents agent ON agent.project_id = binding.project_id AND agent.id = binding.agent_id
LEFT JOIN agents root ON root.project_id = agent.project_id AND root.id = agent.root_agent_id
    AND root.parent_agent_id IS NULL
WHERE binding.binding_kind = 'pool';

-- +goose StatementBegin
CREATE FUNCTION machine_period_spans(
    p_active_started_at timestamptz, p_active_ended_at timestamptz, p_asleep_started_at timestamptz,
    p_asleep_ended_at timestamptz
)
RETURNS TABLE (period_kind text, started_at timestamptz, ended_at timestamptz)
LANGUAGE sql STABLE PARALLEL SAFE
AS $$
    SELECT span.period_kind, span.started_at, span.ended_at
    FROM (VALUES
        ('active', date_trunc('milliseconds', p_active_started_at), date_trunc('milliseconds', p_active_ended_at)),
        ('asleep', date_trunc('milliseconds', p_asleep_started_at), date_trunc('milliseconds', p_asleep_ended_at))
    ) span(period_kind, started_at, ended_at)
    WHERE span.started_at < span.ended_at
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION machine_usage_rows(
    p_org_id uuid, p_machine_id uuid, p_machine_pool_id uuid, p_active_started_at timestamptz,
    p_active_ended_at timestamptz, p_asleep_started_at timestamptz, p_asleep_ended_at timestamptz
)
RETURNS TABLE (
    machine_id uuid, period_kind text, started_at timestamptz, ended_at timestamptz, org_id uuid, project_id uuid,
    machine_pool_id uuid, agent_id uuid, agent_profile_id uuid, merged_until timestamptz
)
LANGUAGE sql STABLE PARALLEL SAFE
AS $$
    SELECT p_machine_id, span.period_kind, span.started_at, span.ended_at, p_org_id, owner.project_id,
           p_machine_pool_id, owner.agent_id, owner.agent_profile_id, span.started_at
    FROM machine_usage_owners owner
    CROSS JOIN machine_period_spans(p_active_started_at, p_active_ended_at, p_asleep_started_at, p_asleep_ended_at) span
    WHERE owner.org_id = p_org_id AND owner.machine_id = p_machine_id
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION machines_stamp_active_period() RETURNS trigger AS $$
BEGIN
    IF OLD.lifecycle_state = 'active' AND OLD.active_started_at IS NULL THEN
        NEW.active_started_at := least(OLD.lifecycle_changed_at, OLD.asleep_since);
    ELSIF NEW.lifecycle_state = 'active' THEN
        NEW.active_started_at := NEW.lifecycle_changed_at;
    END IF;
    IF NEW.lifecycle_state <> 'active' THEN
        NEW.active_ended_at := greatest(NEW.lifecycle_changed_at, NEW.active_started_at);
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER machines_stamp_active_period
    BEFORE UPDATE OF lifecycle_state, asleep_since ON machines
    FOR EACH ROW
    WHEN (NEW.source_kind = 'pool' AND (
        (OLD.lifecycle_state = 'active') <> (NEW.lifecycle_state = 'active')
        OR (OLD.lifecycle_state = 'active' AND OLD.active_started_at IS NULL)
    ))
    EXECUTE FUNCTION machines_stamp_active_period();

-- +goose StatementBegin
CREATE FUNCTION machines_queue_usage() RETURNS trigger AS $$
BEGIN
    INSERT INTO machine_usage_periods(
        machine_id, period_kind, started_at, ended_at, org_id, project_id,
        machine_pool_id, agent_id, agent_profile_id, merged_until
    )
    SELECT usage.machine_id, usage.period_kind, usage.started_at, usage.ended_at, usage.org_id, usage.project_id,
           usage.machine_pool_id, usage.agent_id, usage.agent_profile_id, usage.merged_until
    FROM machine_usage_rows(
        NEW.org_id, NEW.id, NEW.machine_pool_id,
        NEW.active_started_at, NEW.active_ended_at,
        OLD.asleep_since, coalesce(NEW.active_ended_at, statement_timestamp())
    ) usage;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER machines_queue_usage
    AFTER UPDATE OF lifecycle_state, asleep_since ON machines
    FOR EACH ROW
    WHEN (
        NEW.source_kind = 'pool' AND OLD.lifecycle_state = 'active'
        AND (NEW.lifecycle_state <> 'active' OR (OLD.asleep_since IS NOT NULL AND NEW.asleep_since IS NULL))
    )
    EXECUTE FUNCTION machines_queue_usage();

CREATE TABLE machine_usage_cutoff (captured_at timestamptz NOT NULL);
INSERT INTO machine_usage_cutoff (captured_at) VALUES (statement_timestamp());

CREATE VIEW machine_usage_spans AS
WITH periods AS NOT MATERIALIZED (
    SELECT pending.org_id, pending.project_id, pending.agent_profile_id, pending.agent_id, pending.machine_pool_id,
           pending.period_kind, pending.merged_until AS started_at, pending.ended_at,
           (extract(epoch FROM pending.ended_at - pending.merged_until) * 1000)::bigint AS ms
    FROM machine_usage_periods pending
    WHERE (pending.merged_until < pending.ended_at) IS TRUE
    UNION ALL
    SELECT machine.org_id, owner.project_id, owner.agent_profile_id, owner.agent_id, machine.machine_pool_id,
           open.period_kind, open.started_at, open.ended_at,
           (extract(epoch FROM open.ended_at - open.started_at) * 1000)::bigint
    FROM machines machine
    JOIN machine_usage_owners owner ON owner.org_id = machine.org_id AND owner.machine_id = machine.id
        AND owner.state = 'attached'
    CROSS JOIN LATERAL machine_period_spans(
        machine.active_started_at, statement_timestamp(), machine.asleep_since, statement_timestamp()
    ) open
    WHERE machine.source_kind = 'pool' AND machine.deleted_at IS NULL
      AND machine.active_started_at IS NOT NULL AND machine.active_ended_at IS NULL
)
SELECT periods.org_id, periods.project_id, NULL::uuid AS agent_profile_id, periods.agent_id, periods.machine_pool_id,
       periods.started_at, periods.ended_at,
       CASE WHEN periods.period_kind = 'active' THEN periods.ms ELSE 0 END AS active_ms,
       CASE WHEN periods.period_kind = 'asleep' THEN periods.ms ELSE 0 END AS asleep_ms
FROM periods
UNION ALL
SELECT periods.org_id, periods.project_id, periods.agent_profile_id, NULL::uuid, NULL::uuid, periods.started_at,
       periods.ended_at, CASE WHEN periods.period_kind = 'active' THEN periods.ms ELSE 0 END,
       CASE WHEN periods.period_kind = 'asleep' THEN periods.ms ELSE 0 END
FROM periods;

-- +goose StatementBegin
CREATE FUNCTION machine_usage_with_pending(
    p_org_id uuid, p_since timestamptz, p_until timestamptz, p_include_hourly boolean DEFAULT true
)
RETURNS SETOF machine_usage_spans
LANGUAGE sql STABLE PARALLEL SAFE
AS $$
    SELECT usage.org_id, usage.project_id, usage.agent_profile_id, usage.agent_id, usage.machine_pool_id, usage.hour,
           usage.hour + interval '1 hour', usage.active_ms, usage.asleep_ms
    FROM hourly_machine_usage usage
    WHERE p_include_hourly AND usage.org_id = p_org_id
      AND usage.hour >= coalesce(p_since, '-infinity')
      AND usage.hour < coalesce(p_until, 'infinity')
    UNION ALL
    SELECT span.org_id, span.project_id, span.agent_profile_id, span.agent_id, span.machine_pool_id, clip.started_at,
           clip.ended_at, least(span.active_ms, clip.ms), least(span.asleep_ms, clip.ms)
    FROM machine_usage_spans span
    CROSS JOIN LATERAL (
        SELECT bounds.started_at, bounds.ended_at,
               (extract(epoch FROM bounds.ended_at - bounds.started_at) * 1000)::bigint AS ms
        FROM (VALUES (greatest(span.started_at, p_since), least(span.ended_at, p_until))) bounds(started_at, ended_at)
    ) clip
    WHERE span.org_id = p_org_id AND clip.started_at < clip.ended_at
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION machine_usage_profiles(p_org_id uuid, p_projects uuid[], p_profiles uuid[])
RETURNS TABLE (project_id uuid, id uuid)
LANGUAGE sql STABLE PARALLEL SAFE
AS $$
    SELECT profile.project_id, profile.id
    FROM agent_profiles profile JOIN projects project ON project.id = profile.project_id
    WHERE project.org_id = p_org_id AND profile.id = ANY(p_profiles)
      AND (p_projects IS NULL OR profile.project_id = ANY(p_projects))
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION machine_usage_profile_hours(
    p_org_id uuid, p_since timestamptz, p_until timestamptz, p_projects uuid[], p_profiles uuid[]
)
RETURNS SETOF machine_usage_spans
LANGUAGE sql STABLE PARALLEL SAFE
AS $$
    WITH summaries AS NOT MATERIALIZED (
        SELECT h.org_id, h.project_id, h.agent_profile_id, h.agent_id, h.machine_pool_id,
               h.hour AS started_at, h.hour + interval '1 hour' AS ended_at, h.active_ms, h.asleep_ms
        FROM hourly_machine_usage h
        WHERE h.org_id = p_org_id AND h.agent_id IS NULL
          AND h.hour >= coalesce(p_since, '-infinity') AND h.hour < coalesce(p_until, 'infinity')
    )
    SELECT s.* FROM summaries s
    WHERE p_profiles IS NULL AND p_projects IS NULL AND s.machine_pool_id IS NULL
    UNION ALL
    SELECT usage.* FROM (SELECT DISTINCT unnest(p_projects) AS id) project
    CROSS JOIN LATERAL (
        SELECT s.* FROM summaries s
        WHERE s.project_id = project.id AND s.machine_pool_id IS NULL
        ORDER BY s.started_at
    ) usage
    WHERE p_profiles IS NULL AND p_projects IS NOT NULL
    UNION ALL
    SELECT usage.* FROM machine_usage_profiles(p_org_id, p_projects, p_profiles) profile
    CROSS JOIN LATERAL (
        SELECT s.* FROM summaries s
        WHERE s.project_id = profile.project_id AND s.agent_profile_id = profile.id
        ORDER BY s.started_at
    ) usage
    WHERE p_profiles IS NOT NULL
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION machine_usage_for_series(
    p_org_id uuid, p_since timestamptz, p_until timestamptz, p_projects uuid[], p_profiles uuid[],
    p_subagents boolean, p_by_pool boolean, p_include_hourly boolean DEFAULT true
)
RETURNS SETOF machine_usage_spans
LANGUAGE sql STABLE PARALLEL SAFE
AS $$
    WITH candidates AS NOT MATERIALIZED (
        SELECT u.*
        FROM machine_usage_with_pending(
            p_org_id, p_since, p_until, p_include_hourly AND (p_by_pool OR (p_profiles IS NOT NULL AND NOT p_subagents))
        ) u
        WHERE u.agent_profile_id IS NULL
    )
    SELECT * FROM machine_usage_profile_hours(p_org_id, p_since, p_until, p_projects, p_profiles)
    WHERE p_include_hourly AND NOT p_by_pool AND (p_profiles IS NULL OR p_subagents)
    UNION ALL
    SELECT c.* FROM candidates c
    WHERE p_profiles IS NULL AND p_projects IS NULL AND c.agent_id IS NOT NULL
    UNION ALL
    SELECT c.* FROM candidates c
    WHERE p_profiles IS NULL AND p_projects IS NOT NULL
      AND c.machine_pool_id IS NOT NULL AND c.project_id = ANY(p_projects)
      AND c.project_id BETWEEN (array_sort(p_projects))[1] AND (array_sort(p_projects, true, false))[1]
    UNION ALL
    SELECT usage.*
    FROM (SELECT DISTINCT project_id FROM machine_usage_profiles(p_org_id, p_projects, p_profiles)) project
    CROSS JOIN LATERAL (
        WITH roots AS NOT MATERIALIZED (
            SELECT root.id FROM agents root
            WHERE root.org_id = p_org_id AND root.project_id = project.project_id AND root.parent_agent_id IS NULL
              AND root.agent_profile_id = ANY(p_profiles)
              AND root.agent_profile_id BETWEEN (array_sort(p_profiles))[1] AND (array_sort(p_profiles, true, false))[1]
        )
        SELECT c.* FROM candidates c
        WHERE c.project_id = project.project_id AND c.agent_id IS NOT NULL
          AND c.agent_id = ANY(ARRAY(
              SELECT id FROM roots WHERE NOT p_subagents
              UNION ALL
              SELECT member.id FROM agents member
              WHERE p_subagents AND member.project_id = project.project_id
                AND member.root_agent_id = ANY(ARRAY(SELECT id FROM roots))
          ))
    ) usage
    WHERE p_profiles IS NOT NULL
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION machine_usage_for_profile_chart(
    p_org_id uuid, p_since timestamptz, p_until timestamptz,
    p_projects uuid[], p_profiles uuid[], p_subagents boolean
)
RETURNS SETOF machine_usage_spans
LANGUAGE sql STABLE PARALLEL SAFE
AS $$
    WITH scoped AS NOT MATERIALIZED (
        SELECT u.* FROM machine_usage_with_pending(
            p_org_id, p_since, p_until, p_profiles IS NOT NULL AND NOT p_subagents
        ) u
    )
    SELECT * FROM machine_usage_profile_hours(p_org_id, p_since, p_until, p_projects, p_profiles)
    WHERE p_profiles IS NULL OR p_subagents
    UNION ALL
    SELECT u.* FROM scoped u
    WHERE p_profiles IS NULL AND p_projects IS NULL AND u.machine_pool_id IS NULL
    UNION ALL
    SELECT u.* FROM scoped u
    WHERE p_profiles IS NULL AND p_projects IS NOT NULL AND u.machine_pool_id IS NULL
      AND u.project_id = ANY(p_projects)
      AND u.project_id BETWEEN (array_sort(p_projects))[1] AND (array_sort(p_projects, true, false))[1]
    UNION ALL
    SELECT u.org_id, u.project_id, profile.id, u.agent_id, u.machine_pool_id,
           u.started_at, u.ended_at, u.active_ms, u.asleep_ms
    FROM machine_usage_profiles(p_org_id, p_projects, p_profiles) profile
    CROSS JOIN LATERAL (
        WITH roots AS (
            SELECT root.id FROM agents root
            WHERE root.org_id = p_org_id AND root.project_id = profile.project_id
              AND root.parent_agent_id IS NULL AND root.agent_profile_id = profile.id
              AND root.agent_profile_id BETWEEN (array_sort(p_profiles))[1] AND (array_sort(p_profiles, true, false))[1]
        )
        SELECT s.* FROM scoped s
        WHERE p_subagents AND s.agent_id IS NULL AND s.agent_profile_id IS NOT NULL
          AND s.project_id = CASE WHEN cardinality(p_projects) = 1 THEN p_projects[1] ELSE profile.project_id END
          AND s.agent_profile_id = CASE WHEN cardinality(p_profiles) = 1 THEN p_profiles[1] ELSE profile.id END
          AND s.agent_profile_id BETWEEN (array_sort(p_profiles))[1] AND (array_sort(p_profiles, true, false))[1]
        UNION ALL
        SELECT s.* FROM scoped s
        WHERE NOT p_subagents AND s.agent_id IS NOT NULL AND s.agent_profile_id IS NULL
          AND s.project_id = CASE WHEN cardinality(p_projects) = 1 THEN p_projects[1] ELSE profile.project_id END
          AND s.agent_id = ANY(ARRAY(SELECT id FROM roots))
    ) u
    WHERE p_profiles IS NOT NULL
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION machine_usage_buckets(
    p_org_id uuid, p_since timestamptz, p_until timestamptz, p_projects uuid[], p_profiles uuid[],
    p_subagents boolean, p_starts timestamptz[], p_by_profile boolean, p_by_pool boolean
)
RETURNS TABLE (bucket_number integer, group_id uuid, active_ms bigint, asleep_ms bigint)
LANGUAGE sql STABLE PARALLEL SAFE
AS $$
    WITH scoped AS (
        SELECT CASE WHEN p_by_pool THEN u.machine_pool_id END AS group_id,
               u.started_at, u.ended_at, u.active_ms, u.asleep_ms
        FROM machine_usage_for_series(p_org_id, p_since, p_until, p_projects, p_profiles, p_subagents, p_by_pool) u
        WHERE NOT p_by_profile
        UNION ALL
        SELECT u.agent_profile_id, u.started_at, u.ended_at, u.active_ms, u.asleep_ms
        FROM machine_usage_for_profile_chart(p_org_id, p_since, p_until, p_projects, p_profiles, p_subagents) u
        WHERE p_by_profile
    ), segments AS (
        SELECT scoped.*, unnest((ARRAY(SELECT generate_subscripts(p_starts, 1)))[
            width_bucket(started_at, p_starts) :
            width_bucket(ended_at - interval '1 microsecond', p_starts)
        ]) AS n
        FROM scoped
    ), clipped AS (
        SELECT segments.*, greatest(started_at, p_starts[n]) AS lo,
               least(ended_at, coalesce(p_starts[n + 1], p_until)) AS hi
        FROM segments
    )
    SELECT n, c.group_id,
           sum(CASE WHEN c.active_ms = 0 THEN 0 WHEN lo = started_at AND hi = ended_at THEN c.active_ms
                    ELSE (extract(epoch FROM hi - lo) * 1000)::bigint END)::bigint,
           sum(CASE WHEN c.asleep_ms = 0 THEN 0 WHEN lo = started_at AND hi = ended_at THEN c.asleep_ms
                    ELSE (extract(epoch FROM hi - lo) * 1000)::bigint END)::bigint
    FROM clipped c
    GROUP BY 1, 2
$$;
-- +goose StatementEnd
