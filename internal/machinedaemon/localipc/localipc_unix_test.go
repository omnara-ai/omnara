//go:build !windows

package localipc

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSocketPathHashesBeforeDarwinLimit(t *testing.T) {
	endpoint := filepath.Join(t.TempDir(), "0123456789", "0123456789", "0123456789", "0123456789", "0123456789",
		"0123456789", "runner.sock")
	require.Greater(t, len(endpoint), maxDirectUnixSocketPath, "test endpoint length")
	got := socketPath(endpoint)
	require.NotEqual(t, endpoint, got, "socketPath did not hash endpoint length %d", len(endpoint))
	require.LessOrEqual(t, len(got), maxUnixSocketPath, "hashed socket path length")
	require.NotEqual(t, os.TempDir(), filepath.Dir(got), "hashed socket path parent")
}

func TestLongSocketPathSecuresPerUserParent(t *testing.T) {
	// Use a short root so path hashing fits macOS's socket limit.
	root, err := os.MkdirTemp("/tmp", "oi-") //nolint:usetesting // see above
	require.NoError(t, err, "mkdir temp root")
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	oldRoot := unixSocketRoot
	unixSocketRoot = root
	t.Cleanup(func() { unixSocketRoot = oldRoot })

	userRoot := filepath.Join(root, "omnara-"+strconv.Itoa(os.Getuid()))
	require.NoError(t, os.Mkdir(userRoot, 0o777), "mkdir user root")
	endpoint := filepath.Join(root, "this", "is", "a", "very", "long", "endpoint", "path", "that", "exceeds", "the",
		"usual", "unix", "domain", "socket", "limit", "runner.sock")
	listener, err := Listen(context.Background(), endpoint)
	require.NoError(t, err, "listen long endpoint")
	_ = listener.Close()
	t.Cleanup(func() { _ = Cleanup(endpoint) })

	info, err := os.Stat(userRoot)
	require.NoError(t, err, "stat user root")
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("user root perms = %v, want 0700", info.Mode().Perm())
	}
}

func TestLocalIPCRejectsSymlinkParent(t *testing.T) {
	root := filepath.Join("/tmp", "omnara-ipc-symlink-"+time.Now().Format("150405000000000"))
	require.NoError(t, os.Mkdir(root, 0o700), "mkdir root")
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	target := filepath.Join(root, "target")
	require.NoError(t, os.Mkdir(target, 0o700), "mkdir target")
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	listener, err := Listen(context.Background(), filepath.Join(link, "runner.sock"))
	if err == nil {
		_ = listener.Close()
		t.Fatal("expected symlink parent to be rejected")
	}
}
