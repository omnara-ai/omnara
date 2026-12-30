-- +goose NO TRANSACTION
-- +goose Up

DROP INDEX CONCURRENTLY IF EXISTS agent_machine_bindings_pool_machine_idx;

CREATE UNIQUE INDEX CONCURRENTLY agent_machine_bindings_pool_machine_idx
    ON agent_machine_bindings(org_id, machine_id)
    WHERE binding_kind = 'pool';
