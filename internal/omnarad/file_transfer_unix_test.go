//go:build !windows

package omnarad

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/omnara-ai/omnara/internal/machinedaemon"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/stretchr/testify/require"
)

func TestFileTransferUploadRejectsFIFOWithoutBlocking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "artifact.fifo")
	require.NoError(t, syscall.Mkfifo(path, 0o600), "create fifo")
	err := runFileTransfer(context.Background(), processcmd.FileTransferUpload,
		fileTransferTestPublicID(t, publicid.KindProcess), path, machinedaemon.FileTransferConnection{}, io.Discard)
	require.Error(t, err, "fifo error")
	require.Contains(t, err.Error(), "regular file", "fifo error")
	_, err = os.Stat(path)
	require.NoError(t, err, "stat fifo")
}
