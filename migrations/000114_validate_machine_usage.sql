-- +goose Up

ALTER TABLE machines VALIDATE CONSTRAINT machines_active_period_check;
ALTER TABLE pending_machine_usage VALIDATE CONSTRAINT pending_machine_usage_machine_fkey;
ALTER TABLE hourly_machine_usage
    VALIDATE CONSTRAINT hourly_machine_usage_profile_fk,
    VALIDATE CONSTRAINT hourly_machine_usage_pool_fk,
    VALIDATE CONSTRAINT hourly_machine_usage_agent_fk;
