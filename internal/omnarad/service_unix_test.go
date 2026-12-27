//go:build darwin || linux

package omnarad

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type cancelWriter struct {
	strings.Builder
	cancel context.CancelFunc
}

func (w *cancelWriter) Write(body []byte) (int, error) {
	w.cancel()
	return w.Builder.Write(body)
}

func TestEnsureServiceLogRejectsSymlink(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	logDir := filepath.Join(home, "logs", "daemon")
	require.NoError(t, os.MkdirAll(logDir, 0o700), "create log directory")
	target := filepath.Join(t.TempDir(), "target.log")
	require.NoError(t, os.WriteFile(target, nil, 0o600), "create target log")
	if err := os.Symlink(target, filepath.Join(logDir, "daemon.log")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := ensureServiceLog(home); err == nil || !strings.Contains(err.Error(), "not a symlink") {
		t.Fatalf("ensure service log error = %v", err)
	}
}

func TestCreateOwnedDirectoryAllPreservesExistingMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "service")
	require.NoError(t, os.Mkdir(path, 0o755), "create service directory")
	require.NoError(t, createOwnedDirectoryAll(path, 0o700), "validate service directory")
	info, err := os.Stat(path)
	require.NoError(t, err, "stat service directory")
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("service directory mode = %o, want 755", got)
	}
}

func writeTestExecutable(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(body), 0o700), "write executable %s", path)
	require.NoError(t, os.Chmod(path, 0o700), "chmod executable %s", path)
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	require.NoError(t, err, "read %s", path)
	return string(body)
}

func shellTestQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}
