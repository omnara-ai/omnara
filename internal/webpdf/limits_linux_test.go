package webpdf

import (
	"os"
	"os/exec"
	"runtime"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestPDFProcessFilter(t *testing.T) {
	if !slices.Contains(os.Args, "--") {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPDFProcessFilter$", "--")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}
	ready, start := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		close(ready)
		<-start
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
		if err == nil {
			_ = unix.Close(fd)
		}
		result <- err
	}()
	<-ready
	err := limitProcess()
	close(start)
	require.NoError(t, err)
	require.ErrorIs(t, <-result, unix.EPERM)
}
