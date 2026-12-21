//go:build integration

package tools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/memorystore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestStorageListPagination(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, "file-list", toolFixtureOptions{withMemory: true})
	_, err := fixture.Pool.Exec(ctx, `
INSERT INTO artifacts(agent_id, content_type, filename, created_at)
SELECT $1, 'text/plain', 'tool-result', statement_timestamp() FROM generate_series(1, 101)`, fixture.Agent.ID)
	require.NoError(t, err)
	scope := memorystore.Scope{
		OrgID: toolsTestOrgID, ProjectID: toolsTestProjectID, Principal: toolsTestUserPrincipal(fixture.User.ID),
	}
	store, err := fixture.Store.Memories().Resolve(ctx, scope.ProjectID, "engineering")
	require.NoError(t, err)
	for _, name := range []string{"a/x.md", "a-b.md"} {
		_, err := fixture.Store.Memories().Write(ctx, memorystore.WriteInput{
			Scope: scope, StoreID: store.ID, Path: name, Content: []byte("note"),
		})
		require.NoError(t, err)
	}
	call := asyncToolContext{Executor: Executor{Store: fixture.Store}, Turn: fixture.turn()}
	type page struct {
		Entries    []listing.FileEntry `json:"entries"`
		HasMore    bool                `json:"has_more"`
		NextOffset *int                `json:"next_offset"`
	}
	read := func(input storageListRequest) (page, error) {
		raw, err := json.Marshal(input)
		if err != nil {
			return page{}, err
		}
		if err := validateRegisteredToolInput(toolcatalog.ToolNameStorageList, raw); err != nil {
			return page{}, err
		}
		local := call
		local.Call = model.ToolCall{Name: toolcatalog.ToolNameStorageList, Input: raw}
		result, err := runStorageList(ctx, local)
		if err != nil {
			return page{}, err
		}
		var parts []struct {
			Value page `json:"value"`
		}
		if err := json.Unmarshal(asyncCompletionContent(t, result), &parts); err != nil {
			return page{}, err
		}
		require.Len(t, parts, 1, "unexpected tool result")
		if parts[0].Value.HasMore != (parts[0].Value.NextOffset != nil) {
			t.Fatalf("next_offset must be present exactly when has_more: %+v", parts[0].Value)
		}
		return parts[0].Value, nil
	}
	for _, pattern := range []string{"/artifacts", "/memory", "/artifacts/*", "/artifacts/tool-result", "/memory/**"} {
		var expected []listing.FileEntry
		for offset := 0; ; {
			baseline, err := fixture.Store.ListFiles(ctx, toolsTestProjectID, fixture.Agent.ID, pattern, offset, 100)
			require.NoError(t, err)
			expected = append(expected, baseline.Entries...)
			if !baseline.HasMore {
				break
			}
			require.NotEqual(t, 0, len(baseline.Entries), "store pagination did not advance")
			offset += len(baseline.Entries)
		}
		if pattern == "/artifacts/tool-result" && len(expected) != 101 {
			t.Fatalf("lost duplicate filenames: %d", len(expected))
		}
		if (pattern == "/artifacts" || pattern == "/memory") &&
			(len(expected) != 1 || expected[0].Path != pattern || expected[0].Type != listing.FileTypeDirectory) {
			t.Fatalf("root listing %s: %+v", pattern, expected)
		}
		for _, limit := range []int{1, 7, 100} {
			request := storageListRequest{Pattern: pattern, Limit: limit}
			var got []listing.FileEntry
			for pages := 0; ; pages++ {
				require.LessOrEqual(t, pages, len(expected)+1, "pagination failed to finish")
				result, err := read(request)
				require.NoError(t, err)
				require.LessOrEqual(t, len(result.Entries), limit, "%s", pattern)
				got = append(got, result.Entries...)
				if !result.HasMore {
					break
				}
				require.NotEqual(t, 0, len(result.Entries), "offset did not advance: request=%d", request.Offset)
				require.Equal(t, request.Offset+len(result.Entries), *result.NextOffset, "offset did not advance: request=%d",
					request.Offset)
				request.Offset = *result.NextOffset
			}
			require.True(t, slices.EqualFunc(got, expected, func(a, b listing.FileEntry) bool { return a.Path == b.Path }),
				"%s limit %d: got %d entries, want %d", pattern, limit, len(got), len(expected))
			// has_more is exact: a page that ends on the last entry reports no more.
			if len(expected) > 0 && len(expected)%limit == 0 {
				last, err := read(storageListRequest{Pattern: pattern, Limit: limit, Offset: len(expected) - limit})
				if err != nil || len(last.Entries) != limit || last.HasMore {
					t.Fatalf("%s limit %d: exact final page %+v, %v", pattern, limit, last, err)
				}
			}
		}
		for _, offset := range []int{len(expected), len(expected) + 5, toolcatalog.StorageListMaxOffset} {
			past, err := read(storageListRequest{Pattern: pattern, Offset: offset})
			if err != nil || len(past.Entries) != 0 || past.HasMore {
				t.Fatalf("%s offset %d past the end: %+v, %v", pattern, offset, past, err)
			}
		}
	}
	for _, pattern := range []string{"/*", "/**/review-note.txt", "/mem*/*", "/unknown/*"} {
		_, err := fixture.Store.ListFiles(ctx, toolsTestProjectID, fixture.Agent.ID, pattern, 0, 100)
		require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "invalid root %s", pattern)
		require.Contains(t, err.Error(), "/memory or /artifacts", "invalid root %s", pattern)
	}
	for _, offset := range []int{-1, toolcatalog.StorageListMaxOffset + 1} {
		_, err := fixture.Store.ListFiles(ctx, toolsTestProjectID, fixture.Agent.ID, "/artifacts/*", offset, 100)
		require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "invalid offset %d", offset)
		require.Contains(t, err.Error(), "offset must be between", "invalid offset %d", offset)
		_, err = read(storageListRequest{Pattern: "/artifacts/*", Offset: offset})
		require.Error(t, err, "tool accepted offset %d", offset)
	}
	first, err := read(storageListRequest{Pattern: "/artifacts/*", Limit: 100})
	if err != nil || len(first.Entries) != 100 || !first.HasMore || *first.NextOffset != 100 {
		t.Fatalf("first page: %d entries, has_more=%t, %v", len(first.Entries), first.HasMore, err)
	}
	exact, err := read(storageListRequest{Pattern: "/artifacts/*", Offset: 1, Limit: 100})
	if err != nil || len(exact.Entries) != 100 || exact.HasMore {
		t.Fatalf("exact final page: %d entries, has_more=%t, %v", len(exact.Entries), exact.HasMore, err)
	}
	single, err := read(storageListRequest{Pattern: first.Entries[0].Path})
	if err != nil || len(single.Entries) != 1 || single.Entries[0].Path != first.Entries[0].Path || single.HasMore {
		t.Fatalf("exact artifact listing: %+v, %v", single, err)
	}
	if single, err = read(storageListRequest{Pattern: first.Entries[0].Path, Offset: 1}); err != nil ||
		len(single.Entries) != 0 || single.HasMore {
		t.Fatalf("exact artifact listing past its only entry: %+v, %v", single, err)
	}
	artifactID, err := publicid.Decode(publicid.KindArtifact, strings.TrimPrefix(first.Entries[0].Path, "/artifacts/"))
	require.NoError(t, err)
	_, err = fixture.Pool.Exec(ctx, "DELETE FROM artifacts WHERE id = $1", artifactID)
	require.NoError(t, err)
	// Offsets index the current listing, so removing an earlier entry shifts later ones down.
	continued, err := read(storageListRequest{Pattern: "/artifacts/*", Offset: 1, Limit: 100})
	if err != nil || len(continued.Entries) != 99 || continued.HasMore ||
		continued.Entries[0].Path != first.Entries[2].Path {
		t.Fatalf("listing after deleting an earlier entry: %d entries, %v", len(continued.Entries), err)
	}
	memoryPage, err := read(storageListRequest{Pattern: "/memory/**", Limit: 1})
	require.NoError(t, err, "first memory page: %+v", memoryPage)
	require.True(t, memoryPage.HasMore, "first memory page: %+v", memoryPage)
	require.NoError(t, fixture.Store.Memories().Delete(ctx, scope, store.ID))
	removed, err := read(storageListRequest{Pattern: "/memory/**", Offset: *memoryPage.NextOffset})
	if err != nil || len(removed.Entries) != 0 || removed.HasMore {
		t.Fatalf("deleted store remained visible: %+v, %v", removed, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = fixture.Store.ListFiles(canceled, toolsTestProjectID, fixture.Agent.ID, "/memory/**", 0, 1)
	require.ErrorIs(t, err, context.Canceled, "canceled listing succeeded")
}
