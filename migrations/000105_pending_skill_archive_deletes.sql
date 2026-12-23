-- +goose Up

CREATE TABLE pending_skill_archive_deletes (
    revision_id uuid PRIMARY KEY REFERENCES skill_revisions(id),
    retry_at    timestamptz NOT NULL DEFAULT (statement_timestamp() + interval '1 minute')
);

CREATE INDEX pending_skill_archive_deletes_due_idx
    ON pending_skill_archive_deletes (retry_at, revision_id);

-- +goose StatementBegin
CREATE FUNCTION queue_skill_archive_delete()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    INSERT INTO pending_skill_archive_deletes (revision_id) VALUES (NEW.id);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER queue_skill_archive_delete
AFTER UPDATE OF deleted_at ON skill_revisions
FOR EACH ROW WHEN (OLD.deleted_at IS NULL AND NEW.deleted_at IS NOT NULL)
EXECUTE FUNCTION queue_skill_archive_delete();
