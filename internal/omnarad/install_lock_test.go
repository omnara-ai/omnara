package omnarad

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestInstallLockSerializesAndReleases(t *testing.T) {
	home := t.TempDir()
	lock, err := acquireInstallLock(context.Background(), home)
	require.NoError(t, err, "acquire install lock")
	info, err := os.Stat(filepath.Join(home, installLockFileName))
	require.NoError(t, err, "stat install lock")
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("install lock mode = %v, want private regular file", info.Mode())
	}
	if _, acquired, err := tryAcquireInstallLock(home); err != nil || acquired {
		t.Fatalf("contended try acquire = acquired %t error %v", acquired, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = acquireInstallLock(ctx, home)
	require.ErrorIs(t, err, context.DeadlineExceeded, "contended install lock error")
	require.NoError(t, lock.Release(), "release install lock")
	lock, err = acquireInstallLock(context.Background(), home)
	require.NoError(t, err, "reacquire install lock")
	require.NoError(t, lock.Release(), "release reacquired install lock")
}

func TestInstallLockDoesNotCreateMissingHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "missing-home")
	if lock, acquired, err := tryAcquireInstallLock(home); lock != nil || acquired || err == nil {
		t.Fatalf("try acquire = lock %v acquired %t error %v", lock, acquired, err)
	}
	_, err := os.Lstat(home)
	require.ErrorIs(t, err, os.ErrNotExist, "missing home was recreated: %v", err)
}
