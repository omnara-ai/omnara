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
    CHECK (CASE
        WHEN agent_id IS NULL THEN agent_profile_id IS NOT NULL AND machine_pool_id IS NULL
        ELSE agent_profile_id IS NULL AND machine_pool_id IS NOT NULL
    END),
    FOREIGN KEY (org_id, project_id) REFERENCES projects(org_id, id),
    FOREIGN KEY (project_id, agent_profile_id) REFERENCES agent_profiles(project_id, id),
    FOREIGN KEY (project_id, agent_id) REFERENCES agents(project_id, id),
    FOREIGN KEY (org_id, machine_pool_id) REFERENCES machine_pools(org_id, id)
);

CREATE UNIQUE INDEX hourly_machine_usage_scope_hour_idx
    ON hourly_machine_usage(org_id, project_id, agent_profile_id, agent_id, hour, machine_pool_id)
    NULLS NOT DISTINCT;

CREATE INDEX hourly_machine_usage_agent_usage_idx ON hourly_machine_usage(org_id, hour) WHERE agent_id IS NOT NULL;
