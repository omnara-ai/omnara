-- +goose Up
ALTER TABLE records ADD COLUMN legacy_value text;
