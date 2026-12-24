-- +goose NO TRANSACTION
-- +goose Up

DROP INDEX CONCURRENTLY IF EXISTS hourly_model_costs_project_agent_usage_idx;

-- Only agent rows have a revision. This keeps profile queries on the agent lookup path.
CREATE INDEX CONCURRENTLY hourly_model_costs_project_agent_usage_idx
    ON hourly_model_costs(org_id, project_id, hour)
    WHERE configured_model_revision_id IS NOT NULL;
