//go:build integration

package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/blobstore"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/storage/memorystore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationblob"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestFileRetrievalWithoutMachine(t *testing.T) {
	ctx := t.Context()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "file-read", false,
		storage.WithBlobStore(integrationblob.MustOpen(t, ctx)))
	artifact, err := fixture.Store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
		ProjectID:   toolsTestProjectID,
		AgentID:     fixture.Agent.ID,
		ContentType: "text/plain",
		Content:     []byte("é😀first\nTARGET\nlast\n"),
	})
	require.NoError(t, err)
	_, err = fixture.Pool.Exec(ctx, "UPDATE artifacts SET size_bytes = NULL WHERE id = $1", artifact.ID)
	require.NoError(t, err)
	publicID, err := publicid.Encode(publicid.KindArtifact, artifact.ID)
	require.NoError(t, err)
	path := "/artifacts/" + publicID
	call := asyncToolContext{Executor: Executor{Store: fixture.Store}, Turn: fixture.turn()}
	call.Call = model.ToolCall{
		Name:  toolcatalog.ToolNameStorageRead,
		Input: json.RawMessage(`{"path":"` + path + `","offset_line":2,"limit_lines":1}`),
	}
	result, err := runStorageReadAsync(ctx, call)
	require.NoError(t, err)
	content := asyncCompletionContent(t, result)
	require.Contains(t, string(content), "TARGET", "read result = %s", content)
	require.Contains(t, string(content), artifact.Digest, "read result = %s", content)
	call.Call = model.ToolCall{
		Name:  toolcatalog.ToolNameStorageRead,
		Input: json.RawMessage(`{"path":"` + path + `","offset_char":1,"limit_chars":1}`),
	}
	result, err = runStorageReadAsync(ctx, call)
	require.NoError(t, err)
	content = asyncCompletionContent(t, result)
	require.Contains(t, string(content), "😀", "character read result = %s", content)
	t.Run("search", func(t *testing.T) {
		setupSandbox(t)
		call.Call = model.ToolCall{
			Name:  toolcatalog.ToolNameStorageSearch,
			Input: json.RawMessage(`{"path":"` + path + `","args":["-e","TARGET"]}`),
		}
		result, err := runStorageSearchAsync(ctx, call)
		require.NoError(t, err)
		content := asyncCompletionContent(t, result)
		require.Contains(t, string(content), "TARGET", "search result = %s", content)
	})
	for _, contentType := range []string{
		"application/sql", "application/x-ruby", "application/octet-stream", "image/png",
	} {
		_, err := fixture.Pool.Exec(ctx, "UPDATE artifacts SET content_type = $1 WHERE id = $2", contentType,
			artifact.ID)
		require.NoError(t, err)
		content, _, err := loadArtifactContent(ctx, call, artifact.ID)
		require.NoError(t, err, "read %s artifact", contentType)
		require.Equal(t, "é😀first\nTARGET\nlast\n", string(content), "%s artifact content = %q", contentType, content)
	}
	_, err = fixture.Pool.Exec(ctx, "UPDATE artifacts SET content_type = 'image/png' WHERE id = $1", artifact.ID)
	require.NoError(t, err)
	call.Call = model.ToolCall{
		Name:  toolcatalog.ToolNameStorageRead,
		Input: json.RawMessage(`{"path":"` + path + `"}`),
	}
	result, err = runStorageReadAsync(ctx, call)
	require.NoError(t, err)
	content = asyncCompletionContent(t, result)
	require.Contains(t, string(content), "TARGET", "text labeled image/png read result = %s", content)
	require.NotContains(t, string(content), "media_ref", "text labeled image/png read result = %s", content)
	image, err := fixture.Store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
		ProjectID:   toolsTestProjectID,
		AgentID:     fixture.Agent.ID,
		ContentType: "image/png",
		Content:     testImages(t)["image/png"],
	})
	require.NoError(t, err)
	imagePublicID, err := publicid.Encode(publicid.KindArtifact, image.ID)
	require.NoError(t, err)
	call.Call = model.ToolCall{
		Name:  toolcatalog.ToolNameStorageRead,
		Input: json.RawMessage(`{"path":"/artifacts/` + imagePublicID + `","offset_line":2}`),
	}
	result, err = runStorageReadAsync(ctx, call)
	require.NoError(t, err)
	content = asyncCompletionContent(t, result)
	require.Contains(t, string(content), `{"type":"media_ref","artifact_id":"`+image.ID.String()+`"}`,
		"image read result = %s", content)
	call.Turn.AgentID = uuid.New()
	_, _, err = loadArtifactContent(ctx, call, artifact.ID)
	require.Error(t, err, "cross-agent access accepted")
	call.Turn.AgentID = fixture.Agent.ID
	for _, test := range []struct {
		content, snippet string
		binary           bool
	}{{"TARGET\n\x00binary", "TARGET", true}, {"TARGET\xff\n", "TARGET�", false}} {
		invalidArtifact, err := fixture.Store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
			ProjectID:   toolsTestProjectID,
			AgentID:     fixture.Agent.ID,
			ContentType: "text/plain",
			Content:     []byte(test.content),
		})
		require.NoError(t, err)
		id, err := publicid.Encode(publicid.KindArtifact, invalidArtifact.ID)
		require.NoError(t, err)
		path := "/artifacts/" + id
		call.Call = model.ToolCall{
			Name:  toolcatalog.ToolNameStorageRead,
			Input: json.RawMessage(`{"path":"` + path + `"}`),
		}
		_, err = runStorageReadAsync(ctx, call)
		require.Error(t, err, "non-text read")
		require.Contains(t, err.Error(), "UTF-8 text without NUL bytes", "non-text read")
		t.Run(fmt.Sprintf("search binary=%t", test.binary), func(t *testing.T) {
			setupSandbox(t)
			call.Call = model.ToolCall{
				Name:  toolcatalog.ToolNameStorageSearch,
				Input: json.RawMessage(`{"path":"` + path + `","args":["-e","TARGET"]}`),
			}
			result, err := runStorageSearchAsync(ctx, call)
			require.NoError(t, err)
			var parts []struct {
				Value searchResult `json:"value"`
			}
			require.NoError(t, json.Unmarshal(asyncCompletionContent(t, result), &parts))
			if len(parts) != 1 || parts[0].Value.MatchCount != 1 || len(parts[0].Value.Lines) != 1 ||
				parts[0].Value.Lines[0].Path != path || parts[0].Value.Lines[0].Text != test.snippet ||
				parts[0].Value.Truncated != test.binary {
				t.Fatalf("incorrect native artifact search: %+v", parts)
			}
		})
	}
}

