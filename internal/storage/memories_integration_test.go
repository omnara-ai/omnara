//go:build integration

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/testutil/testfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/memorystore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationblob"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/observability/metrics"
)

func TestMemoryConcurrentWritesAndReplay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store, _ := newMemoryIntegrationStore(t, ctx, pool)
	admin := createSecretTestUser(t, ctx, store, "Memory Admin", "admin")
	scope := memorystore.Scope{
		OrgID:     testOrgID,
		ProjectID: testProjectID,
		Principal: identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: admin.ID},
	}
	resource, err := store.Memories().Create(ctx, scope, "engineering", "", agentconfig.MemoryStoreAccessReadWrite)
	require.NoError(t, err)
	input := memorystore.WriteInput{
		Scope:   scope,
		StoreID: resource.ID,
		Path:    "deployment/checklist.md",
		Content: []byte("initial"),
	}
	first, err := store.Memories().Write(ctx, input)
	require.NoError(t, err)
	require.Equal(t, "/memory/engineering/deployment/checklist.md", first.Path, "write path")
	var wg sync.WaitGroup
	results := make(chan memorystore.WriteResult, 2)
	failures := make(chan error, 2)
	start := make(chan struct{})
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			update := input
			update.ExpectedDigest = &first.Digest
			update.Content = []byte(fmt.Sprint("edit ", i))
			r, e := store.Memories().Write(ctx, update)
			if e != nil {
				failures <- e
			} else {
				results <- r
			}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(failures)
	require.Len(t, results, 1, "successes")
	require.Len(t, failures, 1, "successes")
	for e := range failures {
		require.ErrorIs(t, e, storeerr.ErrConflict)
	}
	latest := <-results
	if _, err = store.Memories().Write(ctx, input); !errors.Is(err, storeerr.ErrConflict) {
		t.Fatalf("stale retry: %v", err)
	}
	current, body, err := store.Memories().Read(ctx, scope, resource.ID, input.Path)
	require.NoError(t, err, "stale retry changed file")
	require.Equal(t, latest.Digest, current, "stale retry changed file")
	input.Content = body
	replay, err := store.Memories().Write(ctx, input)
	if err != nil || replay != latest {
		t.Fatalf("identical retry: %+v %v", replay, err)
	}
	input.Content = []byte("different")
	if _, err = store.Memories().Write(ctx, input); !errors.Is(err, storeerr.ErrConflict) {
		t.Fatalf("unconditional replacement: %v", err)
	}
	input.Path = "deployment"
	if _, err = store.Memories().Write(ctx, input); !errors.Is(err, storeerr.ErrConflict) {
		t.Fatalf("directory collision: %v", err)
	}
	input.Path = "empty.md"
	input.Content = []byte{}
	_, err = store.Memories().Write(ctx, input)
	require.NoError(t, err)
	_, empty, err := store.Memories().Read(ctx, scope, resource.ID, input.Path)
	require.NoError(t, err, "empty file")
	require.Len(t, empty, 0, "empty file")
	agentAccess := agentconfig.MemoryStoreAccessRead
	if _, err = store.Memories().Update(ctx, scope, resource.ID, nil, &agentAccess); err != nil {
		t.Fatal(err)
	}
	input.Path = "managed.md"
	if _, err = store.Memories().Write(ctx, input); err != nil {
		t.Fatalf("manager write to read-only store: %v", err)
	}
	if _, _, err = store.Memories().Read(ctx, scope, resource.ID, "empty.md"); err != nil {
		t.Fatal(err)
	}
	foreign := scope
	foreign.ProjectID = uuid.Must(uuid.NewV7())
	if _, _, err = store.Memories().Read(ctx, foreign, resource.ID, "empty.md"); err == nil {
		t.Fatal("cross-project read succeeded")
	}
}

