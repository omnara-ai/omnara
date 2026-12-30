package webpdf

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestPDFChildCPULimit(t *testing.T) {
	mode := os.Args[len(os.Args)-1]
	if mode != "pdf-cpu-signal" && mode != "pdf-hard-kill" {
		for arg, want := range map[string]error{"pdf-cpu-signal": ErrProcessingLimit, "pdf-hard-kill": ErrTerminated} {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPDFChildCPULimit$", "--", arg)
			output, err := cmd.CombinedOutput()
			require.NoError(t, ctx.Err())
			cancel()
			require.ErrorIs(t, childError(err), want, "%s", output)
		}
		return
	}
	var inherited, actual unix.Rlimit
	require.NoError(t, unix.Getrlimit(unix.RLIMIT_CPU, &inherited))
	sig := unix.SIGXCPU
	if mode == "pdf-hard-kill" {
		inherited.Cur = min(inherited.Cur, 8)
		inherited.Max = min(inherited.Max, 10)
		require.NoError(t, unix.Setrlimit(unix.RLIMIT_CPU, &inherited))
		sig = unix.SIGKILL
	}
	require.NoError(t, limitProcess())
	require.NoError(t, unix.Getrlimit(unix.RLIMIT_CPU, &actual))
	require.Equal(t, min(inherited.Cur, maxCPUSeconds), actual.Cur)
	require.Equal(t, min(inherited.Max, maxCPUSeconds+1), actual.Max)
	require.NoError(t, unix.Kill(os.Getpid(), sig))
	select {}
}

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
