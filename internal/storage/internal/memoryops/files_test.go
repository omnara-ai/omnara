package memoryops

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/blobstore"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/testfs"
	"github.com/stretchr/testify/require"
)

func TestFileDigest(t *testing.T) {
	dir := testfs.TempDir(t)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	large := make([]byte, daemonprotocol.MaxFileTransferBytes+1)
	for _, test := range []struct {
		name    string
		content []byte
	}{{"empty", nil}, {"binary", []byte{0, 255, 1, 2}}, {"limit", large[:daemonprotocol.MaxFileTransferBytes]}} {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, test.name), test.content, 0600))
			digest, err := Digest(root, test.name)
			require.NoError(t, err, "digest")
			require.Equal(t, blobstore.ContentDigest(test.content), digest, "digest")
		})
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "oversized"), large, 0600))
	require.NoError(t, root.Symlink("binary", "link"))
	for _, name := range []string{"missing", ".", "link", "binary/child", "oversized"} {
		t.Run(name, func(t *testing.T) {
			_, readErr := Read(root, name)
			digest, err := Digest(root, name)
			if err == nil || readErr == nil || digest != "" {
				t.Fatalf("digest: %q, %v; read error: %v", digest, err, readErr)
			}
			require.Equal(t, readErr.Error(), err.Error(), "digest error %q differs from read error %q", err, readErr)
			if name == "missing" && !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("missing file: %v", err)
			}
			if name == "binary/child" {
				for _, err := range []error{readErr, err} {
					require.ErrorIs(t, err, ErrParentNotDirectory, "parent is a file")
					require.NotErrorIs(t, err, fs.ErrNotExist, "parent is a file")
				}
			}
		})
	}
}

func TestFilePublication(t *testing.T) {
	files, err := OpenFilesystem(testfs.TempDir(t))
	require.NoError(t, err)
	defer func() { _ = files.Close() }()
	ref := testStoreRef(t, "engineering")
	var root *os.Root
	write := func(name string, content []byte) error {
		t.Helper()
		staged, err := files.Stage(ref, content)
		if err != nil {
			return err
		}
		defer func() { _ = files.Discard(staged) }()
		lock, err := files.Lock(t.Context(), ref)
		if err != nil {
			return err
		}
		defer func() { _ = lock.Close() }()
		return files.Publish(t.Context(), ref, root, name, staged)
	}
	content := []byte{0, 255, 1, 2}
	require.NoError(t, write("nested/file.bin", content))
	root, err = files.OpenStore(ref)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	body, err := Read(root, "nested/file.bin")
	require.NoError(t, err, "read: %v", body)
	require.True(t, bytes.Equal(body, content), "read: %v", body)
	t.Run("canceled replacement", func(t *testing.T) {
		staged, err := files.Stage(ref, []byte("replacement"))
		require.NoError(t, err)
		defer func() { _ = files.Discard(staged) }()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, files.Publish(ctx, ref, root, "nested/file.bin", staged), context.Canceled, "canceled publication")
		body, err := Read(root, "nested/file.bin")
		require.NoError(t, err, "canceled publication changed current file: %q", body)
		require.True(t, bytes.Equal(body, content), "canceled publication changed current file: %q", body)
	})
	oldFile, err := root.Open("nested/file.bin")
	require.NoError(t, err)
	defer func() { _ = oldFile.Close() }()
	for _, name := range []string{"nested", "nested/file.bin/child"} {
		require.Error(t, write(name, []byte("x")), "%s", name)
	}
	_, err = Read(root, "nested/file.bin/child")
	require.ErrorIs(t, err, storeerr.ErrConflict, "read through regular file")
	require.NoError(t, write("nested/file.bin", nil))
	old := make([]byte, len(content))
	if _, err := oldFile.Read(old); err != nil || !bytes.Equal(old, content) {
		t.Fatalf("replacement changed opened inode: %v %v", old, err)
	}
	require.NoError(t, root.Symlink("nested", "link"))
	_, err = Read(root, "link/file.bin")
	require.ErrorIs(t, err, storeerr.ErrConflict, "symlink read")
	require.ErrorIs(t, write("link/file.bin", []byte("x")), storeerr.ErrConflict, "symlink write")
	outside := testfs.TempDir(t)
	outsidePath := filepath.Join(outside, "file.bin")
	require.NoError(t, os.WriteFile(outsidePath, content, 0600))
	require.NoError(t, root.Symlink(outside, "escape"))
	_, err = Read(root, "escape/file.bin")
	require.ErrorIs(t, err, storeerr.ErrConflict, "external symlink read")
	require.Error(t, write("escape/file.bin", []byte("x")), "external symlink write")
	if body, err := os.ReadFile(outsidePath); err != nil || !bytes.Equal(body, content) {
		t.Fatalf("external file changed: %v %v", body, err)
	}
}