func TestMemoryAgentAttachmentsAndListing(t *testing.T) {
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store, files := newMemoryIntegrationStore(t, ctx, pool)
	admin := createSecretTestUser(t, ctx, store, "Memory Listing Admin", "admin")
	scope := memorystore.Scope{OrgID: testOrgID, ProjectID: testProjectID, Principal: userPrincipal(admin.ID)}
	resource, err := store.Memories().Create(ctx, scope, "engineering", "Shared notes",
		agentconfig.MemoryStoreAccessReadWrite)
	require.NoError(t, err)
	source := testAgentConfigYAML() + "\nmemory_stores:\n  - name: engineering\n    access: read\n"
	configuredModel := ensureTestConfiguredModelForSource(t, ctx, store, source)
	compiled, err := agentconfig.Compile(agentconfig.SourceFormatYAML, []byte(source), agentconfig.CompileOptions{
		ResolveModelSelection: func(string, string) (agentconfig.ResolvedModelSelection, error) {
			return resolvedTestModelSelection(configuredModel), nil
		},
		ResolveMemoryStoreName: func(string) (uuid.UUID, error) { return resource.ID, nil },
	})
	require.NoError(t, err)
	config, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               testProjectID,
		Source:                  source,
		SourceFormat:            "yaml",
		ConfiguredModelID:       configuredModel.ID,
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.NoError(t, err)
	agent, err := store.Execution().CreateAgentFixture(ctx,
		executionstore.AgentFixtureInput{ProjectID: testProjectID, CurrentConfigID: config.ID})
	require.NoError(t, err)
	agentScope := memorystore.Scope{OrgID: testOrgID, ProjectID: testProjectID, AgentID: agent.ID}
	require.ErrorIs(t, store.Memories().VisitSearchStores(ctx, testProjectID, agent.ID,
		"/memory/engineering/missing.md",
		func(memorystore.SearchStore) error { return nil }), storeerr.ErrPathNotFound, "empty store search error")
	for _, path := range []string{"a.md", "deployment/b.md", "deployment/c.md"} {
		if _, err = store.Memories().Write(ctx, memorystore.WriteInput{
			Scope:   scope,
			StoreID: resource.ID,
			Path:    path,
			Content: []byte(path),
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, pattern := range []string{"/artifacts", "/memory"} {
		root, listErr := store.ListFiles(ctx, testProjectID, agent.ID, pattern, 0, 1)
		if listErr != nil || root.HasMore || len(root.Entries) != 1 || root.Entries[0].Path != pattern {
			t.Fatalf("root listing %s: %+v %v", pattern, root, listErr)
		}
		root, listErr = store.ListFiles(ctx, testProjectID, agent.ID, pattern, 1, 1)
		if listErr != nil || root.HasMore || len(root.Entries) != 0 {
			t.Fatalf("root listing %s at offset 1: %+v %v", pattern, root, listErr)
		}
	}
	result, err := store.ListFiles(ctx, testProjectID, agent.ID, "/memory/**", 0, 100)
	require.NoError(t, err, "memory listing: %+v", result)
	require.False(t, result.HasMore, "memory listing: %+v", result)
	var paths []string
	for _, entry := range result.Entries {
		paths = append(paths, entry.Path)
	}
	wantPaths := []string{
		"/memory/engineering", "/memory/engineering/a.md",
		"/memory/engineering/deployment", "/memory/engineering/deployment/b.md", "/memory/engineering/deployment/c.md",
	}
	slices.Sort(paths)
	slices.Sort(wantPaths)
	require.True(t, slices.Equal(paths, wantPaths), "memory listing paths = %v, want %v", paths, wantPaths)
	stores, err := store.ListFiles(ctx, testProjectID, agent.ID, "/memory/*", 0, 1)
	if err != nil || len(stores.Entries) != 1 || stores.Entries[0].Access != "read" {
		t.Fatalf("store listing: %+v %v", stores, err)
	}
	first, err := store.ListFiles(ctx, testProjectID, agent.ID, "/memory/engineering/**/*.md", 0, 2)
	if err != nil || !first.HasMore || len(first.Entries) != 2 {
		t.Fatalf("first page: %+v %v", first, err)
	}
	last, err := store.ListFiles(ctx, testProjectID, agent.ID, "/memory/engineering/**/*.md", 2, 2)
	if err != nil || last.HasMore || len(last.Entries) != 1 {
		t.Fatalf("last page: %+v %v", last, err)
	}
	exact, err := store.ListFiles(ctx, testProjectID, agent.ID, "/memory/engineering/**/*.md", 1, 2)
	if err != nil || exact.HasMore || len(exact.Entries) != 2 ||
		exact.Entries[0].Path != first.Entries[1].Path || exact.Entries[1].Path != last.Entries[0].Path {
		t.Fatalf("exact final page: %+v %v", exact, err)
	}
	for _, offset := range []int{-1, toolcatalog.StorageListMaxOffset + 1} {
		_, err := store.ListFiles(ctx, testProjectID, agent.ID, "/memory/**", offset, 1)
		require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "offset %d", offset)
	}
	if _, _, err = store.Memories().Read(ctx, agentScope, resource.ID, "a.md"); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		path string
		want error
	}{
		{path: "deployment", want: storeerr.ErrInvalidRequest},
		{path: "a.md/child", want: storeerr.ErrInvalidRequest},
		{path: "missing.md", want: storeerr.ErrNotFound},
	} {
		if _, _, err := store.Memories().Read(ctx, agentScope, resource.ID, test.path); !errors.Is(err, test.want) {
			t.Fatalf("read %s: got %v, want %v", test.path, err, test.want)
		}
		err := store.Memories().VisitSearchStores(ctx, testProjectID, agent.ID, "/memory/engineering/"+test.path,
			func(memorystore.SearchStore) error {
				t.Fatal("invalid search path reached visitor")
				return nil
			})
		require.ErrorIs(t, err, test.want, "search %s: got %v, want %v", test.path, err, test.want)
	}
	if _, err = store.Memories().Write(ctx, memorystore.WriteInput{
		Scope:   agentScope,
		StoreID: resource.ID,
		Path:    "denied.md",
		Content: []byte("no"),
	}); !errors.Is(err, storeerr.ErrConflict) || !strings.Contains(err.Error(), "attachment is read-only") {
		t.Fatalf("read-only attachment wrote: %v", err)
	}
	t.Run("many small directories", func(t *testing.T) {
		root, err := files.OpenStore(memoryFilesystemRef(t, scope, resource))
		require.NoError(t, err)
		defer func() { _ = root.Close() }()
		for i := range 101 {
			directory := fmt.Sprintf("many/%03d", i)
			require.NoError(t, root.MkdirAll(directory, 0700))
			for j := range 100 {
				require.NoError(t, root.WriteFile(fmt.Sprintf("%s/%03d.md", directory, j), nil, 0600))
			}
		}
		paged, err := collectFileListing(ctx, store, agent.ID, "/memory/engineering/many/**/*.md", 100)
		require.NoError(t, err, "listed")
		require.Len(t, paged, 10100, "listed")
		require.NoError(t, root.RemoveAll("many"))
	})
	t.Run("directory larger than the traversal budget", func(t *testing.T) {
		root, err := files.OpenStore(memoryFilesystemRef(t, scope, resource))
		require.NoError(t, err)
		defer func() { _ = root.Close() }()
		require.NoError(t, root.Mkdir("large", 0700))
		for i := range 10001 {
			require.NoError(t, root.WriteFile(fmt.Sprintf("large/%05d.md", i), nil, 0600))
		}
		page, err := store.ListFiles(ctx, testProjectID, agent.ID, "/memory/engineering/large/*", 0, 100)
		if err != nil || len(page.Entries) != 100 || !page.HasMore {
			t.Fatalf("large directory page: %d entries, more=%t: %v", len(page.Entries), page.HasMore, err)
		}
		last, err := store.ListFiles(ctx, testProjectID, agent.ID, "/memory/engineering/large/*", 10000, 100)
		if err != nil || last.HasMore || len(last.Entries) != 1 ||
			last.Entries[0].Path != "/memory/engineering/large/10000.md" {
			t.Fatalf("large directory last page: %+v: %v", last, err)
		}
		require.NoError(t, root.RemoveAll("large"))
	})
	t.Run("resource budget", func(t *testing.T) {
		root, err := files.OpenStore(memoryFilesystemRef(t, scope, resource))
		require.NoError(t, err)
		defer func() { _ = root.Close() }()
		require.NoError(t, root.Mkdir("wide", 0700))
		for i := range 10001 {
			require.NoError(t, root.Mkdir(fmt.Sprintf("wide/%05d", i), 0700))
		}
		pattern := "/memory/engineering/**/*.md"
		partial, err := store.ListFiles(ctx, testProjectID, agent.ID, pattern, 0, 100)
		if err != nil || len(partial.Entries) != 3 || !partial.HasMore {
			t.Fatalf("discarded partial page: %+v, %v", partial, err)
		}
		stalled, err := store.ListFiles(ctx, testProjectID, agent.ID, pattern, len(partial.Entries), 100)
		if !errors.Is(err, memorystore.ErrFileTraversalLimit) || stalled.HasMore || len(stalled.Entries) != 0 {
			t.Fatalf("resource limit reported completion or an empty page with more: %+v, %v", stalled, err)
		}
	})
	if err = store.Memories().Delete(ctx, scope, resource.ID); err != nil {
		t.Fatalf("delete active attachment: %v", err)
	}
	if _, err = store.Memories().Resolve(ctx, testProjectID, "missing"); !errors.Is(err, storeerr.ErrNotFound) {
		t.Fatalf("missing store resolution: %v", err)
	}
}

func TestMemoryStoreQuota(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store, _ := newMemoryIntegrationStore(t, ctx, pool)
	admin := createSecretTestUser(t, ctx, store, "Memory Quota Admin", "admin")
	scope := memorystore.Scope{
		OrgID: testOrgID, ProjectID: testProjectID,
		Principal: identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: admin.ID},
	}
	setOrgResourceLimitOverrides(t, ctx, pool, map[string]int64{
		"max_active_memory_stores_per_project": 1,
	})
	_, err := store.Memories().Create(ctx, scope, "team", "", agentconfig.MemoryStoreAccessReadWrite)
	require.NoError(t, err)
	if _, err = store.Memories().Create(ctx, scope, "extra", "",
		agentconfig.MemoryStoreAccessReadWrite); !errors.Is(err, storeerr.ErrConflict) {
		t.Fatalf("store quota: %v", err)
	}
}

