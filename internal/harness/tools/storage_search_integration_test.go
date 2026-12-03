//go:build integration

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/blobstore"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/memorystore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationblob"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

type blockedSearchBlobStore struct{ blobstore.Store }

func (s blockedSearchBlobStore) GetBlob(ctx context.Context, _ string) ([]byte, blobstore.Metadata, error) {
	<-ctx.Done()
	return nil, blobstore.Metadata{}, ctx.Err()
}

func TestSearchArtifactLoadTimeout(t *testing.T) {
	ctx := t.Context()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "search-timeout", false,
		storage.WithBlobStore(blockedSearchBlobStore{integrationblob.MustOpen(t, ctx)}))
	artifact, err := fixture.Store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
		ProjectID: toolsTestProjectID, AgentID: fixture.Agent.ID,
		ContentType: "text/plain", Content: []byte("TARGET"),
	})
	require.NoError(t, err)
	id, err := publicid.Encode(publicid.KindArtifact, artifact.ID)
	require.NoError(t, err)
	call := asyncToolContext{Executor: Executor{Store: fixture.Store}, Turn: fixture.turn()}
	call.Call = model.ToolCall{
		Name:  toolcatalog.ToolNameStorageSearch,
		Input: json.RawMessage(`{"path":"/artifacts/` + id + `","args":["-e","TARGET"]}`),
	}
	for _, name := range []string{"search timeout", "parent deadline", "parent cancellation"} {
		t.Run(name, func(t *testing.T) {
			parent := t.Context()
			switch name {
			case "parent deadline":
				var cancel context.CancelFunc
				parent, cancel = context.WithTimeout(parent, 100*time.Millisecond)
				defer cancel()
			case "parent cancellation":
				var cancel context.CancelFunc
				parent, cancel = context.WithCancel(parent)
				cancel()
			}
			_, err := runStorageSearchAsync(parent, call)
			if name == "search timeout" {
				require.EqualError(t, err, "artifact loading timed out; retry")
				require.NotErrorIs(t, err, context.DeadlineExceeded)
				require.NotErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorIs(t, err, parent.Err())
			}
		})
	}
}

