-- +goose Up

ALTER TABLE machines VALIDATE CONSTRAINT machines_active_period_check;
ALTER TABLE machine_usage_periods VALIDATE CONSTRAINT machine_usage_periods_machine_fkey;
ALTER TABLE hourly_machine_usage
    VALIDATE CONSTRAINT hourly_machine_usage_profile_fk,
    VALIDATE CONSTRAINT hourly_machine_usage_pool_fk,
    VALIDATE CONSTRAINT hourly_machine_usage_agent_fk;
