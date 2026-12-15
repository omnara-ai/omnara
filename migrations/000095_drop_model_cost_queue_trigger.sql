-- +goose Up

DROP TRIGGER model_call_contexts_queue_cost ON model_call_contexts;
DROP FUNCTION queue_model_call_cost();