func TestRemoveFile(t *testing.T) {
	files, err := OpenFilesystem(testfs.TempDir(t))
	require.NoError(t, err)
	defer func() { _ = files.Close() }()
	ref := testStoreRef(t, "engineering")
	content := []byte{0, 255, 1, 2}
	for _, name := range []string{"nested/deep/target", "nested/sibling"} {
		staged, err := files.Stage(ref, content)
		require.NoError(t, err)
		require.NoError(t, files.Publish(t.Context(), ref, nil, name, staged))
	}
	root, err := files.OpenStore(ref)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	require.NoError(t, files.RemoveFile(ref, root, "nested/deep/target"))
	_, err = root.Stat("nested/deep")
	require.ErrorIs(t, err, fs.ErrNotExist, "empty parent was not pruned")
	if body, err := Read(root, "nested/sibling"); err != nil || !bytes.Equal(body, content) {
		t.Fatalf("sibling changed: %v, %v", body, err)
	}
	require.NoError(t, files.RemoveFile(ref, root, "nested/sibling"))
	_, err = root.Stat("nested")
	require.ErrorIs(t, err, fs.ErrNotExist, "last sibling's parent was not pruned")
}

func TestSharedLock(t *testing.T) {
	ref := testStoreRef(t, "shared")
	if dir := os.Getenv("OMNARA_TEST_MEMORY_LOCK_DIR"); dir != "" {
		files, err := OpenFilesystem(dir)
		require.NoError(t, err)
		lock, err := files.Lock(t.Context(), ref)
		require.NoError(t, err)
		defer func() { _ = lock.Close(); _ = files.Close() }()
		_, err = os.Stdout.Write([]byte{1})
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	dir := testfs.TempDir(t)
	files, err := OpenFilesystem(dir)
	require.NoError(t, err)
	defer func() { _ = files.Close() }()
	command := exec.Command(os.Args[0], "-test.run=^TestSharedLock$")
	command.Env = append(os.Environ(), "OMNARA_TEST_MEMORY_LOCK_DIR="+dir)
	readReady, err := command.StdoutPipe()
	require.NoError(t, err)
	lifetime, err := command.StdinPipe()
	require.NoError(t, err)
	defer func() { _ = lifetime.Close() }()
	var output bytes.Buffer
	command.Stderr = &output
	require.NoError(t, command.Start())
	defer func() { _ = command.Process.Kill(); _ = command.Wait() }()
	ready := make(chan error, 1)
	go func() { _, err := io.ReadFull(readReady, make([]byte, 1)); ready <- err }()
	select {
	case err := <-ready:
		require.NoError(t, err, "child failed before acquiring lock")
	case <-time.After(5 * time.Second):
		t.Fatal("child did not acquire lock")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	_, err = files.Lock(ctx, ref)
	require.ErrorIs(t, err, context.DeadlineExceeded, "cross-process lock")
	require.NoError(t, command.Process.Kill())
	_ = command.Wait()
	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	lock, err := files.Lock(ctx, ref)
	require.NoError(t, err, "lock after child termination (%s)", output.String())
	require.NoError(t, lock.Close())
}

func TestFailedPublicationLeavesCurrentFile(t *testing.T) {
	files, err := OpenFilesystem(testfs.TempDir(t))
	require.NoError(t, err)
	defer func() { _ = files.Close() }()
	ref := testStoreRef(t, "engineering")
	lock, err := files.Lock(t.Context(), ref)
	require.NoError(t, err)
	defer func() { _ = lock.Close() }()
	content := []byte("original")
	staged, err := files.Stage(ref, content)
	require.NoError(t, err)
	require.NoError(t, files.Publish(t.Context(), ref, nil, "file", staged))
	staged, err = files.Stage(ref, []byte("replacement"))
	require.NoError(t, err)
	require.NoError(t, files.Discard(staged))
	err = files.Publish(t.Context(), ref, nil, "file", staged)
	require.Error(t, err, "expected rename failure")
	root, err := files.OpenStore(ref)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	body, err := Read(root, "file")
	require.NoError(t, err, "failed publication changed current file: %q", body)
	require.True(t, bytes.Equal(body, content), "failed publication changed current file: %q", body)
}

func TestPublicationUsesOpenedStore(t *testing.T) {
	files, err := OpenFilesystem(testfs.TempDir(t))
	require.NoError(t, err)
	defer func() { _ = files.Close() }()
	ref := testStoreRef(t, "engineering")
	other := testStoreRef(t, "private")
	name := "nested/note.md"
	for _, store := range []StoreRef{ref, other} {
		staged, err := files.Stage(store, []byte("original"))
		require.NoError(t, err)
		require.NoError(t, files.Publish(t.Context(), store, nil, name, staged))
	}
	root, err := files.OpenStore(ref)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	require.NoError(t, files.root.Rename(ref.path, ref.path+"-moved"))
	require.NoError(t, files.root.Symlink(filepath.Base(other.path), ref.path))
	staged, err := files.Stage(ref, []byte("replacement"))
	require.NoError(t, err)
	require.NoError(t, files.Publish(t.Context(), ref, root, name, staged))
	if body, err := Read(root, name); err != nil || string(body) != "replacement" {
		t.Fatalf("opened store was not updated: %q %v", body, err)
	}
	otherRoot, err := files.OpenStore(other)
	require.NoError(t, err)
	defer func() { _ = otherRoot.Close() }()
	if body, err := Read(otherRoot, name); err != nil || string(body) != "original" {
		t.Fatalf("publication changed another store: %q %v", body, err)
	}
	require.NoError(t, otherRoot.Remove(name))
	require.NoError(t, files.Sync(ref, root, name), "sync did not use the opened store")
}

func testStoreRef(t *testing.T, name string) StoreRef {
	t.Helper()
	ref, err := NewStoreRef(uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		uuid.MustParse("00000000-0000-0000-0000-000000000002"), uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)), name)
	require.NoError(t, err)
	return ref
}