func TestMemoryConfigAllowsReadWriteAttachmentToReadOnlyStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store, _ := newMemoryIntegrationStore(t, ctx, pool)
	admin := createSecretTestUser(t, ctx, store, "Memory Access Admin", "admin")
	scope := memorystore.Scope{OrgID: testOrgID, ProjectID: testProjectID, Principal: userPrincipal(admin.ID)}
	resource, err := store.Memories().Create(ctx, scope, "engineering", "", agentconfig.MemoryStoreAccessRead)
	require.NoError(t, err)
	for _, access := range []agentconfig.MemoryStoreAccess{"", "write"} {
		_, err := store.Memories().Create(ctx, scope, "invalid", "", access)
		require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "create with invalid access %q: %v", access, err)
		_, err = store.Memories().Update(ctx, scope, resource.ID, nil, &access)
		require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "update with invalid access %q: %v", access, err)
	}
	configuredModel := ensureTestConfiguredModelForSource(t, ctx, store, testAgentConfigYAML())
	createConfig := func(access string) (executionstore.AgentConfigRecord, error) {
		source := testAgentConfigYAML() + "\nmemory_stores:\n  - name: engineering\n    access: " + access + "\n"
		compiled, err := agentconfig.Compile(agentconfig.SourceFormatYAML, []byte(source), agentconfig.CompileOptions{
			ResolveModelSelection: func(string, string) (agentconfig.ResolvedModelSelection, error) {
				return resolvedTestModelSelection(configuredModel), nil
			},
			ResolveMemoryStoreName: func(string) (uuid.UUID, error) { return resource.ID, nil },
		})
		if err != nil {
			return executionstore.AgentConfigRecord{}, err
		}
		return store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
			ProjectID: testProjectID,
			Source:    source, SourceFormat: "yaml", ConfiguredModelID: configuredModel.ID,
			CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
			EffectiveDefinitionHash: compiled.Hash,
		})
	}
	_, err = createConfig("read_write")
	require.NoError(t, err, "read-write attachment to read-only store")
	_, err = createConfig("read")
	require.NoError(t, err, "read-only attachment")
	agentAccess := agentconfig.MemoryStoreAccessReadWrite
	_, err = store.Memories().Update(ctx, scope, resource.ID, nil, &agentAccess)
	require.NoError(t, err)
	config, err := createConfig("read_write")
	require.NoError(t, err, "read-write attachment to writable store")
	_, err = store.Memories().Write(ctx, memorystore.WriteInput{
		Scope: scope, StoreID: resource.ID, Path: "reference.md", Content: []byte("reference"),
	})
	require.NoError(t, err)
	agentAccess = agentconfig.MemoryStoreAccessRead
	_, err = store.Memories().Update(ctx, scope, resource.ID, nil, &agentAccess)
	require.NoError(t, err)
	agent, err := store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
		ProjectID: testProjectID, CurrentConfigID: config.ID,
	})
	require.NoError(t, err, "existing config became invalid")
	agentScope := memorystore.Scope{OrgID: testOrgID, ProjectID: testProjectID, AgentID: agent.ID}
	_, _, err = store.Memories().Read(ctx, agentScope, resource.ID, "reference.md")
	require.NoError(t, err, "existing config cannot read")
	_, err = store.Memories().Write(ctx, memorystore.WriteInput{
		Scope: agentScope, StoreID: resource.ID, Path: "blocked.md", Content: []byte("blocked"),
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "existing config bypassed read-only store")
	listed, err := store.ListFiles(ctx, testProjectID, agent.ID, "/memory/*", 0, 10)
	if err != nil || len(listed.Entries) != 1 || listed.Entries[0].Access != "read" {
		t.Fatalf("read-only store effective access: %+v %v", listed, err)
	}
	var base agentconfig.Compiled
	require.NoError(t, json.Unmarshal(config.CompiledDefinition, &base))
	override := agentconfig.SubagentCompiled{Type: agentconfig.SubagentTypeSelf, InstructionAppend: "Extra instruction"}
	depth := agentconfig.SubagentDepth{Depth: 1}
	child := agentconfig.SubagentCompiledFrom(base, override, depth)
	encoded, err := agentconfig.EncodeCompiled(child)
	require.NoError(t, err)
	derived := executionstore.CreateAgentConfigInput{
		ProjectID:          testProjectID,
		ConfiguredModelID:  configuredModel.ID,
		CompiledDefinition: json.RawMessage(encoded.CanonicalJSON), EffectiveDefinitionHash: encoded.Hash,
	}
	_, err = store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: derived, AgentID: agent.ID, ExpectedCurrentConfigID: config.ID,
		ActorType: identitystore.PrincipalTypeUser, ActorID: admin.ID,
	})
	require.NoError(t, err, "read-only store blocked instruction change")
	_, err = store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: testProjectID, DerivedConfig: &derived, LaunchedBy: userPrincipal(admin.ID),
	})
	require.NoError(t, err, "read-only store blocked inherited attachment")
}

