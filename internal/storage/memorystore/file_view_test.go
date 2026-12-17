package memorystore

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/memoryops"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/testfs"
	"github.com/stretchr/testify/require"
)

func TestGlobFilesystem(t *testing.T) {
	base := testfs.TempDir(t)
	root, err := os.OpenRoot(base)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	names := []string{
		".hidden.md", "root.md", "dir/deep/note.md", "dir/a.txt", "[x]{y}.md", "noise/a", "noise/b", "noise/a.txt/note.txt",
	}
	for _, name := range names {
		full := filepath.Join(base, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0700))
		require.NoError(t, os.WriteFile(full, []byte(name), 0600))
	}
	for _, test := range []struct {
		pattern string
		want    []string
	}{
		{"*.md", []string{".hidden.md", "[x]{y}.md", "root.md"}},
		{"**/*.md", []string{".hidden.md", "[x]{y}.md", "dir/deep/note.md", "root.md"}},
		{"dir/*", []string{"dir/a.txt", "dir/deep"}},
		{"dir/deep", []string{"dir/deep"}},
		{"dir/deep/note.md", []string{"dir/deep/note.md"}},
		{`\[x\]\{y\}.md`, []string{"[x]{y}.md"}},
		{"missing/**", nil},
		{"root.md/*", nil},
		{"root.md/**", nil},
		{"dir/a.txt/x", nil},
		{"dir/a.txt/*", nil},
		{"*/a.txt/*", []string{"noise/a.txt/note.txt"}},
	} {
		t.Run(test.pattern, func(t *testing.T) {
			remaining := 100
			var got []string
			filesystem := globFS{root: root, checkCanceled: t.Context().Err, remaining: &remaining}
			err := globFiles(t.Context(), filesystem, test.pattern, func(name string, _ fs.DirEntry) error {
				got = append(got, name)
				return nil
			})
			require.NoError(t, err)
			slices.Sort(got)
			require.True(t, slices.Equal(got, test.want), "got %v want %v", got, test.want)
		})
	}
	remaining := 0
	filesystem := globFS{root: root, checkCanceled: t.Context().Err, remaining: &remaining}
	for _, name := range []string{"missing", "root.md/child"} {
		file, err := filesystem.Open(name)
		if file != nil || !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("open %s: file=%v error=%v", name, file, err)
		}
	}
	require.NoError(t, globFiles(t.Context(), filesystem, "dir/deep/note.md",
		func(string, fs.DirEntry) error { return nil }), "literal path walked tree")
	remaining = 2
	require.ErrorIs(t, globFiles(t.Context(), filesystem, "**/*.absent", func(string, fs.DirEntry) error {
		t.Fatal("unexpected match")
		return nil
	}), ErrFileTraversalLimit, "nonmatching traversal did not stop")
	remaining = 2
	if entries, err := filesystem.ReadDir("."); err != nil || len(entries) <= 2 || remaining >= 0 {
		t.Fatalf("did not read a directory past the budget whole: %v, %v, remaining=%d", entries, err, remaining)
	}
	if entries, err := filesystem.ReadDir("dir"); len(entries) != 0 || !errors.Is(err, ErrFileTraversalLimit) {
		t.Fatalf("read past an exhausted budget: %v, %v", entries, err)
	}
	remaining = 0
	skipping := filesystem
	skipping.skipping = func() bool { return true }
	if entries, err := skipping.ReadDir("."); len(entries) == 0 || err != nil || remaining != 0 {
		t.Fatalf("charged reads before the offset: %v, %v, remaining=%d", entries, err, remaining)
	}
	require.NoError(t, os.Symlink("dir", filepath.Join(base, "link")))
	require.NoError(t, os.Symlink(testfs.TempDir(t), filepath.Join(base, "escape")))
	for _, pattern := range []string{"link/deep/*", "escape/**"} {
		remaining = 100
		err := globFiles(t.Context(), filesystem, pattern, func(string, fs.DirEntry) error { return nil })
		require.ErrorIs(t, err, storeerr.ErrConflict, "symlink prefix %s: %v", pattern, err)
	}
	remaining = 100
	err = globFiles(t.Context(), filesystem, "**", func(name string, _ fs.DirEntry) error {
		require.False(t, strings.HasPrefix(name, "link"), "followed symlink %s", name)
		require.False(t, strings.HasPrefix(name, "escape"), "followed symlink %s", name)
		return nil
	})
	require.NoError(t, err)
}