func TestStoreLayoutAndIsolation(t *testing.T) {
	dir := testfs.TempDir(t)
	files, err := OpenFilesystem(dir)
	require.NoError(t, err)
	defer func() { _ = files.Close() }()
	orgID, projectID := uuid.New(), uuid.New()
	var first StoreRef
	paths := make(map[string][]byte)
	for _, scope := range []struct {
		org, project, store uuid.UUID
		name                string
	}{
		{orgID, projectID, uuid.New(), "engineering"},
		{orgID, projectID, uuid.New(), "engineering"},
		{orgID, uuid.New(), uuid.New(), "engineering"},
		{uuid.New(), projectID, uuid.New(), "engineering"},
	} {
		ref, err := NewStoreRef(scope.org, scope.project, scope.store, scope.name)
		require.NoError(t, err)
		if first.path == "" {
			first = ref
		}
		body := []byte(ref.path)
		upload, err := files.Stage(ref, body)
		require.NoError(t, err)
		require.NoError(t, files.Publish(t.Context(), ref, nil, "nested/note.md", upload))
		org, err := publicid.Encode(publicid.KindOrganization, scope.org)
		require.NoError(t, err)
		project, err := publicid.Encode(publicid.KindProject, scope.project)
		require.NoError(t, err)
		store, err := publicid.Encode(publicid.KindMemoryStore, scope.store)
		require.NoError(t, err)
		physical := filepath.Join(dir, org, project, store, "nested", "note.md")
		paths[physical] = body
		entries, err := os.ReadDir(filepath.Join(dir, ".staging", org, project, store))
		require.NoError(t, err, "published upload still staged")
		require.Len(t, entries, 0, "published upload still staged")
	}
	require.NoError(t, files.RemoveStore(first))
	for physical, want := range paths {
		got, err := os.ReadFile(physical)
		if string(want) == first.path {
			require.ErrorIs(t, err, os.ErrNotExist, "deleted store remains: %v", err)
		} else if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("physical layout or isolation: %q %v", got, err)
		}
	}

	for _, ids := range [][3]uuid.UUID{
		{uuid.Nil, projectID, uuid.New()}, {orgID, uuid.Nil, uuid.New()}, {orgID, projectID, uuid.Nil},
	} {
		_, err := NewStoreRef(ids[0], ids[1], ids[2], "notes")
		require.ErrorIs(t, err, publicid.ErrNilUUID, "accepted nil identity")
	}
}

