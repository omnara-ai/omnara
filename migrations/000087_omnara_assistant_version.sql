-- +goose Up

ALTER TABLE agents RENAME COLUMN assistant_definition_version TO omnara_assistant_definition_version;
