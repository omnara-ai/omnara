-- +goose Up
ALTER TABLE records DROP COLUMN legacy_value;
