-- +goose Up
CREATE TABLE records (id bigint PRIMARY KEY, legacy_value text);