func TestRemoveScopeIsolation(t *testing.T) {
	files, err := OpenFilesystem(testfs.TempDir(t))
	require.NoError(t, err)
	defer func() { _ = files.Close() }()
	org, otherOrg, project, otherProject := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	var refs []StoreRef
	for _, scope := range []struct{ org, project uuid.UUID }{{org, project}, {org, otherProject}, {otherOrg, project}} {
		ref, err := NewStoreRef(scope.org, scope.project, uuid.New(), "notes")
		require.NoError(t, err)
		refs = append(refs, ref)
		lock, err := files.Lock(t.Context(), ref)
		require.NoError(t, err)
		require.NoError(t, lock.Close())
		upload, err := files.Stage(ref, []byte("content"))
		require.NoError(t, err)
		require.NoError(t, files.Publish(t.Context(), ref, nil, "note.md", upload))
		_, err = files.Stage(ref, []byte("staged"))
		require.NoError(t, err)
	}
	for step, projectID := range []*uuid.UUID{&project, nil} {
		require.NoError(t, files.RemoveScope(org, projectID))
		require.NoError(t, files.RemoveScope(org, projectID), "cleanup retry")
		for i, ref := range refs {
			for _, name := range []string{ref.path, ref.staging, ".locks/" + ref.path} {
				_, err := files.root.Stat(name)
				if i <= step {
					require.ErrorIs(t, err, os.ErrNotExist, "scope survived cleanup: %s %v", name, err)
				} else if err != nil {
					t.Fatalf("cleanup affected another scope: %s %v", name, err)
				}
			}
		}
	}
}

