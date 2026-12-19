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

CREATE TABLE pending_machine_usage (
    machine_id uuid NOT NULL,
    asleep boolean NOT NULL,
    started_at timestamptz NOT NULL,
    ended_at timestamptz NOT NULL,
    org_id uuid NOT NULL,
    project_id uuid NOT NULL,
    machine_pool_id uuid NOT NULL,
    agent_id uuid NOT NULL,
    agent_profile_id uuid,
    PRIMARY KEY (machine_id, asleep, started_at),
    CHECK (
        ended_at > started_at
        AND started_at = date_trunc('milliseconds', started_at)
        AND ended_at = date_trunc('milliseconds', ended_at)
    )
);

CREATE INDEX pending_machine_usage_agent_idx ON pending_machine_usage(org_id, project_id, agent_id);

CREATE INDEX pending_machine_usage_profile_idx
    ON pending_machine_usage(org_id, project_id, agent_profile_id)
    WHERE agent_profile_id IS NOT NULL;

CREATE VIEW machine_usage_owners AS
SELECT binding.org_id, binding.machine_id, binding.project_id, binding.agent_id, root.agent_profile_id,
       binding.state, binding.created_at, binding.id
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
RETURNS TABLE (asleep boolean, started_at timestamptz, ended_at timestamptz)
LANGUAGE sql STABLE PARALLEL SAFE
AS $$
    SELECT span.asleep, span.started_at, span.ended_at
    FROM (VALUES
        (false, date_trunc('milliseconds', p_active_started_at), date_trunc('milliseconds', p_active_ended_at)),
        (true, date_trunc('milliseconds', p_asleep_started_at), date_trunc('milliseconds', p_asleep_ended_at))
    ) span(asleep, started_at, ended_at)
    WHERE span.started_at < span.ended_at
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION machine_usage_periods(
    p_org_id uuid, p_machine_id uuid, p_machine_pool_id uuid, p_active_started_at timestamptz,
    p_active_ended_at timestamptz, p_asleep_started_at timestamptz, p_asleep_ended_at timestamptz
)
RETURNS SETOF pending_machine_usage
LANGUAGE sql STABLE PARALLEL SAFE
AS $$
    SELECT p_machine_id, span.asleep, span.started_at, span.ended_at, p_org_id, owner.project_id,
           p_machine_pool_id, owner.agent_id, owner.agent_profile_id
    FROM machine_period_spans(p_active_started_at, p_active_ended_at, p_asleep_started_at, p_asleep_ended_at) span
    CROSS JOIN (
        SELECT project_id, agent_id, agent_profile_id
        FROM machine_usage_owners
        WHERE org_id = p_org_id AND machine_id = p_machine_id
        ORDER BY created_at, id
        LIMIT 1
    ) owner
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION machines_stamp_active_period() RETURNS trigger AS $$
BEGIN
    IF OLD.lifecycle_state = 'active' AND OLD.active_started_at IS NULL THEN
        NEW.active_started_at := least(OLD.lifecycle_changed_at, OLD.asleep_since);
    ELSIF NEW.lifecycle_state = 'active' THEN
        NEW.active_started_at := coalesce(NEW.active_started_at, NEW.lifecycle_changed_at);
    END IF;
    IF NEW.lifecycle_state <> 'active' THEN
        NEW.active_ended_at := coalesce(
            NEW.active_ended_at, greatest(NEW.lifecycle_changed_at, NEW.active_started_at)
        );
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
    INSERT INTO pending_machine_usage
    SELECT usage.*
    FROM machine_usage_periods(
        NEW.org_id, NEW.id, NEW.machine_pool_id,
        CASE WHEN NEW.lifecycle_state <> 'active' THEN NEW.active_started_at END,
        CASE WHEN NEW.lifecycle_state <> 'active' THEN NEW.active_ended_at END,
        OLD.asleep_since,
        CASE WHEN NEW.lifecycle_state = 'active' THEN statement_timestamp() ELSE NEW.active_ended_at END
    ) usage
    ON CONFLICT DO NOTHING;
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

CREATE TABLE machine_usage_cutoff AS SELECT statement_timestamp() AS captured_at;

CREATE VIEW machine_usage_spans AS
WITH periods AS NOT MATERIALIZED (
    SELECT pending.org_id, pending.project_id, pending.agent_profile_id, pending.agent_id, pending.machine_pool_id,
           pending.asleep, pending.started_at, pending.ended_at,
           (extract(epoch FROM pending.ended_at - pending.started_at) * 1000)::bigint AS ms
    FROM pending_machine_usage pending
    UNION ALL
    SELECT machine.org_id, owner.project_id, owner.agent_profile_id, owner.agent_id, machine.machine_pool_id,
           open.asleep, open.started_at, open.ended_at,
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
       CASE WHEN periods.asleep THEN 0 ELSE periods.ms END AS active_ms,
       CASE WHEN periods.asleep THEN periods.ms ELSE 0 END AS asleep_ms
FROM periods
UNION ALL
SELECT periods.org_id, periods.project_id, periods.agent_profile_id, NULL::uuid, NULL::uuid, periods.started_at,
       periods.ended_at, CASE WHEN periods.asleep THEN 0 ELSE periods.ms END,
       CASE WHEN periods.asleep THEN periods.ms ELSE 0 END
FROM periods
WHERE periods.agent_profile_id IS NOT NULL;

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
CREATE FUNCTION machine_usage_for_series(
    p_org_id uuid, p_since timestamptz, p_until timestamptz, p_projects uuid[], p_profiles uuid[],
    p_subagents boolean, p_include_hourly boolean DEFAULT true
)
RETURNS SETOF machine_usage_spans
LANGUAGE sql STABLE PARALLEL SAFE
AS $$
    WITH roots AS NOT MATERIALIZED (
        SELECT root.project_id, root.id FROM agents root
        WHERE root.org_id = p_org_id AND root.parent_agent_id IS NULL
          AND root.agent_profile_id = ANY(p_profiles)
          AND (p_projects IS NULL OR root.project_id = ANY(p_projects))
    ), candidates AS NOT MATERIALIZED (
        SELECT u.*
        FROM machine_usage_with_pending(p_org_id, p_since, p_until, p_include_hourly) u
        WHERE u.agent_profile_id IS NULL AND u.agent_id IS NOT NULL
          AND (p_projects IS NULL OR u.project_id = ANY(p_projects))
    )
    SELECT c.* FROM candidates c WHERE p_profiles IS NULL
    UNION ALL
    SELECT c.* FROM candidates c
    WHERE p_profiles IS NOT NULL
      AND c.agent_id = ANY(ARRAY(
          SELECT id FROM roots WHERE NOT p_subagents
          UNION ALL
          SELECT member.id FROM roots root
          JOIN agents member ON member.project_id = root.project_id AND member.root_agent_id = root.id
          WHERE p_subagents
      ))
$$;
-- +goose StatementEnd