func TestMemoryListingRecordsDuration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	set := metrics.New()
	store := newIntegrationStore(pool, WithMemoryRecorder(metrics.NewMemoryRecorder(set)))
	const pattern = "/memory/*"
	matcher, err := CompileFilePattern(pattern)
	require.NoError(t, err)
	_, err = store.Memories().ListFiles(ctx, testProjectID, nil, pattern, matcher, 0, 50)
	require.NoError(t, err)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = store.Memories().ListFiles(canceled, testProjectID, nil, pattern, matcher, 0, 50)
	require.ErrorIs(t, err, context.Canceled, "canceled listing error")
	response := httptest.NewRecorder()
	set.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, metrics.ScrapePath, nil))
	require.Equal(t, http.StatusOK, response.Code, "scrape status")
	require.Contains(t, response.Body.String(), "omnara_memory_listing_duration_seconds_count 2\n",
		"expected both listings to be recorded")
}

func TestStorageListScopedFilesystem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store, files := newMemoryIntegrationStore(t, ctx, pool)
	listStore := store
	admin := createSecretTestUser(t, ctx, store, "File Listing Admin", "admin")
	scope := memorystore.Scope{OrgID: testOrgID, ProjectID: testProjectID, Principal: userPrincipal(admin.ID)}
	stores := make(map[string]memorystore.Record)
	source := testAgentConfigYAML() + "\nmemory_stores:\n"
	for _, name := range []string{"z", "a-b", "a", "unattached"} {
		record, err := store.Memories().Create(ctx, scope, name, "Notes for "+name,
			agentconfig.MemoryStoreAccessReadWrite)
		require.NoError(t, err)
		stores[name] = record
		if name != "unattached" {
			source += "  - name: " + name + "\n    access: read\n"
		}
	}
	configuredModel := ensureTestConfiguredModelForSource(t, ctx, store, source)
	compiled, err := agentconfig.Compile(agentconfig.SourceFormatYAML, []byte(source), agentconfig.CompileOptions{
		ResolveModelSelection: func(string, string) (agentconfig.ResolvedModelSelection, error) {
			return resolvedTestModelSelection(configuredModel), nil
		},
		ResolveMemoryStoreName: func(name string) (uuid.UUID, error) {
			return stores[name].ID, nil
		},
	})
	require.NoError(t, err)
	config, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID: testProjectID,
		Source:    source, SourceFormat: "yaml", ConfiguredModelID: configuredModel.ID,
		CompiledDefinition: json.RawMessage(compiled.CanonicalJSON), EffectiveDefinitionHash: compiled.Hash,
	})
	require.NoError(t, err)
	agent, err := store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
		ProjectID: testProjectID, CurrentConfigID: config.ID,
	})
	require.NoError(t, err)
	fixtures := map[string][]string{
		"a": {"root.md", "dir/deep/note.md", "dir/a.txt", "a-b.txt", "a/z.md", "a b.txt", "a.b.txt", "a0.txt",
			"weird[1]%_文.md", "folder.md/child.txt", "prefix/\U0001f600.md"},
		"a-b": {"next.md"}, "z": {"last.md", "last.txt"}, "unattached": {"hidden.md"},
	}
	all := []listing.FileEntry{
		{Path: "/artifacts", Type: listing.FileTypeDirectory},
		{Path: "/memory", Type: listing.FileTypeDirectory},
	}
	for _, name := range []string{"a", "a-b", "z", "unattached"} {
		for _, path := range fixtures[name] {
			_, err := store.Memories().Write(ctx, memorystore.WriteInput{
				Scope: scope, StoreID: stores[name].ID, Path: path, Content: []byte("test"),
			})
			require.NoError(t, err)
		}
		if name == "unattached" {
			continue
		}
		if name == "a" {
			root, err := files.OpenStore(memoryFilesystemRef(t, scope, stores[name]))
			require.NoError(t, err)
			err = root.Mkdir("empty", 0700)
			_ = root.Close()
			require.NoError(t, err)
		}
		root := "/memory/" + name
		all = append(all, listing.FileEntry{Path: root, Type: listing.FileTypeDirectory})
		children := make(map[string]listing.FileType)
		if name == "a" {
			children["empty"] = listing.FileTypeDirectory
		}
		for _, path := range fixtures[name] {
			children[path] = listing.FileTypeFile
			parts := strings.Split(path, "/")
			for n := 1; n < len(parts); n++ {
				children[strings.Join(parts[:n], "/")] = listing.FileTypeDirectory
			}
		}
		var paths []string
		for path := range children {
			paths = append(paths, path)
		}
		slices.Sort(paths)
		for _, path := range paths {
			all = append(all, listing.FileEntry{Path: root + "/" + path, Type: children[path]})
		}
	}
	lock, err := files.Lock(ctx, memoryFilesystemRef(t, scope, stores["a"]))
	require.NoError(t, err)
	listCtx, cancel := context.WithTimeout(ctx, time.Second)
	result, listErr := listStore.ListFiles(listCtx, testProjectID, agent.ID, "/memory/a/root.md", 0, 1)
	cancel()
	_ = lock.Close()
	require.NoError(t, listErr, "listing waited for writer lock: %+v", result)
	require.Len(t, result.Entries, 1, "listing waited for writer lock: %+v", result)
	for _, test := range []struct {
		pattern, want string
		offset        int
		hasMore       bool
	}{
		{"/memory/?", "/memory/a", 0, true},
		{"/memory/?", "/memory/z", 1, false},
		{"/memory/*z", "/memory/z", 0, false},
		{"/memory/*/last.md", "/memory/z/last.md", 0, false},
	} {
		result, err := listStore.ListFiles(ctx, testProjectID, agent.ID, test.pattern, test.offset, 1)
		if err != nil || len(result.Entries) != 1 ||
			result.Entries[0].Path != test.want || result.HasMore != test.hasMore {
			t.Fatalf("limited listing %s: %+v %v", test.pattern, result, err)
		}
	}
	rowLimit := int32(1)
	rows, err := dbsqlc.New(pool).ListAttachedMemoryStores(ctx, dbsqlc.ListAttachedMemoryStoresParams{
		ProjectID: testProjectID, StoreIds: []uuid.UUID{stores["a"].ID, stores["a-b"].ID, stores["z"].ID},
		StorePrefix: "a", RowLimit: &rowLimit,
	})
	if err != nil || len(rows) != 1 || rows[0].Name != "a" {
		t.Fatalf("store query limit: %+v %v", rows, err)
	}
	otherProjectID := testID("memory_listing_other_project")
	_, err = pool.Exec(ctx, `
INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at)
VALUES ($1, $2, 'Other Project', 'memory-listing-other-project', statement_timestamp(), statement_timestamp())
`, otherProjectID, testOrgID)
	require.NoError(t, err)
	otherScope := scope
	otherScope.ProjectID = otherProjectID
	foreign, err := store.Memories().Create(ctx, otherScope, "a", "Other project's notes",
		agentconfig.MemoryStoreAccessReadWrite)
	require.NoError(t, err)
	_, err = store.Memories().Write(ctx, memorystore.WriteInput{
		Scope: otherScope, StoreID: foreign.ID, Path: "cross-project.md",
	})
	require.NoError(t, err)
	agentScope := memorystore.Scope{OrgID: testOrgID, ProjectID: testProjectID, AgentID: agent.ID}
	for _, record := range []memorystore.Record{stores["unattached"], foreign} {
		path := "hidden.md"
		if record.ID == foreign.ID {
			path = "cross-project.md"
		}
		_, _, err := store.Memories().Read(ctx, agentScope, record.ID, path)
		require.ErrorIs(t, err, storeerr.ErrNotFound, "unauthorized store read")
		_, err = store.Memories().Write(ctx, memorystore.WriteInput{
			Scope: agentScope, StoreID: record.ID, Path: "blocked.md", Content: []byte("blocked"),
		})
		require.ErrorIs(t, err, storeerr.ErrNotFound, "unauthorized store write")
	}
	_, err = listStore.ListFiles(ctx, otherProjectID, agent.ID, "/memory/**", 0, 100)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "cross-project agent listing")
	for _, test := range []struct {
		pattern string
		paths   []string
	}{
		{"/memory/*/*.md", []string{
			"/memory/a/folder.md", "/memory/a/root.md", "/memory/a/weird[1]%_文.md",
			"/memory/a-b/next.md", "/memory/z/last.md",
		}},
		{"/memory/*/**/*.txt", []string{
			"/memory/a/a b.txt", "/memory/a/a-b.txt", "/memory/a/a.b.txt", "/memory/a/a0.txt",
			"/memory/a/dir/a.txt", "/memory/a/folder.md/child.txt", "/memory/z/last.txt",
		}},
	} {
		result, err := listStore.ListFiles(ctx, testProjectID, agent.ID, test.pattern, 0, 100)
		require.NoError(t, err, "multi-store listing %s: %+v", test.pattern, result)
		require.False(t, result.HasMore, "multi-store listing %s: %+v", test.pattern, result)
		var paths []string
		for _, entry := range result.Entries {
			paths = append(paths, entry.Path)
		}
		slices.Sort(paths)
		slices.Sort(test.paths)
		require.True(t, slices.Equal(paths, test.paths), "multi-store listing %s: got %v, want %v", test.pattern, paths,
			test.paths)
	}
	for _, pattern := range []string{
		"/memory", "/memory/*", "/memory/a", "/memory/a/*", "/memory/a/**", "/memory/a/**/*.md",
		"/memory/a/dir", "/memory/a/dir/*", "/memory/a/dir/**", "/memory/a/dir/deep/note.md",
		"/memory/a/dir/missing", "/memory/a/dir*/*.md", "/memory/a*/*", "/memory/a*/**",
		"/memory/**/a/**/*.md", "/memory/**/**/*.md", "/memory/**/*/*.md", "/memory/?", "/memory/文*",
		"/memory/a/weird[1]%_?.md", "/memory/a/prefix/\U0001f600*", "/memory/**/note.md", "/memory/**",
		"/memory/missing/**", "/memory/unattached", "/memory/unattached/**", "/memory/unattached/hidden.md",
		"/memory/a/**/*.pdf", "/memory/*/**/*.md", "/memory/*/cross-project.md",
		"/memory/a/shared/*", "/memory/a/shared/**", "/memory/a/shared/one/t*/**", "/memory/a/shared/**/*.md",
	} {
		t.Run(pattern, func(t *testing.T) {
			t.Parallel()
			matcher, compileErr := CompileFilePattern(pattern)
			require.NoError(t, compileErr)
			var want []listing.FileEntry
			for _, entry := range all {
				if matcher.MatchString(entry.Path) {
					want = append(want, entry)
				}
			}
			result, listErr := listStore.ListFiles(ctx, testProjectID, agent.ID, pattern, 0, 100)
			require.False(t, result.HasMore, "unexpected continuation")
			for _, limit := range []int{1, 2, 5} {
				paged, err := collectFileListing(ctx, listStore, agent.ID, pattern, limit)
				require.NoError(t, err, "pagination with limit %d: got %+v, want %+v", limit, paged, result.Entries)
				require.True(t, slices.EqualFunc(paged, result.Entries, func(a, b listing.FileEntry) bool {
					return a.Path == b.Path && a.Type == b.Type
				}), "pagination with limit %d: got %+v, want %+v", limit, paged, result.Entries)
			}
			got := result.Entries
			slices.SortFunc(got, func(a, b listing.FileEntry) int { return strings.Compare(a.Path, b.Path) })
			slices.SortFunc(want, func(a, b listing.FileEntry) int { return strings.Compare(a.Path, b.Path) })
			require.NoError(t, listErr)
			require.Equal(t, len(want), len(got), "got")
			for i, entry := range got {
				if entry.Path != want[i].Path || entry.Type != want[i].Type {
					t.Fatalf("entry %d: got %+v, want %+v", i, entry, want[i])
				}
				if entry.Type == listing.FileTypeFile && (entry.Digest != "" || entry.SizeBytes == nil) {
					t.Fatalf("missing file metadata: %+v", entry)
				}
			}
		})
	}
}