func TestReadMemoryWithoutMachine(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, "memory-read", toolFixtureOptions{withMemory: true})
	scope := memorystore.Scope{
		OrgID: toolsTestOrgID, ProjectID: toolsTestProjectID, Principal: toolsTestUserPrincipal(fixture.User.ID),
	}
	store, err := fixture.Store.Memories().Resolve(ctx, toolsTestProjectID, "engineering")
	require.NoError(t, err)
	call := asyncToolContext{Executor: Executor{Store: fixture.Store}, Turn: fixture.turn()}
	for index, test := range []struct {
		content []byte
		invalid bool
	}{
		{content: []byte("é😀first\nTARGET\nlast\n")},
		{content: nil},
		{content: []byte{0xff}, invalid: true},
		{content: []byte{'a', 0, 'b'}, invalid: true},
	} {
		file := fmt.Sprintf("nested/%d.txt", index)
		written, err := fixture.Store.Memories().Write(ctx, memorystore.WriteInput{
			Scope: scope, StoreID: store.ID, Path: file, Content: test.content,
		})
		require.NoError(t, err)
		for _, paging := range []string{`"offset_line":2,"limit_lines":1`, `"offset_char":1,"limit_chars":1`} {
			call.Call = model.ToolCall{
				Name:  toolcatalog.ToolNameStorageRead,
				Input: json.RawMessage(`{"path":"/memory/engineering/` + file + `",` + paging + `}`),
			}
			result, err := runStorageReadAsync(ctx, call)
			if test.invalid {
				require.Error(t, err, "non-text memory accepted")
				continue
			}
			require.NoError(t, err)
			var parts []struct {
				Value struct {
					Path      string `json:"path"`
					Content   string `json:"content"`
					Digest    string `json:"digest"`
					SizeBytes int    `json:"size_bytes"`
				} `json:"value"`
				Exclude bool `json:"exclude_from_model_context"`
			}
			require.NoError(t, json.Unmarshal(asyncCompletionContent(t, result), &parts))
			if len(parts) != 2 || parts[0].Exclude || parts[0].Value.Digest != "" || !parts[1].Exclude {
				t.Fatalf("unexpected result: %+v", parts)
			}
			value := parts[0].Value
			value.Digest = parts[1].Value.Digest
			want := ""
			if len(test.content) > 0 {
				want = "TARGET\n"
				if strings.Contains(paging, "offset_char") {
					want = "😀"
				}
			}
			if value.Path != "/memory/engineering/"+file || value.Content != want ||
				value.Digest != written.Digest || value.Digest != blobstore.ContentDigest(test.content) ||
				value.SizeBytes != len(test.content) {
				t.Fatalf("incorrect memory page: %+v", value)
			}
		}
	}
	private, err := fixture.Store.Memories().Create(ctx, scope, "private", "", agentconfig.MemoryStoreAccessReadWrite)
	require.NoError(t, err)
	_, err = fixture.Store.Memories().Write(ctx, memorystore.WriteInput{
		Scope: scope, StoreID: private.ID, Path: "secret.txt", Content: []byte("secret"),
	})
	require.NoError(t, err)
	for _, name := range []string{"private", "unknown"} {
		call.Call.Input = json.RawMessage(`{"path":"/memory/` + name + `/secret.txt"}`)
		_, err := runStorageReadAsync(ctx, call)
		require.True(t, storeerr.IsNotFound(err), "%s store read: %v", name, err)
		require.Equal(t, "memory store is unavailable: not found", err.Error(), "%s store read: %v", name, err)
		call.Call.Input = json.RawMessage(`{"path":"/memory/` + name + `/secret.txt","content":"replacement"}`)
		_, err = runStorageWriteAsync(ctx, call)
		require.True(t, storeerr.IsNotFound(err), "%s store write: %v", name, err)
		require.Equal(t, "memory store is unavailable: not found", err.Error(), "%s store write: %v", name, err)
	}
	call.Call.Input = json.RawMessage(`{"path":"/memory/engineering/missing.txt"}`)
	_, err = runStorageReadAsync(ctx, call)
	require.True(t, storeerr.IsNotFound(err), "missing file read: %v", err)
	require.Equal(t, storeerr.ErrPathNotFound.Error(), err.Error(), "missing file read: %v", err)
	call.Call.Input = json.RawMessage(`{"path":"/memory/engineering/nested"}`)
	_, err = runStorageReadAsync(ctx, call)
	require.Equal(t, "not_a_file", storeerr.FileErrorCode(err), "directory read: %v", err)
	call.Call.Input = json.RawMessage(`{"path":"/memory/engineering/nested/0.txt"}`)
	call.Turn.ProjectID = uuid.New()
	_, err = runStorageReadAsync(ctx, call)
	require.True(t, storeerr.IsNotFound(err), "cross-project store read: %v", err)
}

