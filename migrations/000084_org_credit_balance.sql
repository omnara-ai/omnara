-- +goose Up

ALTER TABLE org_managed_work_admission
    ADD COLUMN balance_usd_micros bigint;
