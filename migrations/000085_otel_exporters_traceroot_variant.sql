-- +goose Up

ALTER TABLE otel_exporters
    DROP CONSTRAINT otel_exporters_variant_check,
    ADD CONSTRAINT otel_exporters_variant_check
        CHECK (variant IN ('otel', 'langfuse', 'braintrust', 'langsmith', 'traceroot'));
