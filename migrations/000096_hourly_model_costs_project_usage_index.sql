-- +goose NO TRANSACTION
-- +goose Up

DROP INDEX CONCURRENTLY IF EXISTS hourly_model_costs_project_usage_idx;

CREATE INDEX CONCURRENTLY hourly_model_costs_project_usage_idx
    ON hourly_model_costs(org_id, project_id, hour)
    WHERE configured_model_revision_id IS NOT NULL;