func TestNFSMissingPaths(t *testing.T) {
	clientA := os.Getenv("OMNARA_TEST_MEMORY_NFS_A")
	clientB := os.Getenv("OMNARA_TEST_MEMORY_NFS_B")
	server := os.Getenv("OMNARA_TEST_MEMORY_NFS_SERVER")
	if clientA == "" && clientB == "" && server == "" {
		t.Skip("requires two independently cached NFS mounts and their server backing directory")
	}
	if clientA == "" || clientB == "" || server == "" {
		t.Fatal("set OMNARA_TEST_MEMORY_NFS_A, OMNARA_TEST_MEMORY_NFS_B, and OMNARA_TEST_MEMORY_NFS_SERVER")
	}
	for _, operation := range []string{"open", "store-cleanup", "project-cleanup", "org-cleanup"} {
		t.Run(operation, func(t *testing.T) {
			a, err := OpenFilesystem(clientA)
			require.NoError(t, err)
			defer func() { _ = a.Close() }()
			b, err := OpenFilesystem(clientB)
			require.NoError(t, err)
			defer func() { _ = b.Close() }()
			orgID, projectID := uuid.New(), uuid.New()
			ref, err := NewStoreRef(orgID, projectID, uuid.New(), "notes")
			require.NoError(t, err)
			if _, err = b.OpenStore(ref); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("prime missing: %v", err)
			}
			staged, err := a.Stage(ref, []byte("first writer"))
			require.NoError(t, err)
			lock, err := a.Lock(t.Context(), ref)
			require.NoError(t, err)
			defer func() { _ = lock.Close() }()
			if err = a.Publish(t.Context(), ref, nil, "note.md", staged); err != nil {
				t.Fatal(err)
			}
			require.NoError(t, lock.Close())
			switch operation {
			case "open":
				stagedB, stageErr := b.Stage(ref, []byte("second writer"))
				require.NoError(t, stageErr)
				defer func() { _ = b.Discard(stagedB) }()
				lockB, lockErr := b.Lock(t.Context(), ref)
				require.NoError(t, lockErr)
				defer func() { _ = lockB.Close() }()
				root, openErr := b.OpenStore(ref)
				require.NoError(t, openErr, "missed published file while holding store lock")
				defer func() { _ = root.Close() }()
				body, readErr := Read(root, "note.md")
				require.NoError(t, readErr, "read %q", body)
				require.Equal(t, "first writer", string(body), "read %q", body)
				return
			case "store-cleanup":
				err = b.RemoveStore(ref)
			case "project-cleanup":
				err = b.RemoveScope(orgID, &projectID)
			case "org-cleanup":
				err = b.RemoveScope(orgID, nil)
			}
			require.NoError(t, err)
			_, err = os.Stat(filepath.Join(server, ref.path, "note.md"))
			require.ErrorIs(t, err, fs.ErrNotExist, "cleanup left old contents on server: %v", err)
		})
	}
}

func TestOpenUnpreparedFilesystem(t *testing.T) {
	dir := filepath.Join(testfs.TempDir(t), "memory")
	files, err := OpenUnpreparedFilesystem(dir)
	require.NoError(t, err)
	defer func() { _ = files.Close() }()
	require.ErrorIs(t, files.CheckPrepared(), fs.ErrNotExist, "unprepared directory check")
	discarded, err := files.DiscardStagedBefore(t.Context(), time.Now())
	require.NoError(t, err, "discarded")
	require.Equal(t, 0, discarded, "discarded")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err, "unprepared directory entries")
	require.Len(t, entries, 0, "unprepared directory entries")
	prepared, err := OpenFilesystem(dir)
	require.NoError(t, err)
	defer func() { _ = prepared.Close() }()
	require.NoError(t, files.CheckPrepared())
}

func TestDiscardStagedFile(t *testing.T) {
	files, err := OpenFilesystem(testfs.TempDir(t))
	require.NoError(t, err)
	defer func() { _ = files.Close() }()
	ref := testStoreRef(t, "notes")
	staged, err := files.Stage(ref, []byte("pending"))
	require.NoError(t, err)
	require.Error(t, files.Discard(ref.staging), "discard nonempty directory succeeded")
	require.NoError(t, files.RemoveStore(ref))
	replacement, err := files.Stage(testStoreRef(t, "notes"), []byte("replacement"))
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, files.Discard(staged))
	}
	_, err = files.root.Stat(staged)
	require.ErrorIs(t, err, fs.ErrNotExist, "staged file remains")
	content, err := files.root.ReadFile(replacement)
	require.NoError(t, err, "late discard affected replacement upload: %q", content)
	require.Equal(t, "replacement", string(content), "late discard affected replacement upload: %q", content)
	require.NoError(t, files.Discard(replacement))
	_, err = files.root.Stat(replacement)
	require.ErrorIs(t, err, fs.ErrNotExist, "replacement staged file remains")
}

