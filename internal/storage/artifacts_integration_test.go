//go:build integration

package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/blobstore"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationblob"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	log "github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/require"
)

type recordingBlobStore struct {
	putKeys             []string
	deleteKeys          []string
	deleteContextErrors []error
	putErr              error
	getErr              error
	deleteErr           error
	content             map[string][]byte
	afterPut            func()
	beforeDelete        func(context.Context)
}

func newRecordingBlobStore() *recordingBlobStore {
	return &recordingBlobStore{content: map[string][]byte{}}
}

func (s *recordingBlobStore) PutBlob(ctx context.Context, key string, content []byte) (blobstore.Metadata, error) {
	_ = ctx
	s.putKeys = append(s.putKeys, key)
	if s.putErr != nil {
		return blobstore.Metadata{}, s.putErr
	}
	s.content[key] = append([]byte(nil), content...)
	if s.afterPut != nil {
		s.afterPut()
	}
	return blobstore.Metadata{Digest: blobstore.ContentDigest(content), SizeBytes: int64(len(content))}, nil
}

func (s *recordingBlobStore) GetBlob(ctx context.Context, key string) ([]byte, blobstore.Metadata, error) {
	_ = ctx
	if s.getErr != nil {
		return nil, blobstore.Metadata{}, s.getErr
	}
	content, ok := s.content[key]
	if !ok {
		return nil, blobstore.Metadata{}, blobstore.ErrNotFound
	}
	return append([]byte(nil), content...), blobstore.Metadata{
		Digest:    blobstore.ContentDigest(content),
		SizeBytes: int64(len(content)),
	}, nil
}

func (s *recordingBlobStore) DeleteBlob(ctx context.Context, key string) error {
	if s.beforeDelete != nil {
		s.beforeDelete(ctx)
	}
	s.deleteKeys = append(s.deleteKeys, key)
	s.deleteContextErrors = append(s.deleteContextErrors, ctx.Err())
	if s.deleteErr != nil {
		return s.deleteErr
	}
	delete(s.content, key)
	return nil
}

func TestCreateArtifactContentRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, WithBlobStore(integrationblob.MustOpen(t, ctx)))
	agentID := mustCreateAgent(t, ctx, store)

	record, err := store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
		ProjectID:   testProjectID,
		AgentID:     agentID,
		ContentType: "image/png",
		Filename:    "diagram.png",
		Content:     []byte("png bytes"),
	})
	require.NoError(t, err, "create artifact")
	require.True(t, record.Created, "expected newly created artifact")
	require.Equal(t, "diagram.png", record.Filename, "unexpected record metadata: %+v", record)
	require.Equal(t, "image/png", record.ContentType, "unexpected record metadata: %+v", record)
	require.NotNil(t, record.SizeBytes, "unexpected size")
	require.Equal(t, int64(len("png bytes")), *record.SizeBytes, "unexpected size")
	require.True(t, strings.HasPrefix(record.Digest, "sha256:"), "unexpected digest: %q", record.Digest)
	content, loaded, err := store.Artifacts().GetArtifactBlob(ctx, testProjectID, agentID, record.ID)
	require.NoError(t, err, "get artifact blob")
	require.Equal(t, "png bytes", string(content), "got content %q", content)
	require.Equal(t, record.Digest, loaded.Digest, "loaded record mismatch: %+v vs %+v", loaded, record)
	require.Equal(t, "diagram.png", loaded.Filename, "loaded record mismatch: %+v vs %+v", loaded, record)
}

type blobResponseError struct {
	error
	code string
}

func (e blobResponseError) Unwrap() error          { return e.error }
func (e blobResponseError) ErrorCode() string      { return e.code }
func (blobResponseError) HTTPStatusCode() int      { return 403 }
func (blobResponseError) ServiceRequestID() string { return "storage-request-id" }

type s3ResponseError struct{ blobResponseError }

func (s3ResponseError) ServiceHostID() string { return "" }

