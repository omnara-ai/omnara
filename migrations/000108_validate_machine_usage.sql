-- +goose Up

ALTER TABLE machines VALIDATE CONSTRAINT machines_active_period_check;
ALTER TABLE pending_machine_usage VALIDATE CONSTRAINT pending_machine_usage_machine_fkey;