func TestReadMemoryImageSnapshots(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, "memory-images", toolFixtureOptions{withMemory: true},
		storage.WithBlobStore(integrationblob.MustOpen(t, ctx)))
	scope := memorystore.Scope{
		OrgID: toolsTestOrgID, ProjectID: toolsTestProjectID, Principal: toolsTestUserPrincipal(fixture.User.ID),
	}
	store, err := fixture.Store.Memories().Resolve(ctx, scope.ProjectID, "engineering")
	require.NoError(t, err)
	images := testImages(t)
	images["image/heic"], err = os.ReadFile("../../../testdata/red.heic")
	require.NoError(t, err)
	snapshots := make(map[uuid.UUID][]byte)
	var expectedDigest *string
	for _, contentType := range []string{"image/png", "image/jpeg", "image/gif", "image/webp", "image/heic"} {
		content := images[contentType]
		written, err := fixture.Store.Memories().Write(ctx, memorystore.WriteInput{
			Scope: scope, StoreID: store.ID, Path: "nested/image.png", Content: content, ExpectedDigest: expectedDigest,
		})
		require.NoError(t, err)
		expectedDigest = &written.Digest
		input, err := json.Marshal(map[string]any{
			"path": written.Path, "offset_line": 2,
		})
		require.NoError(t, err)
		call := asyncToolContext{
			Executor: Executor{Store: fixture.Store}, Turn: fixture.turn(), ToolCallID: uuid.New(),
			Call: model.ToolCall{Name: toolcatalog.ToolNameStorageRead, Input: input},
		}
		result, err := runStorageReadAsync(ctx, call)
		require.NoError(t, err)
		raw := asyncCompletionContent(t, result)
		var parts []struct {
			Type       string          `json:"type"`
			Value      json.RawMessage `json:"value"`
			ArtifactID uuid.UUID       `json:"artifact_id"`
			Exclude    bool            `json:"exclude_from_model_context"`
		}
		require.NoError(t, json.Unmarshal(raw, &parts))
		require.Len(t, parts, 3)
		require.Equal(t, "structured_data", parts[0].Type)
		require.JSONEq(t, fmt.Sprintf(`{"path":%q,"size_bytes":%d,"content_type":%q}`,
			written.Path, len(content), contentType), string(parts[0].Value))
		require.Equal(t, "media_ref", parts[1].Type)
		require.NotEqual(t, uuid.Nil, parts[1].ArtifactID)
		require.True(t, parts[2].Exclude)
		require.JSONEq(t, fmt.Sprintf(`{"digest":%q}`, written.Digest), string(parts[2].Value))
		require.NotContains(t, snapshots, parts[1].ArtifactID)
		snapshots[parts[1].ArtifactID] = content
		artifact, err := fixture.Store.Artifacts().GetArtifact(ctx, scope.ProjectID, fixture.Agent.ID, parts[1].ArtifactID)
		require.NoError(t, err)
		require.Equal(t, "image.png", artifact.Filename)
		require.Equal(t, contentType, artifact.ContentType)
		call.ToolCallID = uuid.New()
		repeated, err := runStorageReadAsync(ctx, call)
		require.NoError(t, err)
		require.JSONEq(t, string(raw), string(asyncCompletionContent(t, repeated)))
	}
	require.NoError(t, fixture.Store.Memories().DeleteFile(ctx, scope, store.ID, "nested/image.png", *expectedDigest))
	for id, want := range snapshots {
		content, artifact, err := fixture.Store.Artifacts().GetArtifactBlob(ctx, scope.ProjectID, fixture.Agent.ID, id)
		require.NoError(t, err)
		require.Equal(t, want, content)
		require.Equal(t, blobstore.ContentDigest(want), artifact.Digest)
	}
	var count int
	require.NoError(t, fixture.Pool.QueryRow(ctx,
		"SELECT count(*) FROM artifacts WHERE agent_id = $1", fixture.Agent.ID).Scan(&count))
	require.Equal(t, len(images), count)
}

