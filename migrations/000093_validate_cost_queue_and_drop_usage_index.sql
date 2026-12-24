-- +goose NO TRANSACTION
-- +goose Up

ALTER TABLE pending_model_costs
    VALIDATE CONSTRAINT pending_model_costs_hour_and_revision,
    VALIDATE CONSTRAINT pending_model_costs_hour_check;

DROP INDEX CONCURRENTLY IF EXISTS model_call_contexts_org_usage_created_idx;
