-- +goose NO TRANSACTION
-- +goose Up

DROP INDEX CONCURRENTLY IF EXISTS agents_assistant_idx;

CREATE INDEX CONCURRENTLY agents_assistant_idx
    ON agents(id)
    WHERE assistant_definition_version IS NOT NULL;
