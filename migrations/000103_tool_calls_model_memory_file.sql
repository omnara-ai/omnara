-- +goose NO TRANSACTION
-- +goose Up

DROP INDEX CONCURRENTLY IF EXISTS tool_calls_model_memory_file_idx;

CREATE INDEX CONCURRENTLY tool_calls_model_memory_file_idx
    ON tool_calls(agent_id, md5(input->>'path'))
    WHERE type = 'built_in'
      AND caller = 'model'
      AND name IN ('storage_read', 'storage_write', 'storage_upload', 'storage_download');
