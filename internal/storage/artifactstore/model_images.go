package artifactstore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/blobstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
)

const modelImageVersion = 1

type ImageRepresentation string

const (
	ImageOriginal    ImageRepresentation = "original"
	ImageJPEG        ImageRepresentation = "jpeg"
	ImageUnavailable ImageRepresentation = "unavailable"
)

type ModelArtifact struct {
	ID           uuid.UUID
	ContentType  string
	Filename     string
	SizeBytes    int64
	Image        ImageRepresentation
	PreviewBytes int64
	agentID      uuid.UUID
	digest       string
}

func (s *Store) ListModelArtifacts(
	ctx context.Context, projectID, agentID uuid.UUID, ids []uuid.UUID,
) ([]ModelArtifact, error) {
	if projectID == uuid.Nil || agentID == uuid.Nil {
		return nil, errors.New("project id and agent id are required")
	}
	rows, err := s.q.ListModelArtifacts(ctx, dbsqlc.ListModelArtifactsParams{
		ProjectID: projectID, AgentID: agentID, Ids: ids, Version: modelImageVersion,
	})
	if err != nil {
		return nil, fmt.Errorf("list model artifacts: %w", err)
	}
	records := make([]ModelArtifact, 0, len(rows))
	for _, row := range rows {
		records = append(records, ModelArtifact{
			ID: row.ID, agentID: row.AgentID, ContentType: row.ContentType, Filename: row.Filename,
			SizeBytes: row.SizeBytes, digest: row.Digest,
			Image: ImageRepresentation(row.Representation), PreviewBytes: row.PreviewBytes,
		})
	}
	return records, nil
}

func (a ModelArtifact) previewKey() string {
	return fmt.Sprintf("%s.model-v%d.jpg", artifactObjectKey(a.agentID, a.ID), modelImageVersion)
}

func (s *Store) ReadModelArtifact(ctx context.Context, a ModelArtifact) ([]byte, error) {
	if s.blobs == nil {
		return nil, ErrBlobStoreNotConfigured
	}
	key := artifactObjectKey(a.agentID, a.ID)
	size := a.SizeBytes
	if a.Image == ImageJPEG {
		key, size = a.previewKey(), a.PreviewBytes
	}
	data, meta, err := s.blobs.GetBlob(ctx, key)
	if err == nil && int64(len(data)) != size {
		err = errors.New("artifact content does not match metadata")
	}
	if err == nil && strings.HasPrefix(a.ContentType, "image/") &&
		blobstore.ContentDigest(data) != meta.Digest {
		err = errors.New("image digest mismatch")
	}
	if err == nil && a.Image != ImageJPEG && a.digest != "" && meta.Digest != a.digest {
		err = errors.New("original artifact digest mismatch")
	}
	if err != nil {
		return nil, wrapContentError(ctx, "read", key, err)
	}
	return data, nil
}

func (s *Store) SaveModelImage(ctx context.Context, a ModelArtifact, kind ImageRepresentation, data []byte) error {
	if a.agentID == uuid.Nil || a.ID == uuid.Nil || !strings.HasPrefix(a.ContentType, "image/") {
		return errors.New("model image requires an image artifact")
	}
	params := dbsqlc.SaveModelImageParams{
		ArtifactID: a.ID, AgentID: a.agentID, Version: modelImageVersion, Representation: string(kind),
	}
	if kind == ImageJPEG {
		if s.blobs == nil {
			return ErrBlobStoreNotConfigured
		}
		key := a.previewKey()
		meta, err := s.blobs.PutBlob(ctx, key, data)
		if err != nil {
			return wrapContentError(ctx, "upload", key, err)
		}
		params.PreviewBytes = &meta.SizeBytes
	}
	return s.q.SaveModelImage(ctx, params)
}
