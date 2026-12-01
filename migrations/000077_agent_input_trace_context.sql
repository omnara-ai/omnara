-- +goose Up

-- The W3C traceparent sent with the request that created the input, so the
-- turn it opens can join the caller's trace. The check is added NOT VALID so
-- this transaction never scans agent_inputs while holding its lock. The next
-- migration validates it.
ALTER TABLE agent_inputs
    ADD COLUMN trace_parent text,
    ADD CONSTRAINT agent_inputs_trace_parent_check
        CHECK (trace_parent IS NULL OR trace_parent ~ '^00-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$')
        NOT VALID;