func TestSearchMemoryScopesAndLimits(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("memory search requires Linux or Windows")
	}
	temporary := t.TempDir()
	t.Setenv("TMPDIR", temporary)
	setupSandbox(t)
	ctx := t.Context()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, "memory-search", toolFixtureOptions{withMemory: true})
	scope := memorystore.Scope{
		OrgID: toolsTestOrgID, ProjectID: toolsTestProjectID, Principal: toolsTestUserPrincipal(fixture.User.ID),
	}
	engineering, err := fixture.Store.Memories().Resolve(ctx, scope.ProjectID, "engineering")
	require.NoError(t, err)
	secondary, err := fixture.Store.Memories().Create(ctx, scope, "secondary", "",
		agentconfig.MemoryStoreAccessReadWrite)
	require.NoError(t, err)
	private, err := fixture.Store.Memories().Create(ctx, scope, "private", "", agentconfig.MemoryStoreAccessReadWrite)
	require.NoError(t, err)
	source := fixture.AgentConfig.Source + "  - name: secondary\n    access: read\n"
	for i := range searchStoreBatchSize + 1 {
		name := fmt.Sprintf("batch-%02d", i)
		store, err := fixture.Store.Memories().Create(ctx, scope, name, "", agentconfig.MemoryStoreAccessReadWrite)
		require.NoError(t, err)
		_, err = fixture.Store.Memories().Write(ctx, memorystore.WriteInput{
			Scope: scope, StoreID: store.ID, Path: "n.txt", Content: []byte("TARGET\n"),
		})
		require.NoError(t, err)
		source += "  - name: " + name + "\n    access: read\n"
	}
	compiled := compileToolsAgentYAMLResolved(t, ctx, fixture.Store, fixture.User.ID, source)
	config, err := fixture.Store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID: scope.ProjectID, Source: source, SourceFormat: "yaml",
		ConfiguredModelID: parseConfiguredModelID(t, compiled), CompiledDefinition: compiled.CanonicalJSON,
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.NoError(t, err)
	agent, err := fixture.Store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
		ProjectID: scope.ProjectID, CurrentConfigID: config.ID,
	})
	require.NoError(t, err)
	write := func(storeID uuid.UUID, path, content string) {
		t.Helper()
		_, err := fixture.Store.Memories().Write(ctx, memorystore.WriteInput{
			Scope: scope, StoreID: storeID, Path: path, Content: []byte(content),
		})
		require.NoError(t, err)
	}
	write(engineering.ID, "a.md", "TARGET\nTARGET\nTARGET\n")
	write(engineering.ID, "a/note.md", "TARGET\nTARGET\nTARGET\n")
	for i := range 10 {
		write(engineering.ID, fmt.Sprintf("z%02d.md", i), "TARGET\n")
	}
	write(engineering.ID, "binary.md", "TARGET\n\x00binary")
	write(engineering.ID, "empty.md", "")
	write(secondary.ID, "notes.md", "TARGET\nTARGET\n")
	write(private.ID, "secret.md", "TARGET SECRET\n")
	call := asyncToolContext{Executor: Executor{Store: fixture.Store}, Turn: fixture.turn()}
	call.Turn.AgentID = agent.ID
	search := func(path string, args []string, limit, offset int) (searchResult, error) {
		t.Helper()
		request := map[string]any{"path": path, "args": args, "limit": limit}
		if offset > 0 {
			request["offset_line"] = offset
		}
		input, err := json.Marshal(request)
		require.NoError(t, err)
		call.Call = model.ToolCall{Name: toolcatalog.ToolNameStorageSearch, Input: input}
		result, err := runStorageSearchAsync(ctx, call)
		views, cleanupErr := os.ReadDir(temporary)
		require.NoError(t, cleanupErr, "search left temporary views")
		require.Len(t, views, 0, "search left temporary views")
		if err != nil {
			return searchResult{}, err
		}
		var parts []struct {
			Value searchResult `json:"value"`
		}
		require.NoError(t, json.Unmarshal(asyncCompletionContent(t, result), &parts))
		return parts[0].Value, nil
	}
	for _, path := range []string{"/memory/engineering/missing.md", "/memory/engineering/missing/notes.md"} {
		_, err := search(path, []string{"-e", "TARGET"}, 20, 0)
		require.ErrorIs(t, err, storeerr.ErrPathNotFound, "missing memory %s", path)
	}
	result, err := search("/memory/**/*.md", []string{"-e", "TARGET"}, 2, 0)
	if err != nil || result.MatchCount != 2 || !result.Truncated || result.IncompleteReason == "" {
		t.Fatalf("missing bounded results: %+v, %v", result, err)
	}
	result, err = search("/memory/**/*.md", []string{"-e", "TARGET"}, 100, 0)
	require.NoError(t, err, "broad search: %+v", result)
	require.False(t, result.Truncated, "broad search: %+v", result)
	paths := make(map[string]int)
	for _, match := range result.Lines {
		paths[match.Path]++
		require.NotContains(t, match.Path, "private", "searched unauthorized content: %+v", match)
	}
	wantPaths := map[string]int{
		"/memory/engineering/a/note.md": 3,
		"/memory/engineering/a.md":      3,
		"/memory/secondary/notes.md":    2,
	}
	for i := range 10 {
		wantPaths[fmt.Sprintf("/memory/engineering/z%02d.md", i)] = 1
	}
	require.True(t, maps.Equal(paths, wantPaths), "wrong search results: %v", paths)
	for _, mode := range []string{"-l", "-c"} {
		result, err := search("/memory/**/*.md", []string{mode, "-e", "TARGET"}, 100, 0)
		if err != nil || len(result.Files) != 13 || result.MatchCount != 13 {
			t.Fatalf("%s: %+v, %v", mode, result, err)
		}
	}
	for _, mode := range []string{"", "-l", "-c"} {
		args := []string{"-e", "TARGET"}
		if mode != "" {
			args = append(args, mode)
		}
		result, err := search("/memory/batch-*/*.txt", args, 100, 0)
		if err != nil || result.Truncated || result.MatchCount != searchStoreBatchSize+1 {
			t.Fatalf("cross-batch %s search: %+v, %v", mode, result, err)
		}
	}
	for _, pattern := range []string{"/memory/**/notes.md", "/memory/**/**/notes.md"} {
		result, err := search(pattern, []string{"-e", "TARGET"}, 100, 0)
		if err != nil || result.Truncated || result.MatchCount != 2 {
			t.Fatalf("recursive store selection %s: %+v, %v", pattern, result, err)
		}
	}
	_, err = search("/memory/engineering/binary*.md", []string{"-e", "["}, 100, 0)
	require.Error(t, err, "all-binary search accepted an invalid regular expression")
	// Windows reads bounded files before launching rg, so a NUL anywhere in a
	// glob-matched file excludes the entire file, including earlier matches.
	if runtime.GOOS == "windows" {
		write(engineering.ID, "binary-late.md", "TARGET\n"+strings.Repeat("a", 64*1024)+"\x00")
		result, err := search("/memory/engineering/binary*.md", []string{"-e", "TARGET"}, 100, 0)
		if err != nil || result.MatchCount != 0 || result.Truncated {
			t.Fatalf("binary glob search: %+v, %v", result, err)
		}
	}
	result, err = search("/memory/**", []string{"-e", "TARGET"}, 1, 0)
	if err != nil || result.MatchCount != 1 || !result.Truncated {
		t.Fatalf("recursive root search: %+v, %v", result, err)
	}
	var lastStorePath string
	require.NoError(t, fixture.Store.Memories().VisitSearchStores(ctx, scope.ProjectID, agent.ID,
		fmt.Sprintf("/memory/batch-%02d/n.txt", searchStoreBatchSize), func(store memorystore.SearchStore) error {
			lastStorePath = store.Root.Name()
			return nil
		}))
	require.NoError(t, os.Rename(lastStorePath, lastStorePath+"-moved"))
	require.NoError(t, os.Symlink(lastStorePath+"-moved", lastStorePath))
	result, err = search("/memory/batch-*/*.txt", []string{"-e", "TARGET"}, 1, 0)
	if err != nil || result.MatchCount != 1 || !result.Truncated {
		t.Fatalf("opened later batch after reaching the limit: %+v, %v", result, err)
	}
	_, err = search("/memory/batch-*/*.txt", []string{"-e", "TARGET"}, 100, 0)
	require.Error(t, err, "searched a store replaced by a symlink")
	for _, test := range []struct {
		pattern string
		matches int
	}{{"/memory/*ary/**", 2}, {"/memory/batch-?0/n.txt", 4}, {"/memory/*", 0}, {"/memory/batch-*", 0}} {
		result, err := search(test.pattern, []string{"-e", "TARGET"}, 100, 0)
		if err != nil || result.Truncated || result.MatchCount != test.matches {
			t.Fatalf("opened an excluded store for %s: %+v, %v", test.pattern, result, err)
		}
	}
	_, err = fixture.Pool.Exec(ctx, "UPDATE agents SET current_config_id = $1 WHERE id = $2", fixture.AgentConfig.ID,
		agent.ID)
	require.NoError(t, err)
	_, err = search("/memory/secondary/notes.md", []string{"-e", "TARGET"}, 1, 0)
	require.Error(t, err, "search bypassed revoked attachment")
	_, err = search("/memory/private/secret.md", []string{"-e", "TARGET"}, 1, 0)
	require.Error(t, err, "exact search bypassed attachment")
	var physicalPath string
	err = fixture.Store.Memories().VisitSearchStores(
		ctx, scope.ProjectID, agent.ID, "/memory/engineering/a.md",
		func(store memorystore.SearchStore) error {
			physicalPath = filepath.Join(store.Root.Name(), "a.md")
			return nil
		},
	)
	require.NoError(t, err)
	privateID, err := publicid.Encode(publicid.KindMemoryStore, private.ID)
	require.NoError(t, err)
	link := filepath.Join(filepath.Dir(physicalPath), "link.md")
	require.NoError(t, os.Symlink(filepath.Join("..", privateID, "secret.md"), link))
	_, err = search("/memory/engineering/link.md", []string{"-e", "SECRET"}, 1, 0)
	require.Error(t, err, "searched a symlink outside the store")
	longPath := strings.Repeat(strings.Repeat("&", 250)+"/", 3) + strings.Repeat("&", 250) + ".md"
	write(engineering.ID, longPath, "TARGET\nTARGET\n")
	result, err = search("/memory/engineering/"+longPath, []string{"-C", "5", "-e", "TARGET"}, 1, 0)
	if err != nil || result.MatchCount != 1 || !result.Truncated {
		t.Fatalf("long-path result: %+v, %v", result, err)
	}
	result, err = search("/memory/engineering/"+longPath, []string{"-C", "5", "-e", "TARGET"}, 100, 2)
	if err != nil || result.MatchCount != 1 || result.Lines[0].LineNumber != 2 || result.Truncated {
		t.Fatalf("long-path offset: %+v, %v", result, err)
	}
	if runtime.GOOS != "windows" {
		write(engineering.ID, "a:b.md", "TARGET\nTARGET\n")
		result, err = search("/memory/engineering/a:b.md", []string{"-c", "-e", "TARGET"}, 1, 0)
		if err != nil || len(result.Files) != 1 || result.Files[0].Path != "/memory/engineering/a:b.md" ||
			result.Files[0].Count == nil || *result.Files[0].Count != 2 {
			t.Fatalf("count path containing colon: %+v, %v", result, err)
		}
	}
	write(engineering.ID, "é.md", "TARGET\n")
	result, err = search("/memory/engineering/?.md", []string{"-l", "-e", "TARGET"}, 100, 0)
	if err != nil || len(result.Files) != 2 || !slices.ContainsFunc(result.Files, func(file searchFileResult) bool {
		return file.Path == "/memory/engineering/é.md"
	}) {
		t.Fatalf("Unicode glob: %+v, %v", result, err)
	}
	call.Turn.ProjectID = uuid.New()
	_, err = search("/memory/engineering/a.md", []string{"-e", "TARGET"}, 1, 0)
	require.Error(t, err, "cross-project search succeeded")
}