func TestArtifactContentErrorsHideProviderDetails(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	blobs := newRecordingBlobStore()
	store := newIntegrationStore(pool, WithBlobStore(blobs))
	input := artifactstore.CreateArtifactInput{
		ProjectID: testProjectID, AgentID: mustCreateAgent(t, ctx, store),
		ContentType: "text/plain", Content: []byte("test"),
	}
	record, err := store.Artifacts().CreateArtifact(ctx, input)
	require.NoError(t, err)

	var logs bytes.Buffer
	ctx = log.WithLogger(ctx, slog.New(log.NewJSONHandler(&logs, nil)))
	readCtx, event := log.Start(ctx, "worker.loop")
	event.Done(readCtx)
	private := errors.New("private object key and request ID")
	for _, tc := range []struct {
		cause    blobResponseError
		reason   string
		wantCode any
	}{
		{blobResponseError{private, "AccessDenied"}, "denied_or_missing", "AccessDenied"},
		{blobResponseError{&net.OpError{Op: "read", Err: private}, "AccessDenied"}, "denied_or_missing", "AccessDenied"},
		{blobResponseError{private, "SignatureDoesNotMatch"}, "http", "SignatureDoesNotMatch"},
		{blobResponseError{private, private.Error()}, "http", nil},
		{blobResponseError{io.ErrUnexpectedEOF, ""}, "unexpected_eof", nil},
		{blobResponseError{context.DeadlineExceeded, ""}, "timeout", nil},
	} {
		logs.Reset()
		blobs.getErr = s3ResponseError{tc.cause}
		_, _, err = store.Artifacts().GetArtifactBlob(readCtx, input.ProjectID, input.AgentID, record.ID)
		require.ErrorIs(t, err, blobs.getErr)
		require.NotErrorIs(t, err, storeerr.ErrNotFound)
		require.EqualError(t, err, "could not read artifact content")
		var warning map[string]any
		require.NoError(t, json.Unmarshal(logs.Bytes(), &warning))
		require.Equal(t, "warn", warning["level"])
		require.Equal(t, "worker.loop", warning["parent.event.name"])
		require.Equal(t, "read", warning["artifact.storage.operation"])
		require.Equal(t, tc.reason, warning["artifact.storage.reason"])
		require.Equal(t, artifactObjectKey(record.AgentID, record.ID), warning["blob.key"])
		require.Equal(t, float64(403), warning["artifact.storage.http_status"])
		require.Equal(t, tc.cause.ServiceRequestID(), warning["artifact.storage.request_id"])
		require.Equal(t, tc.wantCode, warning["artifact.storage.code"])
		require.NotContains(t, logs.String(), private.Error())
	}

	logs.Reset()
	blobs.getErr = fmt.Errorf("get identity: %w", blobResponseError{private, "AccessDenied"})
	_, _, err = store.Artifacts().GetArtifactBlob(readCtx, input.ProjectID, input.AgentID, record.ID)
	require.ErrorIs(t, err, private)
	require.EqualError(t, err, "could not read artifact content")
	var upstream map[string]any
	require.NoError(t, json.Unmarshal(logs.Bytes(), &upstream))
	require.Equal(t, "non_s3_http", upstream["artifact.storage.reason"])
	require.NotContains(t, upstream, "artifact.storage.http_status")
	require.NotContains(t, upstream, "artifact.storage.request_id")
	require.NotContains(t, upstream, "artifact.storage.code")
	require.NotContains(t, logs.String(), private.Error())

	logs.Reset()
	blobs.getErr = blobstore.ErrMissingDigest
	_, _, err = store.Artifacts().GetArtifactBlob(readCtx, input.ProjectID, input.AgentID, record.ID)
	require.ErrorIs(t, err, blobstore.ErrMissingDigest)
	require.Contains(t, logs.String(), `"artifact.storage.reason":"missing_digest"`)

	logs.Reset()
	blobs.putErr = context.DeadlineExceeded
	_, err = store.Artifacts().CreateArtifact(ctx, input)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualError(t, err, "could not upload artifact content")
	var warning map[string]any
	require.NoError(t, json.Unmarshal(logs.Bytes(), &warning))
	require.Equal(t, "timeout", warning["artifact.storage.reason"])
	require.Len(t, blobs.putKeys, 2)
	require.Equal(t, blobs.putKeys[1], warning["blob.key"])

	logs.Reset()
	blobs.putErr = context.Canceled
	_, err = store.Artifacts().CreateArtifact(ctx, input)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, logs.String())
}

func TestCreateArtifactRequiresBlobStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)

	_, err := store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
		ProjectID:   testProjectID,
		AgentID:     agentID,
		ContentType: "image/png",
		Content:     []byte("png bytes"),
	})
	require.ErrorIs(t, err, artifactstore.ErrBlobStoreNotConfigured,
		"create artifact without blob store error = %v, want ErrBlobStoreNotConfigured", err)
}

func TestCreateArtifactMaxBytesRejectsBeforeUpload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	blobs := newRecordingBlobStore()
	store := newIntegrationStore(pool, WithBlobStore(blobs))
	agentID := mustCreateAgent(t, ctx, store)

	_, err := store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
		ProjectID:   testProjectID,
		AgentID:     agentID,
		ContentType: "image/png",
		Content:     []byte("png bytes"),
		MaxBytes:    3,
	})
	require.Error(t, err, "create artifact error")
	require.Contains(t, err.Error(), "artifact content exceeds 3 bytes", "create artifact error")
	require.Len(t, blobs.putKeys, 0, "uploaded blobs")
}

func TestCreateArtifactRejectsDatabaseUnsafeTextBeforeUpload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)

	for _, test := range []struct {
		name        string
		contentType string
		filename    string
		want        string
	}{
		{name: "NUL content type", contentType: "image/\x00png", want: "U+0000"},
		{name: "invalid UTF-8 content type", contentType: string([]byte{0xff}), want: "invalid UTF-8"},
		{name: "NUL filename", contentType: "image/png", filename: "before\x00after.png", want: "U+0000"},
		{name: "invalid UTF-8 filename", contentType: "image/png", filename: string([]byte{0xff}), want: "invalid UTF-8"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			blobs := newRecordingBlobStore()
			store := newIntegrationStore(pool, WithBlobStore(blobs))
			_, err := store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
				ProjectID:   testProjectID,
				AgentID:     agentID,
				ContentType: test.contentType,
				Filename:    test.filename,
				Content:     []byte("artifact bytes"),
			})
			require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "create artifact error")
			require.Contains(t, err.Error(), test.want, "create artifact error")
			require.Len(t, blobs.putKeys, 0, "uploaded blobs")
		})
	}
}

func TestCreateArtifactCleansUploadedBlobWhenDBInsertFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	blobs := newRecordingBlobStore()
	store := newIntegrationStore(pool, WithBlobStore(blobs))

	input := artifactstore.CreateArtifactInput{
		ProjectID:   testProjectID,
		AgentID:     testID("missing_artifact_cleanup_agent"),
		ContentType: "image/png",
		Content:     []byte("png bytes"),
	}
	_, err := store.Artifacts().CreateArtifact(ctx, input)
	require.ErrorIs(t, err, storeerr.ErrNotFound)
	require.Len(t, blobs.putKeys, 1, "uploaded blobs")
	require.Len(t, blobs.deleteKeys, 1, "deleted blobs")
	require.Equal(t, blobs.putKeys[0], blobs.deleteKeys[0], "deleted blobs")
	if _, ok := blobs.content[blobs.putKeys[0]]; ok {
		t.Fatalf("uploaded blob %q was not removed", blobs.putKeys[0])
	}

	var logs bytes.Buffer
	ctx = log.WithLogger(ctx, slog.New(log.NewJSONHandler(&logs, nil)))
	blobs.deleteErr = context.DeadlineExceeded
	blobs.beforeDelete = func(cleanupCtx context.Context) {
		_, bounded := cleanupCtx.Deadline()
		require.True(t, bounded)
	}
	_, err = store.Artifacts().CreateArtifact(ctx, input)
	require.ErrorIs(t, err, storeerr.ErrNotFound)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	require.Contains(t, logs.String(), "artifact.upload.cleanup")
	require.Contains(t, logs.String(), context.DeadlineExceeded.Error())
}

func TestCreateArtifactCleanupSurvivesRequestCancellation(t *testing.T) {
	t.Parallel()
	setupCtx := context.Background()
	pool := openIntegrationDB(t, setupCtx)
	seedMigratedDB(t, setupCtx, pool)
	blobs := newRecordingBlobStore()
	store := newIntegrationStore(pool, WithBlobStore(blobs))
	agentID := mustCreateAgent(t, setupCtx, store)
	ctx, cancel := context.WithCancel(setupCtx)
	blobs.afterPut = cancel

	_, err := store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
		ProjectID:   testProjectID,
		AgentID:     agentID,
		ContentType: "image/png",
		Content:     []byte("png bytes"),
	})
	require.Error(t, err, "expected create artifact to fail after request cancellation")
	require.Len(t, blobs.deleteKeys, 1, "deleted blobs")
	require.Len(t, blobs.deleteContextErrors, 1, "delete context errors")
	require.NoError(t, blobs.deleteContextErrors[0], "delete context errors")
}

func TestCreateArtifactIdempotentReplayAndConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	blobs := newRecordingBlobStore()
	store := newIntegrationStore(pool, WithBlobStore(blobs))
	agentID := mustCreateAgent(t, ctx, store)

	input := artifactstore.CreateArtifactInput{
		ProjectID:      testProjectID,
		AgentID:        agentID,
		ContentType:    "image/png",
		Filename:       "shot.png",
		Content:        []byte("same bytes"),
		IdempotencyKey: "upload:client-1:0",
	}
	first, err := store.Artifacts().CreateArtifact(ctx, input)
	require.NoError(t, err, "create artifact")
	replayed, err := store.Artifacts().CreateArtifact(ctx, input)
	require.NoError(t, err, "replay artifact")
	require.Equal(t, first.ID, replayed.ID, "replay minted a new artifact")
	require.False(t, replayed.Created, "replay should not report created")
	require.Len(t, blobs.putKeys, 1, "replay blob writes")
	require.Len(t, blobs.deleteKeys, 0, "replay blob writes")
	_, ok := blobs.content[blobs.putKeys[0]]
	require.True(t, ok, "replay deleted the original artifact blob")

	for _, field := range []string{"content", "content type", "filename"} {
		conflicting := input
		conflicting.Digest = first.Digest
		switch field {
		case "content":
			conflicting.Content = []byte("different bytes")
		case "content type":
			conflicting.ContentType = "image/jpeg"
		case "filename":
			conflicting.Filename = "other.png"
		}
		_, err := store.Artifacts().CreateArtifact(ctx, conflicting)
		require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict, "conflicting %s", field)
	}
	require.Len(t, blobs.putKeys, 1, "conflict blob writes")
	require.Len(t, blobs.deleteKeys, 0, "conflict blob writes")
}

func TestCreateArtifactConcurrentReplayCleanup(t *testing.T) {
	t.Parallel()
	for _, cleanupFails := range []bool{false, true} {
		name := "success"
		if cleanupFails {
			name = "failure"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			ctx := log.WithLogger(context.Background(), slog.New(slog.NewJSONHandler(&logs, nil)))
			pool := openIntegrationDB(t, ctx)
			seedMigratedDB(t, ctx, pool)
			blobs := newRecordingBlobStore()
			store := newIntegrationStore(pool, WithBlobStore(blobs))
			agentID := mustCreateAgent(t, ctx, store)
			input := artifactstore.CreateArtifactInput{
				ProjectID:      testProjectID,
				AgentID:        agentID,
				ContentType:    "image/png",
				Content:        []byte("same bytes"),
				IdempotencyKey: "upload:cleanup:0",
			}
			var winner artifactstore.ArtifactRecord
			blobs.afterPut = func() {
				blobs.afterPut = nil
				var err error
				winner, err = store.Artifacts().CreateArtifact(ctx, input)
				require.NoError(t, err, "create competing artifact during upload")
			}
			if cleanupFails {
				blobs.deleteErr = errors.New("injected blob deletion failure")
			}
			replayed, err := store.Artifacts().CreateArtifact(ctx, input)
			require.NoError(t, err, "replay artifact after competing create")
			require.False(t, replayed.Created, "replay = %+v", replayed)
			require.Equal(t, winner.ID, replayed.ID, "replay = %+v", replayed)
			require.Len(t, blobs.putKeys, 2, "replay cleanup writes")
			require.Len(t, blobs.deleteKeys, 1, "replay cleanup writes")
			require.Equal(t, blobs.putKeys[0], blobs.deleteKeys[0], "replay cleanup writes")
			require.True(t, bytes.Equal(blobs.content[blobs.putKeys[1]], input.Content),
				"replay cleanup changed the winning artifact's content")
			if !cleanupFails {
				_, ok := blobs.content[blobs.putKeys[0]]
				require.False(t, ok, "replay cleanup retained the losing upload")
				return
			}
			var event map[string]any
			require.NoError(t, json.Unmarshal(logs.Bytes(), &event), "decode cleanup warning logs=%s", logs.String())
			for key, want := range map[string]string{
				"event.name":    "artifact.replay.cleanup",
				"level":         "WARN",
				"project.id":    input.ProjectID.String(),
				"agent.id":      input.AgentID.String(),
				"artifact.id":   winner.ID.String(),
				"blob.key":      blobs.putKeys[0],
				"error.message": blobs.deleteErr.Error(),
			} {
				if event[key] != want {
					t.Errorf("cleanup warning %s = %v, want %q", key, event[key], want)
				}
			}
		})
	}
}