func TestStorageListArtifactNamesAndPagination(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)
	otherAgentID := mustCreateAgent(t, ctx, store)
	filenames := []string{
		"report.pdf", "report.pdf", "report.pdf", "", "folder/name.pdf", "folder\\name.pdf",
		"line\nbreak.pdf", "note.TXT", "résumé文.md",
	}
	var artifactPaths []string
	for i, filename := range filenames {
		id := uuid.MustParse(fmt.Sprintf("%02x000000-0000-7000-8000-000000000001",
			[]byte{0, 1, 208, 224, 240, 241, 242, 243, 244}[i]))
		publicID, err := publicid.Encode(publicid.KindArtifact, id)
		require.NoError(t, err)
		artifactPaths = append(artifactPaths, "/artifacts/"+publicID)
		_, err = pool.Exec(ctx, `INSERT INTO artifacts(id,agent_id,content_type,filename,digest,size_bytes,created_at)
VALUES($1,$2,'application/octet-stream',nullif($3,''),'test-digest',4,statement_timestamp())`, id, agentID, filename)
		require.NoError(t, err)
	}
	_, err := pool.Exec(ctx, `INSERT INTO artifacts(agent_id,content_type,filename,created_at)
VALUES($1,'application/pdf','report.pdf',statement_timestamp())`, otherAgentID)
	require.NoError(t, err)
	for _, test := range []struct {
		pattern string
		matches []int
	}{
		{"/artifacts/*", []int{8, 7, 6, 5, 4, 3, 2, 1, 0}},
		{"/artifacts/*.pdf", []int{6, 5, 4, 2, 1, 0}},
		{"/artifacts/report.pdf", []int{2, 1, 0}},
		{"/artifacts/name.pdf", []int{5, 4}},
		{"/artifacts/*.txt", nil},
		{"/artifacts/*.TXT", []int{7}},
		{"/artifacts/résumé?.md", []int{8}},
		{"/artifacts/missing*", nil},
		{"/artifacts/**", []int{8, 7, 6, 5, 4, 3, 2, 1, 0}},
		{artifactPaths[2], []int{2}},
	} {
		t.Run(test.pattern, func(t *testing.T) {
			t.Parallel()
			entries, listErr := collectFileListing(ctx, store, agentID, test.pattern, 100)
			require.NoError(t, listErr)
			require.Equal(t, len(test.matches), len(entries), "got")
			for _, limit := range []int{1, 2, 3} {
				paged, err := collectFileListing(ctx, store, agentID, test.pattern, limit)
				require.NoError(t, err, "artifact pages with limit %d: %+v", limit, paged)
				require.True(t, slices.EqualFunc(paged, entries, func(a, b listing.FileEntry) bool {
					return a.Path == b.Path
				}), "artifact pages with limit %d: %+v", limit, paged)
			}
			for i, n := range test.matches {
				entry := entries[i]
				if entry.Path != artifactPaths[n] || entry.Filename != filenames[n] || entry.Type != listing.FileTypeFile ||
					entry.Digest != "test-digest" || entry.SizeBytes == nil || *entry.SizeBytes != 4 ||
					entry.ContentType != "application/octet-stream" || entry.CreatedAt == nil || entry.CreatedAt.IsZero() {
					t.Fatalf("entry %d: %+v", i, entry)
				}
			}
		})
	}
	newestFirst := slices.Clone(artifactPaths)
	slices.Reverse(newestFirst)
	first, err := store.ListFiles(ctx, testProjectID, agentID, "/artifacts/*", 0, 1)
	if err != nil || !first.HasMore || len(first.Entries) != 1 || first.Entries[0].Path != newestFirst[0] {
		t.Fatalf("first artifact page: %+v %v", first, err)
	}
	for _, test := range []struct {
		offset, limit int
		want          []string
		hasMore       bool
	}{
		{offset: 3, limit: 2, want: newestFirst[3:5], hasMore: true},
		{offset: 7, limit: 2, want: newestFirst[7:], hasMore: false},
		{offset: 8, limit: 5, want: newestFirst[8:], hasMore: false},
		{offset: 9, limit: 1, want: nil, hasMore: false},
		{offset: 50, limit: 1, want: nil, hasMore: false},
	} {
		page, err := store.ListFiles(ctx, testProjectID, agentID, "/artifacts/*", test.offset, test.limit)
		var got []string
		for _, entry := range page.Entries {
			got = append(got, entry.Path)
		}
		if err != nil || !slices.Equal(got, test.want) || page.HasMore != test.hasMore {
			t.Fatalf("artifact page offset=%d limit=%d: got %v has_more=%t, want %v has_more=%t: %v",
				test.offset, test.limit, got, page.HasMore, test.want, test.hasMore, err)
		}
	}
	for _, offset := range []int{0, 1} {
		single, err := store.ListFiles(ctx, testProjectID, agentID, artifactPaths[2], offset, 1)
		if err != nil || single.HasMore || len(single.Entries) != 1-offset {
			t.Fatalf("exact artifact at offset %d: %+v %v", offset, single, err)
		}
	}
	other, err := store.ListFiles(ctx, testProjectID, otherAgentID, "/artifacts/*", 0, 100)
	if err != nil || len(other.Entries) != 1 || other.Entries[0].Path == first.Entries[0].Path {
		t.Fatalf("artifact scope: %+v %v", other, err)
	}

}

