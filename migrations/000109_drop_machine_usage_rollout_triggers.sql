-- +goose Up

DROP TRIGGER machines_queue_usage ON machines;
DROP FUNCTION machines_queue_usage();
DROP TRIGGER machines_stamp_active_period ON machines;
DROP FUNCTION machines_stamp_active_period();