func TestStoreFilesystem(t *testing.T) {
	files, err := memoryops.OpenFilesystem(testfs.TempDir(t))
	require.NoError(t, err)
	defer func() { _ = files.Close() }()
	remaining := 10000
	orgID, projectID := uuid.New(), uuid.New()
	view := storeFS{
		globFS: globFS{checkCanceled: t.Context().Err, remaining: &remaining},
		files:  files, projectID: projectID,
	}
	defer func() { _ = view.Close() }()
	var expected []string
	for _, name := range []string{"a", "b", "empty"} {
		store := dbsqlc.ListAttachedMemoryStoresRow{ID: uuid.New(), OrgID: orgID, Name: name}
		view.stores = append(view.stores, store)
		if name == "empty" {
			continue
		}
		ref, err := memoryops.NewStoreRef(orgID, projectID, store.ID, name)
		require.NoError(t, err)
		for _, path := range []string{"note.md", "nested/note.md"} {
			staged, err := files.Stage(ref, []byte(name))
			require.NoError(t, err)
			require.NoError(t, files.Publish(t.Context(), ref, nil, path, staged))
			expected = append(expected, "memory/"+name+"/"+path)
		}
	}
	entries, err := fs.ReadDir(&view, "memory")
	if err != nil || len(entries) != 3 || view.root != nil || remaining != 10000 {
		t.Fatalf("store listing opened files: %v %v", entries, err)
	}
	if _, err := fs.Stat(&view, "memory/a"); err != nil || view.root != nil {
		t.Fatalf("store metadata opened files: %v", err)
	}
	require.NoError(t, fstest.TestFS(&view, expected...))
	for _, pattern := range []string{"/memory/*/**/*.md", "/**/**/*.md", "/**/*/*.md"} {
		remaining = 100
		var paths []string
		visit := func(name string, item fs.DirEntry) error {
			if !item.IsDir() {
				paths = append(paths, name)
			}
			return nil
		}
		err := globFiles(t.Context(), &view, memoryGlobPattern(pattern), visit)
		slices.Sort(paths)
		slices.Sort(expected)
		if err != nil || !slices.Equal(paths, expected) || remaining != 94 {
			t.Fatalf("pattern %s: paths=%v remaining=%d err=%v", pattern, paths, remaining, err)
		}
	}
	// Offset pagination re-walks the view on every page, so traversal order must be stable.
	wantOrder := []string{
		"memory/a", "memory/a/nested", "memory/a/nested/note.md", "memory/a/note.md",
		"memory/b", "memory/b/nested", "memory/b/nested/note.md", "memory/b/note.md",
		"memory/empty",
	}
	for range 2 {
		remaining = 100
		var walked []string
		err = globFiles(t.Context(), &view, "memory/**", func(name string, _ fs.DirEntry) error {
			if name != "memory" {
				walked = append(walked, name)
			}
			return nil
		})
		require.NoError(t, err, "traversal order: %v", walked)
		require.True(t, slices.Equal(walked, wantOrder), "traversal order: %v", walked)
	}
	remaining = 100
	root, err := view.openStore(view.stores[0])
	require.NoError(t, err)
	require.NoError(t, root.Symlink(testfs.TempDir(t), "escape"))
	_, err = fs.ReadDir(&view, "memory/a/escape")
	require.ErrorIs(t, err, storeerr.ErrConflict, "followed symlink")
	_, err = view.Open("memory/unattached/note.md")
	require.ErrorIs(t, err, fs.ErrNotExist, "opened unattached store")
}