func TestFilePatternSQLMatchesGo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	for _, test := range []struct {
		pattern, path string
		match         bool
	}{
		{"/memory/team/**/*.md", "/memory/team/a.md", true},
		{"/memory/team/**/*.md", "/memory/team/deep/a.md", true},
		{"/memory/team/**/**/?.md", "/memory/team/é.md", true},
		{"/memory/team/*[x].md", "/memory/team/a[x].md", true},
		{"/memory/team/*[x].md", "/memory/team/ax.md", false},
		{"/memory/team/a%_?.md", "/memory/team/a%_文.md", true},
		{"/memory/team/*", "/memory/team/deep/a.md", false},
		{"/artifacts/**", "/artifacts/report\nfinal.pdf", true},
		{"/artifacts/*", "/artifacts/report\nfinal.pdf", true},
		{"/memory/team/**", "/memory/team", false},
		{"/memory/team/a+b.(md)", "/memory/team/a+b.(md)", true},
		{"/memory/team/a{2}^$|.md", "/memory/team/a{2}^$|.md", true},
	} {
		matcher, err := CompileFilePattern(test.pattern)
		require.NoError(t, err)
		var sqlMatch bool
		err = pool.QueryRow(ctx, `SELECT $1::text COLLATE "C" ~ $2::text`, test.path, matcher.String()).Scan(&sqlMatch)
		require.NoError(t, err)
		require.Equal(t, test.match, sqlMatch, "%q matching %q", test.pattern, test.path)
		require.Equal(t, test.match, matcher.MatchString(test.path), "%q matching %q", test.pattern, test.path)
	}
}

