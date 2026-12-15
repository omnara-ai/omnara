-- +goose Up

ALTER TABLE hourly_machine_usage
    ADD FOREIGN KEY (org_id, machine_pool_id) REFERENCES machine_pools(org_id, id);
