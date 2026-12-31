-- +goose Up
CREATE TABLE artifact_model_images (
    artifact_id uuid NOT NULL REFERENCES artifacts(id) ON DELETE CASCADE,
    version integer NOT NULL CHECK (version > 0),
    representation text NOT NULL,
    preview_bytes bigint,
    PRIMARY KEY (artifact_id, version),
    CHECK (
        (representation IN ('original', 'unavailable') AND preview_bytes IS NULL)
        OR (representation = 'jpeg' AND preview_bytes IS NOT NULL AND preview_bytes > 0)
    )
);