func TestDiscardStagedBefore(t *testing.T) {
	dir := testfs.TempDir(t)
	files, err := OpenFilesystem(dir)
	require.NoError(t, err)
	defer func() { _ = files.Close() }()
	stale, err := files.Stage(testStoreRef(t, "notes"), []byte("abandoned"))
	require.NoError(t, err)
	fresh, err := files.Stage(testStoreRef(t, "plans"), []byte("pending"))
	require.NoError(t, err)
	past := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(dir, stale), past, past))
	for _, want := range []int{1, 0} {
		discarded, err := files.DiscardStagedBefore(t.Context(), time.Now().Add(-time.Hour))
		require.NoError(t, err, "discarded")
		require.Equal(t, want, discarded, "discarded")
	}
	_, err = files.root.Stat(stale)
	require.ErrorIs(t, err, fs.ErrNotExist, "stale staged file remains")
	_, err = files.root.Stat(fresh)
	require.NoError(t, err, "fresh staged file was discarded")
}

func TestDiscardStagedBeforeRejectsSymlinkedStaging(t *testing.T) {
	dir := testfs.TempDir(t)
	files, err := OpenFilesystem(dir)
	require.NoError(t, err)
	defer func() { _ = files.Close() }()
	ref := testStoreRef(t, "notes")
	staged, err := files.Stage(ref, []byte("content"))
	require.NoError(t, err)
	require.NoError(t, files.Publish(t.Context(), ref, nil, "note.md", staged))
	note := filepath.Join(dir, ref.path, "note.md")
	past := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(note, past, past))
	require.NoError(t, os.RemoveAll(filepath.Join(dir, stagingDir)))
	require.NoError(t, os.Symlink(".", filepath.Join(dir, stagingDir)))
	discarded, err := files.DiscardStagedBefore(t.Context(), time.Now().Add(-time.Hour))
	require.ErrorIs(t, err, storeerr.ErrConflict, "discarded")
	require.Equal(t, 0, discarded, "discarded")
	_, err = os.Stat(note)
	require.NoError(t, err, "discard followed a symlink")
}

func TestRemoveStoreContinuesAfterFailure(t *testing.T) {
	files, err := OpenFilesystem(testfs.TempDir(t))
	require.NoError(t, err)
	defer func() { _ = files.Close() }()
	ref := testStoreRef(t, "notes")
	staged, err := files.Stage(ref, []byte("published"))
	require.NoError(t, err)
	require.NoError(t, files.Publish(t.Context(), ref, nil, "note.txt", staged))
	_, err = files.Stage(ref, []byte("pending"))
	require.NoError(t, err)
	lock, err := files.Lock(t.Context(), ref)
	require.NoError(t, err)
	require.NoError(t, lock.Close())
	release, wantError := blockStoreRemoval(t, files, ref)
	defer release()
	require.ErrorIs(t, files.RemoveStore(ref), wantError, "expected blocked content cleanup")
	if content, err := files.root.ReadFile(ref.path + "/note.txt"); err != nil || string(content) != "published" {
		t.Fatalf("blocked file changed: %q, %v", content, err)
	}
	for _, name := range []string{ref.staging, locksDir + "/" + ref.path} {
		_, err := files.root.Stat(name)
		require.ErrorIs(t, err, fs.ErrNotExist, "cleanup skipped %s", name)
	}
	release()
	require.NoError(t, files.RemoveStore(ref), "retry blocked removal")
	for _, name := range []string{ref.path, ref.staging, locksDir + "/" + ref.path} {
		_, err := files.root.Stat(name)
		require.ErrorIs(t, err, fs.ErrNotExist, "retry left %s", name)
	}
}
