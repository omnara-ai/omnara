-- +goose NO TRANSACTION
-- +goose Up

DROP TRIGGER IF EXISTS model_call_contexts_queue_cost ON model_call_contexts;

DROP FUNCTION IF EXISTS queue_model_call_cost();

ALTER TABLE pending_model_costs
    DROP COLUMN IF EXISTS day,
    ALTER COLUMN hour SET NOT NULL,
    ALTER COLUMN configured_model_revision_id SET NOT NULL;
