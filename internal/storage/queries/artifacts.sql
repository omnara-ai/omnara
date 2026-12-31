-- name: InsertArtifact :one
WITH inserted AS (
  INSERT INTO artifacts(id, agent_id, content_type, filename, digest, size_bytes, idempotency_key, created_at)
  SELECT sqlc.arg(id), agent.id,
         sqlc.arg(content_type), sqlc.narg(filename),
         sqlc.narg(digest), sqlc.narg(size_bytes), sqlc.narg(idempotency_key), transaction_timestamp()
  FROM agents agent
  WHERE agent.project_id = sqlc.arg(project_id) AND agent.id = sqlc.arg(agent_id)
  RETURNING id, agent_id, content_type, filename, digest, size_bytes, idempotency_key, created_at
)
SELECT inserted.id, agent.project_id, inserted.agent_id, inserted.content_type,
       coalesce(inserted.filename, '') AS filename,
       coalesce(inserted.digest, '') AS digest,
       inserted.size_bytes,
       coalesce(inserted.idempotency_key, '') AS idempotency_key,
       inserted.created_at
FROM inserted
JOIN agents agent ON agent.id = inserted.agent_id;

-- name: GetArtifact :one
SELECT artifact.id, agent.project_id, artifact.agent_id, artifact.content_type,
       coalesce(artifact.filename, '') AS filename, coalesce(artifact.digest, '') AS digest,
       artifact.size_bytes, coalesce(artifact.idempotency_key, '') AS idempotency_key,
       artifact.created_at
FROM artifacts artifact
JOIN agents agent ON agent.id = artifact.agent_id
WHERE agent.project_id = sqlc.arg(project_id) AND artifact.agent_id = sqlc.arg(agent_id) AND artifact.id = sqlc.arg(id);

-- name: GetArtifactByIdempotencyKey :one
SELECT artifact.id, agent.project_id, artifact.agent_id, artifact.content_type,
       coalesce(artifact.filename, '') AS filename, coalesce(artifact.digest, '') AS digest,
       artifact.size_bytes, coalesce(artifact.idempotency_key, '') AS idempotency_key,
       artifact.created_at
FROM artifacts artifact
JOIN agents agent ON agent.id = artifact.agent_id
WHERE agent.project_id = sqlc.arg(project_id) AND artifact.agent_id = sqlc.arg(agent_id) AND artifact.idempotency_key = sqlc.arg(idempotency_key)::text;

-- name: ListModelArtifacts :many
SELECT artifact.id, artifact.agent_id, artifact.content_type,
       coalesce(artifact.filename, '') AS filename, coalesce(artifact.digest, '') AS digest,
       coalesce(artifact.size_bytes, 0)::bigint AS size_bytes,
       coalesce(img.representation, '') AS representation,
       coalesce(img.preview_bytes, 0)::bigint AS preview_bytes
FROM artifacts artifact
JOIN agents agent ON agent.id = artifact.agent_id
LEFT JOIN artifact_model_images img ON img.artifact_id = artifact.id AND img.version = sqlc.arg(version)
WHERE agent.project_id = sqlc.arg(project_id) AND artifact.agent_id = sqlc.arg(agent_id)
  AND artifact.id = ANY(sqlc.arg(ids)::uuid[]);

-- name: SaveModelImage :exec
INSERT INTO artifact_model_images (artifact_id, version, representation, preview_bytes)
SELECT id, sqlc.arg(version), sqlc.arg(representation), sqlc.narg(preview_bytes)
FROM artifacts
WHERE id = sqlc.arg(artifact_id) AND agent_id = sqlc.arg(agent_id)
ON CONFLICT (artifact_id, version) DO UPDATE
SET representation = excluded.representation, preview_bytes = excluded.preview_bytes;

-- name: ListAgentArtifacts :many
(SELECT a.id, a.filename, a.digest, a.size_bytes, a.content_type, a.created_at
 FROM artifacts a
 WHERE a.agent_id = sqlc.arg(agent_id)
   AND a.id = sqlc.narg(artifact_id)::uuid
)
UNION ALL
(SELECT a.id, a.filename, a.digest, a.size_bytes, a.content_type, a.created_at
 FROM artifacts a
 WHERE sqlc.narg(artifact_id)::uuid IS NULL
   AND a.agent_id = sqlc.arg(agent_id)
   AND ('/artifacts/' || regexp_replace(coalesce(a.filename, ''), '^.*[/\\]', '')) COLLATE "C" ~ sqlc.arg(pattern)::text
 ORDER BY a.id DESC
 LIMIT sqlc.arg(row_limit)::integer + sqlc.arg(row_offset)::integer)
ORDER BY id DESC
LIMIT sqlc.arg(row_limit)
OFFSET sqlc.arg(row_offset);