func TestReadMemoryImagesCheckAccessBeforeSnapshot(t *testing.T) {
	ctx := t.Context()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, "memory-image-access", toolFixtureOptions{withMemory: true},
		storage.WithBlobStore(integrationblob.MustOpen(t, ctx)))
	scope := memorystore.Scope{
		OrgID: toolsTestOrgID, ProjectID: toolsTestProjectID, Principal: toolsTestUserPrincipal(fixture.User.ID),
	}
	store, err := fixture.Store.Memories().Resolve(ctx, scope.ProjectID, "engineering")
	require.NoError(t, err)
	private, err := fixture.Store.Memories().Create(ctx, scope, "private", "", agentconfig.MemoryStoreAccessReadWrite)
	require.NoError(t, err)
	content := testImages(t)["image/png"]
	for _, storeID := range []uuid.UUID{store.ID, private.ID} {
		_, err := fixture.Store.Memories().Write(ctx, memorystore.WriteInput{
			Scope: scope, StoreID: storeID, Path: "image.png", Content: content,
		})
		require.NoError(t, err)
	}
	for _, test := range []struct {
		name, input string
		want        error
	}{
		{"unattached store", `{"path":"/memory/private/image.png"}`, storeerr.ErrNotFound},
		{"missing store", `{"path":"/memory/missing/image.png"}`, storeerr.ErrNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := runStorageReadAsync(ctx, asyncToolContext{
				Executor: Executor{Store: fixture.Store}, Turn: fixture.turn(), ToolCallID: uuid.New(),
				Call: model.ToolCall{Name: toolcatalog.ToolNameStorageRead, Input: json.RawMessage(test.input)},
			})
			require.ErrorIs(t, err, test.want)
			require.Nil(t, result)
		})
	}
	var count int
	require.NoError(t, fixture.Pool.QueryRow(ctx,
		"SELECT count(*) FROM artifacts WHERE agent_id = $1", fixture.Agent.ID).Scan(&count))
	require.Zero(t, count)
}
