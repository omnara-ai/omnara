-- +goose Up

CREATE TABLE hourly_machine_usage (
    org_id uuid NOT NULL,
    project_id uuid NOT NULL,
    agent_profile_id uuid,
    agent_id uuid,
    machine_pool_id uuid,
    hour timestamptz NOT NULL,
    active_ms bigint NOT NULL,
    asleep_ms bigint NOT NULL,
    CHECK (hour = date_trunc('hour', hour, 'UTC')),
    CHECK (active_ms >= 0 AND asleep_ms >= 0),
    CONSTRAINT hourly_machine_usage_agent_or_profile CHECK (CASE
        WHEN agent_id IS NULL THEN machine_pool_id IS NULL
        ELSE agent_profile_id IS NULL AND machine_pool_id IS NOT NULL
    END),
    FOREIGN KEY (org_id, project_id) REFERENCES projects(org_id, id)
);

CREATE UNIQUE INDEX hourly_machine_usage_scope_hour_idx
    ON hourly_machine_usage(org_id, project_id, agent_profile_id, agent_id, hour, machine_pool_id)
    NULLS NOT DISTINCT;

CREATE INDEX hourly_machine_usage_agent_usage_idx ON hourly_machine_usage(org_id, hour) WHERE agent_id IS NOT NULL;

CREATE INDEX hourly_machine_usage_project_hour_idx
    ON hourly_machine_usage(org_id, project_id, hour) WHERE machine_pool_id IS NOT NULL;

CREATE INDEX hourly_machine_usage_profile_hour_idx
    ON hourly_machine_usage(org_id, project_id, hour) WHERE machine_pool_id IS NULL;

CREATE INDEX hourly_machine_usage_org_profile_hour_idx
    ON hourly_machine_usage(org_id, hour) WHERE machine_pool_id IS NULL;
