-- +goose NO TRANSACTION
-- +goose Up

DROP TABLE IF EXISTS daily_model_costs;

DROP INDEX CONCURRENTLY IF EXISTS model_call_contexts_org_usage_created_idx;