func TestCreateArtifactReleasesAgentBeforeBlobCleanup(t *testing.T) {
	t.Parallel()
	for _, archived := range []bool{false, true} {
		name := "idempotency conflict"
		if archived {
			name = "archived agent"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := openIntegrationDB(t, ctx)
			seedMigratedDB(t, ctx, pool)
			blobs := newRecordingBlobStore()
			store := newIntegrationStore(pool, WithBlobStore(blobs))
			agentID := mustCreateAgent(t, ctx, store)
			input := artifactstore.CreateArtifactInput{
				ProjectID: testProjectID, AgentID: agentID, ContentType: "text/plain",
				Content: []byte("original"), IdempotencyKey: "cleanup-lock",
			}
			wantErr := storeerr.ErrIdempotencyConflict
			if archived {
				user := mustCreateProjectOperatorUser(t, ctx, store, "cleanup-lock@example.com", "Cleanup Lock")
				_, _, err := store.Execution().ArchiveAgent(ctx, testProjectID, agentID, userPrincipal(user.ID))
				require.NoError(t, err, "archive agent")
				wantErr = storeerr.ErrStateTransitionConflict
			} else {
				winningInput := input
				input.Content = []byte("conflicting")
				blobs.afterPut = func() {
					blobs.afterPut = nil
					_, err := store.Artifacts().CreateArtifact(ctx, winningInput)
					require.NoError(t, err, "create competing artifact during upload")
				}
			}
			// Probe from another transaction synchronously inside the blob callback:
			// any retained agent lock would keep external cleanup from progressing.
			var probeErr error
			blobs.beforeDelete = func(context.Context) {
				probeCtx, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				probeTx := integrationdb.BeginTx(t, probeCtx, pool)
				_, probeErr = dbsqlc.New(probeTx).LockAgentInProject(probeCtx, dbsqlc.LockAgentInProjectParams{
					ProjectID: testProjectID, ID: agentID,
				})
				_ = probeTx.Rollback(ctx)
			}
			_, err := store.Artifacts().CreateArtifact(ctx, input)
			require.ErrorIs(t, err, wantErr, "create artifact error = %v, want %v", err, wantErr)
			require.Len(t, blobs.deleteKeys, 1, "cleanup deletes")
			require.NoError(t, probeErr, "cleanup deletes")
		})
	}
}

