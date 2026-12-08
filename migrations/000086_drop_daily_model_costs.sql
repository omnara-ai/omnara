-- +goose NO TRANSACTION
-- +goose Up

DROP TABLE IF EXISTS daily_model_costs;

DROP INDEX CONCURRENTLY IF EXISTS pending_model_costs_agent_idx;

CREATE INDEX CONCURRENTLY pending_model_costs_agent_idx ON pending_model_costs(org_id, project_id, agent_id);

DROP INDEX CONCURRENTLY IF EXISTS pending_model_costs_profile_idx;

CREATE INDEX CONCURRENTLY pending_model_costs_profile_idx
    ON pending_model_costs(org_id, project_id, agent_profile_id)
    WHERE agent_profile_id IS NOT NULL;

DROP INDEX CONCURRENTLY IF EXISTS pending_model_costs_org_idx;

DROP INDEX CONCURRENTLY IF EXISTS model_call_contexts_org_usage_created_idx;
