package omnarad

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/omnara-ai/omnara/internal/blobstore"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/stretchr/testify/require"
)

func TestFileTransferDownloadSupportsAbsoluteRelativeAndHomePaths(t *testing.T) {
	processID := fileTransferTestPublicID(t, publicid.KindProcess)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet ||
			r.URL.Path != "/api/v1/daemon/processes/"+processID+"/file" {
			t.Errorf("unexpected download request: %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("Authorization") != "Bearer token-a" ||
			r.Header.Get("Accept") != "application/octet-stream" {
			t.Errorf("unexpected download headers: %+v", r.Header)
		}
		w.Header().Set("X-Omnara-File-Digest", blobstore.ContentDigest([]byte("artifact bytes")))
		_, _ = io.WriteString(w, "artifact bytes")
	}))
	defer server.Close()
	connection := testFileTransferConnection(server.URL)

	absoluteDir := t.TempDir()
	absolutePath := filepath.Join(absoluteDir, "absolute.txt")
	longPath := filepath.Join(absoluteDir, strings.Repeat("a", 240))
	workingDirectory, err := os.Getwd()
	require.NoError(t, err, "get working directory")
	relativeDir := t.TempDir()
	relativePath, err := filepath.Rel(workingDirectory, filepath.Join(relativeDir, "relative.txt"))
	require.NoError(t, err, "build relative path")
	home := t.TempDir()
	t.Setenv("HOME", home)
	homePath := filepath.Join(home, "home.txt")

	tests := []struct {
		name string
		path string
		full string
	}{
		{name: "absolute", path: absolutePath, full: absolutePath},
		{name: "long basename", path: longPath, full: longPath},
		{name: "relative", path: relativePath, full: filepath.Join(relativeDir, "relative.txt")},
		{name: "home", path: "~/home.txt", full: homePath},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(test.full, []byte("old bytes"), 0o600), "write destination")
			require.NoError(t, os.Chmod(test.full, 0o640), "chmod destination")
			err := runFileTransfer(context.Background(), processcmd.FileTransferDownload, processID, test.path,
				connection, io.Discard)
			require.NoError(t, err, "download artifact")
			content, err := os.ReadFile(test.full)
			require.NoError(t, err, "read destination")
			require.Equal(t, "artifact bytes", string(content), "destination = %q", content)
			info, err := os.Stat(test.full)
			require.NoError(t, err, "stat destination")
			if got := info.Mode().Perm(); got != 0o640 {
				t.Fatalf("destination permissions = %v", got)
			}
		})
	}
}

func TestFileTransferDownloadAcceptsSizeLimit(t *testing.T) {
	processID := fileTransferTestPublicID(t, publicid.KindProcess)
	content := strings.Repeat("x", daemonprotocol.MaxFileDownloadBytes)
	digest := blobstore.ContentDigest([]byte(content))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Omnara-File-Digest", digest)
		_, _ = io.WriteString(w, content)
	}))
	defer server.Close()
	connection := testFileTransferConnection(server.URL)
	destination := filepath.Join(t.TempDir(), "large-artifact.txt")
	err := runFileTransfer(context.Background(), processcmd.FileTransferDownload, processID, destination, connection,
		io.Discard)
	require.NoError(t, err, "download at size limit")
	info, err := os.Stat(destination)
	require.NoError(t, err)
	require.Equal(t, int64(len(content)), info.Size(), "downloaded size want %d", len(content))
}

func TestFileTransferDownloadPreservesDestinationOnFailures(t *testing.T) {
	processID := fileTransferTestPublicID(t, publicid.KindProcess)
	destinationDir := t.TempDir()
	destination := filepath.Join(destinationDir, "artifact.bin")
	require.NoError(t, os.WriteFile(destination, []byte("existing bytes"), 0o600), "write destination")

	var followed atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		followed.Store(true)
	}))
	defer target.Close()
	tests := []struct {
		name    string
		handler http.HandlerFunc
		want    string
	}{
		{
			name: "error response",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			},
			want: "unavailable",
		},
		{
			name: "redirect",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
			},
			want: "Temporary Redirect",
		},
		{
			name: "truncated response",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Omnara-File-Digest", blobstore.ContentDigest([]byte("short")))
				w.Header().Set("Content-Length", "100")
				_, _ = io.WriteString(w, "short")
			},
			want: "write file",
		},
		{
			name: "oversized response",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				content := strings.Repeat("x", daemonprotocol.MaxFileDownloadBytes+1)
				w.Header().Set("X-Omnara-File-Digest", blobstore.ContentDigest([]byte(content)))
				_, _ = io.WriteString(w, content)
			},
			want: "exceeds the size limit",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(test.handler)
			defer server.Close()
			connection := testFileTransferConnection(server.URL)
			err := runFileTransfer(context.Background(), processcmd.FileTransferDownload, processID, destination,
				connection, io.Discard)
			require.Error(t, err, "error")
			require.Contains(t, err.Error(), test.want, "error")
			content, readErr := os.ReadFile(destination)
			require.NoError(t, readErr, "destination = %q", content)
			require.Equal(t, "existing bytes", string(content), "destination = %q", content)
			matches, globErr := filepath.Glob(filepath.Join(destinationDir, ".omnara-file-*"))
			require.NoError(t, globErr, "temporary files")
			require.Len(t, matches, 0, "temporary files")
		})
	}
	require.False(t, followed.Load(), "artifact download followed redirect")
}

func TestFileTransferDownloadDoesNotCreateParentDirectory(t *testing.T) {
	processID := fileTransferTestPublicID(t, publicid.KindProcess)
	var requested atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requested.Store(true)
		_, _ = io.WriteString(w, "artifact bytes")
	}))
	defer server.Close()
	connection := testFileTransferConnection(server.URL)
	destination := filepath.Join(t.TempDir(), "missing", "artifact.bin")
	err := runFileTransfer(context.Background(), processcmd.FileTransferDownload, processID, destination, connection,
		io.Discard)
	require.Error(t, err, "error")
	require.Contains(t, err.Error(), "create temporary file", "error")
	_, err = os.Stat(filepath.Dir(destination))
	require.True(t, os.IsNotExist(err), "parent directory was created: %v", err)
	require.False(t, requested.Load(), "artifact was requested before validating the destination")
}