func TestCreateArtifactRejectsArchivedAgentButReplaysExisting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	blobs := newRecordingBlobStore()
	store := newIntegrationStore(pool, WithBlobStore(blobs))
	agentID := mustCreateAgent(t, ctx, store)
	user := mustCreateProjectOperatorUser(t, ctx, store, "artifact-archived@example.com", "Artifact Archived")
	input := artifactstore.CreateArtifactInput{
		ProjectID:      testProjectID,
		AgentID:        agentID,
		ContentType:    "image/png",
		Filename:       "shot.png",
		Content:        []byte("same bytes"),
		IdempotencyKey: "upload:archived:0",
	}
	first, err := store.Artifacts().CreateArtifact(ctx, input)
	require.NoError(t, err, "create artifact")
	_, _, err = store.Execution().ArchiveAgent(ctx, testProjectID, agentID, userPrincipal(user.ID))
	require.NoError(t, err, "archive agent")

	replayed, err := store.Artifacts().CreateArtifact(ctx, input)
	require.NoError(t, err, "replay archived agent artifact")
	require.False(t, replayed.Created, "archived replay = %+v", replayed)
	require.Equal(t, first.ID, replayed.ID, "archived replay = %+v", replayed)
	input.IdempotencyKey = "upload:archived:1"
	_, err = store.Artifacts().CreateArtifact(ctx, input)
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict,
		"new archived agent artifact error = %v, want ErrStateTransitionConflict", err)
	require.Len(t, blobs.putKeys, 2, "artifact blob writes")
	require.Len(t, blobs.deleteKeys, 1, "artifact blob writes")
	require.Equal(t, blobs.putKeys[1], blobs.deleteKeys[0], "artifact blob writes")
	var created int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM artifacts WHERE agent_id = $1 AND idempotency_key = $2`,
		agentID, input.IdempotencyKey).Scan(&created), "count post-archive artifacts")
	require.Equal(t, 0, created, "post-archive artifacts")
}

func TestCreateArtifactAndProjectDeletionSerializeAtAgent(t *testing.T) {
	t.Parallel()
	t.Run("artifact wins", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		pool := openIntegrationDB(t, ctx)
		seedMigratedDB(t, ctx, pool)
		blobs := newRecordingBlobStore()
		store := newIntegrationStore(pool, WithBlobStore(blobs))
		agentID := mustCreateAgent(t, ctx, store)
		user := mustCreateProjectOperatorUser(t, ctx, store, "artifact-project-delete-create@example.com",
			"Artifact Project Delete Create")
		actor, err := executionstore.OmnaraActorParams(testOrgID, userPrincipal(user.ID))
		require.NoError(t, err, "build project deletion actor")

		controlTx := integrationdb.BeginTx(t, ctx, pool)
		_, err = dbsqlc.New(controlTx).LockAgentInProject(ctx,
			dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: agentID})
		require.NoError(t, err, "lock agent before artifact creation")

		artifactDone := integrationdb.RunAsync(func() (artifactstore.ArtifactRecord, error) {
			return store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
				ProjectID:   testProjectID,
				AgentID:     agentID,
				ContentType: "image/png",
				Content:     []byte("artifact wins"),
			})
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentInProject", 1)

		deleteDone := integrationdb.RunAsyncError(func() error {
			_, deleteErr := store.Organizations().DeleteProjectOnceForIntegration(ctx, testOrgID, testProjectID, actor)
			return deleteErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentInProject", 2)
		require.NoError(t, controlTx.Commit(ctx), "release artifact creation control transaction")

		artifact := integrationdb.AwaitSuccess(t, artifactDone, "create artifact before project deletion")
		require.NoError(t, integrationdb.Await(t, deleteDone, "project deletion"), "delete project after artifact creation")
		var agentState string
		var projectDeleted, artifactExists bool
		require.NoError(t, pool.QueryRow(
			ctx,
			`SELECT agent.state,
			        project.deleted_at IS NOT NULL,
			        EXISTS (SELECT 1 FROM artifacts WHERE id = $3)
			 FROM agents agent
			 JOIN projects project ON project.id = agent.project_id
			 WHERE agent.id = $1 AND project.id = $2`,
			agentID,
			testProjectID,
			artifact.ID,
		).Scan(&agentState, &projectDeleted, &artifactExists), "load artifact creation winner state")
		require.Equal(t, "archived", agentState, "artifact creation winner state")
		require.True(t, projectDeleted, "artifact creation winner state")
		require.True(t, artifactExists, "artifact creation winner state")
		require.Len(t, blobs.putKeys, 1, "artifact creation winner blob writes")
		require.Len(t, blobs.deleteKeys, 0, "artifact creation winner blob writes")
	})

	t.Run("deletion wins", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		pool := openIntegrationDB(t, ctx)
		seedMigratedDB(t, ctx, pool)
		blobs := newRecordingBlobStore()
		store := newIntegrationStore(pool, WithBlobStore(blobs))
		agentID := mustCreateAgent(t, ctx, store)
		user := mustCreateProjectOperatorUser(t, ctx, store, "artifact-project-delete-delete@example.com",
			"Artifact Project Delete Delete")
		actor, err := executionstore.OmnaraActorParams(testOrgID, userPrincipal(user.ID))
		require.NoError(t, err, "build project deletion actor")

		controlTx := integrationdb.BeginTx(t, ctx, pool)
		_, err = dbsqlc.New(controlTx).LockAgentInProject(ctx,
			dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: agentID})
		require.NoError(t, err, "lock agent before project deletion")

		deleteDone := integrationdb.RunAsyncError(func() error {
			_, deleteErr := store.Organizations().DeleteProjectOnceForIntegration(ctx, testOrgID, testProjectID, actor)
			return deleteErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentInProject", 1)

		artifactDone := integrationdb.RunAsync(func() (artifactstore.ArtifactRecord, error) {
			return store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
				ProjectID:   testProjectID,
				AgentID:     agentID,
				ContentType: "image/png",
				Content:     []byte("deletion wins"),
			})
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentInProject", 2)
		require.NoError(t, controlTx.Commit(ctx), "release project deletion control transaction")

		require.NoError(t, integrationdb.Await(t, deleteDone, "project deletion"), "delete project before artifact creation")
		outcome := integrationdb.Await(t, artifactDone, "artifact creation")
		require.ErrorIs(t, outcome.Err, storeerr.ErrStateTransitionConflict,
			"artifact after project deletion error = %v, want state transition conflict", outcome.Err)
		var artifactCount int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*)::integer FROM artifacts WHERE agent_id = $1`,
			agentID).Scan(&artifactCount), "count artifacts after project deletion")
		require.Equal(t, 0, artifactCount, "artifacts created after project deletion")
		require.Len(t, blobs.putKeys, 1, "project deletion winner blob writes")
		require.Len(t, blobs.deleteKeys, 1, "project deletion winner blob writes")
		require.Equal(t, blobs.putKeys[0], blobs.deleteKeys[0], "project deletion winner blob writes")
	})
}

func TestGetArtifactBlobMissingContentFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	blobs := integrationblob.MustOpen(t, ctx)
	store := newIntegrationStore(pool, WithBlobStore(blobs))
	agentID := mustCreateAgent(t, ctx, store)

	record, err := store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
		ProjectID:   testProjectID,
		AgentID:     agentID,
		ContentType: "image/png",
		Content:     []byte("png bytes"),
	})
	require.NoError(t, err, "create artifact")
	require.NoError(t, blobs.DeleteBlob(ctx, artifactObjectKey(record.AgentID, record.ID)), "delete blob")
	var logs bytes.Buffer
	ctx = log.WithLogger(ctx, slog.New(log.NewJSONHandler(&logs, nil)))
	_, _, err = store.Artifacts().GetArtifactBlob(ctx, testProjectID, agentID, testID("missing_artifact_record"))
	require.ErrorIs(t, err, storeerr.ErrNotFound)
	require.Empty(t, logs.String())

	_, _, err = store.Artifacts().GetArtifactBlob(ctx, testProjectID, agentID, record.ID)
	require.ErrorIs(t, err, storeerr.ErrNotFound)
	var warning map[string]any
	require.NoError(t, json.Unmarshal(logs.Bytes(), &warning))
	require.Equal(t, "artifact.storage.failed", warning["event.name"])
	require.Equal(t, "missing_content", warning["artifact.storage.reason"])
	require.Equal(t, artifactObjectKey(record.AgentID, record.ID), warning["blob.key"])
}

func TestListAgentArtifactsByIDsScopesToAgent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, WithBlobStore(integrationblob.MustOpen(t, ctx)))
	agentID := mustCreateAgent(t, ctx, store)
	otherAgentID := mustCreateAgent(t, ctx, store)

	mine, err := store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
		ProjectID:   testProjectID,
		AgentID:     agentID,
		ContentType: "image/png",
		Content:     []byte("mine"),
	})
	require.NoError(t, err, "create artifact")
	other, err := store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
		ProjectID:   testProjectID,
		AgentID:     otherAgentID,
		ContentType: "image/png",
		Content:     []byte("other"),
	})
	require.NoError(t, err, "create other artifact")

	records, err := store.Artifacts().ListAgentArtifactsByIDs(ctx, testProjectID, agentID, []uuid.UUID{mine.ID, other.ID})
	require.NoError(t, err, "list artifacts")
	require.Len(t, records, 1, "expected only the agent's artifact")
	require.Equal(t, mine.ID, records[0].ID, "expected only the agent's artifact")

	_, _, err = store.Artifacts().GetArtifactBlob(ctx, testProjectID, otherAgentID, mine.ID)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "cross-agent artifact blob load error")
}