func newMemoryIntegrationStore(
	t *testing.T, ctx context.Context, pool *pgxpool.Pool,
) (*Store, *memorystore.Filesystem) {
	t.Helper()
	files, err := memorystore.OpenFilesystem(testfs.TempDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = files.Close() })
	return newIntegrationStore(pool, WithMemoryFilesystem(files), WithBlobStore(integrationblob.MustOpen(t, ctx))), files
}

func collectFileListing(
	ctx context.Context,
	store *Store,
	agentID uuid.UUID,
	pattern string,
	limit int,
) ([]listing.FileEntry, error) {
	var entries []listing.FileEntry
	for {
		result, err := store.ListFiles(ctx, testProjectID, agentID, pattern, len(entries), limit)
		if err != nil {
			return nil, err
		}
		if len(result.Entries) > limit {
			return nil, fmt.Errorf("listing returned %d entries for limit %d", len(result.Entries), limit)
		}
		entries = append(entries, result.Entries...)
		if !result.HasMore {
			return entries, nil
		}
		if len(result.Entries) == 0 {
			return nil, errors.New("listing offset did not advance")
		}
	}

}

func TestMemoryWaitingUploadRechecksPolicyAndDeletion(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"read", "store_delete", "project_delete", "org_delete"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			pool := openIntegrationDB(t, ctx)
			seedMigratedDB(t, ctx, pool)
			dir := testfs.TempDir(t)
			files, err := memorystore.OpenFilesystem(dir)
			require.NoError(t, err)
			defer func() { _ = files.Close() }()
			store := newIntegrationStore(pool, WithMemoryFilesystem(files))
			owner := createSecretTestUser(t, ctx, store, "Memory Race Owner", "owner")
			scope := memorystore.Scope{OrgID: testOrgID, ProjectID: testProjectID, Principal: userPrincipal(owner.ID)}
			resource, err := store.Memories().Create(ctx, scope, "race", "", agentconfig.MemoryStoreAccessReadWrite)
			require.NoError(t, err)
			first, err := store.Memories().Write(ctx, memorystore.WriteInput{
				Scope: scope, StoreID: resource.ID, Path: "file", Content: []byte("first"),
			})
			require.NoError(t, err)
			writeScope := scope
			if operation == "read" {
				source := testAgentConfigYAML() + "\nmemory_stores:\n  - name: race\n    access: read_write\n"
				model := ensureTestConfiguredModelForSource(t, ctx, store, source)
				compiled, err := agentconfig.Compile(agentconfig.SourceFormatYAML, []byte(source), agentconfig.CompileOptions{
					ResolveModelSelection: func(string, string) (agentconfig.ResolvedModelSelection, error) {
						return resolvedTestModelSelection(model), nil
					},
					ResolveMemoryStoreName: func(string) (uuid.UUID, error) {
						return resource.ID, nil
					},
				})
				require.NoError(t, err)
				config, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
					ProjectID: testProjectID, Source: source, SourceFormat: "yaml", ConfiguredModelID: model.ID,
					CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
					EffectiveDefinitionHash: compiled.Hash,
				})
				require.NoError(t, err)
				agent, err := store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
					ProjectID: testProjectID, CurrentConfigID: config.ID,
				})
				require.NoError(t, err)
				writeScope = memorystore.Scope{OrgID: scope.OrgID, ProjectID: scope.ProjectID, AgentID: agent.ID}
			}
			lock, err := files.Lock(ctx, memoryFilesystemRef(t, scope, resource))
			require.NoError(t, err)
			defer func() { _ = lock.Close() }()
			written := make(chan error, 1)
			go func() {
				_, err := store.Memories().Write(ctx, memorystore.WriteInput{
					Scope: writeScope, StoreID: resource.ID, Path: "file",
					Content: []byte("second"), ExpectedDigest: &first.Digest,
				})
				written <- err
			}()
			org := mustPublicID(t, publicid.KindOrganization, scope.OrgID)
			project := mustPublicID(t, publicid.KindProject, scope.ProjectID)
			contentPath := filepath.Join(dir, org, project, mustPublicID(t, publicid.KindMemoryStore, resource.ID))
			staging := filepath.Join(dir, ".staging", org, project, mustPublicID(t, publicid.KindMemoryStore, resource.ID))
			for {
				entries, err := os.ReadDir(staging)
				require.NoError(t, err)
				if len(entries) > 0 {
					break
				}
				select {
				case err := <-written:
					t.Fatalf("upload did not wait: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(5 * time.Millisecond):
				}
			}
			deleted := make(chan error, 1)
			switch operation {
			case "read":
				agentAccess := agentconfig.MemoryStoreAccessRead
				_, err := store.Memories().Update(ctx, scope, resource.ID, nil, &agentAccess)
				require.NoError(t, err)
			case "store_delete":
				require.NoError(t, store.Memories().Delete(ctx, scope, resource.ID))
			default:
				go func() {
					var err error
					if operation == "project_delete" {
						_, err = store.Organizations().DeleteProject(ctx, testOrgID, testProjectID, scope.Principal)
					} else {
						_, err = store.Organizations().DeleteOrganization(ctx, testOrgID, scope.Principal)
					}
					deleted <- err
				}()
				select {
				case err := <-deleted:
					require.NoError(t, err)
				case <-ctx.Done():
					t.Fatal("scope deletion waited for a store lock")
				}
			}
			require.NoError(t, lock.Close())
			select {
			case err := <-written:
				want := storeerr.ErrNotFound
				if operation == "read" {
					want = storeerr.ErrConflict
				}
				require.ErrorIs(t, err, want, "waiting upload: got %v want %v", err, want)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			body, err := os.ReadFile(filepath.Join(contentPath, "file"))
			require.NoError(t, err, "waiting upload changed content: %q", body)
			require.Equal(t, "first", string(body), "waiting upload changed content: %q", body)
		})
	}
}

