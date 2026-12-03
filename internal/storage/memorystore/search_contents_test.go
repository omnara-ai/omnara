package memorystore_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/memorystore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/testfs"
	"github.com/stretchr/testify/require"
)

func TestSearchContents(t *testing.T) {
	dir := testfs.TempDir(t)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	names := []string{"note.md", ".hidden.md", "[x]{y}.md", "two words.md", "é.md", "nested/note.md", "nested/other.txt"}
	for _, name := range names {
		full := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0700))
		require.NoError(t, os.WriteFile(full, []byte(name), 0600))
	}
	store := memorystore.SearchStore{Name: "notes", Root: root}
	for _, test := range []struct {
		pattern string
		want    []string
	}{
		{"/memory", nil},
		{"/memory/*", nil},
		{"/memory/notes", nil},
		{"/memory/notes/*.md", []string{"note.md", ".hidden.md", "[x]{y}.md", "two words.md", "é.md"}},
		{"/memory/notes/?.md", []string{"é.md"}},
		{"/memory/*/**/*.md", []string{"note.md", ".hidden.md", "[x]{y}.md", "two words.md", "é.md", "nested/note.md"}},
		{"/memory/**/notes/*.md", []string{"note.md", ".hidden.md", "[x]{y}.md", "two words.md", "é.md"}},
		{"/memory/notes/[x]{y}.md", []string{"[x]{y}.md"}},
		{"/memory/notes/two words.md", []string{"two words.md"}},
		{"/memory/notes/nested/*.md", []string{"nested/note.md"}},
		{"/memory/no*/nested/**", []string{"nested/note.md", "nested/other.txt"}},
		{"/memory/**", names},
		{"/memory/other/**", nil},
		{"/memory/notes/missing*", nil},
	} {
		t.Run(test.pattern, func(t *testing.T) {
			matcher, err := storage.CompileFilePattern(test.pattern)
			require.NoError(t, err)
			var want, got []string
			for _, name := range test.want {
				want = append(want, "/memory/notes/"+name)
			}
			err = store.VisitContents(t.Context(), test.pattern, matcher, func(path string, content []byte) error {
				got = append(got, path)
				require.Equal(t, "/memory/notes/"+string(content), path, "wrong file content = %q", content)
				return nil
			})
			require.NoError(t, err)
			slices.Sort(want)
			slices.Sort(got)
			require.True(t, slices.Equal(want, got), "paths = %v, want %v", got, want)
			_, err = root.Stat("note.md")
			require.NoError(t, err, "borrowed root was closed")
		})
	}
	pattern := "/memory/notes/**"
	matcher, err := storage.CompileFilePattern(pattern)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, pattern := range []string{pattern, "/memory/other/**", "/memory"} {
		matcher, err := storage.CompileFilePattern(pattern)
		require.NoError(t, err)
		require.ErrorIs(t, store.VisitContents(ctx, pattern, matcher, func(string, []byte) error {
			t.Fatal("visited file after cancellation")
			return nil
		}), context.Canceled, "cancellation for %s", pattern)
	}
	stop := errors.New("stop after first file")
	visits := 0
	require.ErrorIs(t, store.VisitContents(t.Context(), pattern, matcher, func(string, []byte) error {
		visits++
		return stop
	}), stop, "visitor stop")
	require.Equal(t, 1, visits, "visitor stop")
	_, err = root.Stat("note.md")
	require.NoError(t, err, "borrowed root was closed after visitor error")
	t.Run("symlinks", func(t *testing.T) {
		outside := testfs.TempDir(t)
		require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.md"), []byte("outside"), 0600))
		require.NoError(t, root.Symlink(outside, "escape"))
		defer func() { _ = root.Remove("escape") }()
		require.NoError(t, store.VisitContents(t.Context(), pattern, matcher, func(path string, content []byte) error {
			require.NotEqual(t, "outside", string(content), "read outside root through %q", path)
			return nil
		}))
		for _, storeName := range []string{"notes", "other"} {
			pattern := "/memory/" + storeName + "/escape/secret.md"
			matcher, err := storage.CompileFilePattern(pattern)
			require.NoError(t, err)
			err = store.VisitContents(t.Context(), pattern, matcher, func(string, []byte) error {
				t.Fatal("read through explicit symlink")
				return nil
			})
			var want error
			if storeName == "notes" {
				want = storeerr.ErrConflict
			}
			require.ErrorIs(t, err, want, "explicit symlink for %s: %v, want %v", storeName, err, want)
		}
	})
}
