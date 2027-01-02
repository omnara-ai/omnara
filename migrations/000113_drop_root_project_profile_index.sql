-- +goose NO TRANSACTION
-- +goose Up

-- Migration 109 covers the previous root project/profile prefix.
DROP INDEX CONCURRENTLY IF EXISTS agents_root_project_profile_idx;
