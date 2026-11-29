-- +goose NO TRANSACTION
-- +goose Up

ALTER TABLE agents VALIDATE CONSTRAINT agents_assistant_definition_version_check;

DROP INDEX CONCURRENTLY IF EXISTS agents_assistant_definition_idx;

CREATE INDEX CONCURRENTLY agents_assistant_definition_idx
    ON agents(assistant_definition_version, id)
    WHERE assistant_definition_version IS NOT NULL;
