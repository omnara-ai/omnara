-- +goose Up

SELECT set_config('lock_timeout', '1s', true)
WHERE current_setting('lock_timeout') = '0' OR current_setting('lock_timeout')::interval > interval '1 second';

DROP TRIGGER model_call_contexts_queue_cost ON model_call_contexts;
DROP FUNCTION queue_model_call_cost();