func TestMemoryStoreDeletionWithActiveAgent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store, _ := newMemoryIntegrationStore(t, ctx, pool)
	admin := createSecretTestUser(t, ctx, store, "Memory Profile Admin", "admin")
	scope := memorystore.Scope{OrgID: testOrgID, ProjectID: testProjectID, Principal: userPrincipal(admin.ID)}
	resource, err := store.Memories().Create(ctx, scope, "engineering", "Shared notes",
		agentconfig.MemoryStoreAccessReadWrite)
	require.NoError(t, err)
	source := testAgentConfigYAML() + "\nmemory_stores:\n  - name: engineering\n    access: read_write\n"
	configuredModel := ensureTestConfiguredModelForSource(t, ctx, store, source)
	compiled, err := agentconfig.Compile(agentconfig.SourceFormatYAML, []byte(source), agentconfig.CompileOptions{
		ResolveModelSelection: func(string, string) (agentconfig.ResolvedModelSelection, error) {
			return resolvedTestModelSelection(configuredModel), nil
		},
		ResolveMemoryStoreName: func(string) (uuid.UUID, error) { return resource.ID, nil },
	})
	require.NoError(t, err)
	config, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               testProjectID,
		Source:                  source,
		SourceFormat:            "yaml",
		ConfiguredModelID:       configuredModel.ID,
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.NoError(t, err)
	profile, err := store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
		ProjectID: testProjectID, Name: "memory-profile", CurrentConfigID: config.ID,
	})
	require.NoError(t, err)
	_, err = store.Execution().GetAgentProfile(ctx, testProjectID, profile.ID)
	require.NoError(t, err, "before delete")
	agent, err := store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
		ProjectID: testProjectID, CurrentConfigID: config.ID,
	})
	require.NoError(t, err)
	agentScope := memorystore.Scope{OrgID: testOrgID, ProjectID: testProjectID, AgentID: agent.ID}
	_, err = store.Memories().Write(ctx, memorystore.WriteInput{
		Scope: agentScope, StoreID: resource.ID, Path: "note.md", Content: []byte("original"),
	})
	require.NoError(t, err, "agent write before deletion")
	if _, body, err := store.Memories().Read(ctx, agentScope, resource.ID,
		"note.md"); err != nil || string(body) != "original" {
		t.Fatalf("agent read before deletion: %q %v", body, err)
	}
	require.NoError(t, store.Memories().Delete(ctx, scope, resource.ID), "delete")
	_, err = store.Execution().CreateAgentConfig(ctx, changeInputFromRecord(config))
	require.ErrorIs(t, err, storeerr.ErrNotFound, "saved config accepted a deleted store")
	_, err = store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: testProjectID, ProfileID: profile.ID, AgentConfigID: config.ID, LaunchedBy: userPrincipal(admin.ID),
	})
	assert.ErrorIs(t, err, storeerr.ErrNotFound, "launch with deleted store must remain blocked")
	_, err = store.Execution().GetAgentProfile(ctx, testProjectID, profile.ID)
	assert.NoError(t, err, "existing profile GET after deleting referenced store")
	_, err = store.Execution().RenameAgentProfile(ctx, executionstore.RenameAgentProfileInput{
		ProjectID: testProjectID, ProfileID: profile.ID, Name: "renamed-memory-profile",
	})
	assert.NoError(t, err, "existing profile rename after deleting referenced store")
	replacement, err := store.Memories().Create(ctx, scope, resource.Name, "", agentconfig.MemoryStoreAccessReadWrite)
	require.NoError(t, err)
	_, err = store.Memories().Write(ctx, memorystore.WriteInput{
		Scope: scope, StoreID: replacement.ID, Path: "note.md", Content: []byte("replacement"),
	})
	require.NoError(t, err)
	for _, id := range []uuid.UUID{resource.ID, replacement.ID} {
		_, _, err := store.Memories().Read(ctx, agentScope, id, "note.md")
		require.ErrorIs(t, err, storeerr.ErrNotFound, "agent read store %s", id)
		require.Equal(t, "memory store is unavailable: not found", err.Error(), "agent read store %s", id)
		if _, err := store.Memories().Write(ctx, memorystore.WriteInput{
			Scope: agentScope, StoreID: id, Path: "new.md", Content: []byte("blocked"),
		}); !errors.Is(err, storeerr.ErrNotFound) || err.Error() != "memory store is unavailable: not found" {
			t.Fatalf("agent wrote store %s after deletion: %v", id, err)
		}
	}
	listed, err := store.ListFiles(ctx, testProjectID, agent.ID, "/memory/*", 0, 100)
	require.NoError(t, err, "deleted attachment listed stores: %+v", listed)
	require.Len(t, listed.Entries, 0, "deleted attachment listed stores: %+v", listed)
	detached := mustCreateAgentConfigFromYAML(t, ctx, store, testAgentConfigYAML())
	_, err = store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(detached),
		AgentID:                agent.ID, ExpectedCurrentConfigID: config.ID,
		ActorType: identitystore.PrincipalTypeUser, ActorID: admin.ID,
	})
	require.NoError(t, err, "detach deleted store")
	attachments, err := store.Memories().LoadAgentAttachments(ctx, testProjectID, agent.ID)
	require.NoError(t, err, "agent retained deleted attachment")
	require.Len(t, attachments, 0, "agent retained deleted attachment")
}
