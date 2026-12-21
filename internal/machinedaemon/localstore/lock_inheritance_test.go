package localstore

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestChildLockInheritanceHasNoOwnershipGap(t *testing.T) {
	const stageEnv = "OMNARA_CHILD_LOCK_TEST_STAGE"
	const pathEnv = "OMNARA_CHILD_LOCK_TEST_PATH"
	const fdEnv = "OMNARA_CHILD_LOCK_TEST_FD"
	if os.Getenv(stageEnv) == "child" {
		fd, err := strconv.Atoi(os.Getenv(fdEnv))
		require.NoError(t, err)
		_, err = os.Stdout.Write([]byte("R"))
		require.NoError(t, err)
		proceed := make([]byte, 1)
		_, err = io.ReadFull(os.Stdin, proceed)
		require.NoError(t, err)
		lock, err := AdoptLock(os.Getenv(pathEnv), fd)
		require.NoError(t, err)
		defer func() { _ = lock.Release() }()
		_, err = os.Stdout.Write([]byte("A"))
		require.NoError(t, err)
		_, err = io.ReadFull(os.Stdin, proceed)
		require.ErrorIs(t, err, io.EOF, "parent did not release child lock test")
		return
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "lifetime.lock")
	lock, err := TryAcquireLock(path)
	require.NoError(t, err, "acquire parent lock")
	command := exec.Command(os.Args[0], "-test.run=^TestChildLockInheritanceHasNoOwnershipGap$")
	fd, restoreInheritance, err := lock.PrepareChildInheritance(command)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("prepare child lock inheritance: %v", err)
	}
	command.Env = append(os.Environ(), stageEnv+"=child", pathEnv+"="+path, fdEnv+"="+strconv.Itoa(fd))
	childStdin, err := command.StdinPipe()
	if err != nil {
		_ = lock.Release()
		t.Fatalf("open child stdin: %v", err)
	}
	childStdout, err := command.StdoutPipe()
	if err != nil {
		_ = lock.Release()
		t.Fatalf("open child stdout: %v", err)
	}
	startErr := func() error {
		defer restoreInheritance()
		return command.Start()
	}()
	if startErr != nil {
		_ = lock.Release()
		t.Fatalf("start child lock helper: %v", startErr)
	}
	childDone := make(chan struct{})
	var childErr error
	go func() {
		childErr = command.Wait()
		close(childDone)
	}()
	t.Cleanup(func() {
		_ = childStdin.Close()
		_ = command.Process.Kill()
		select {
		case <-childDone:
		case <-time.After(5 * time.Second):
		}
	})
	childSignal := func(what string) byte {
		signal := make([]byte, 1)
		if _, err := io.ReadFull(childStdout, signal); err != nil {
			select {
			case <-childDone:
				t.Fatalf("child exited before %s: read=%v wait=%v", what, err, childErr)
			default:
			}
			t.Fatalf("read child %s signal: %v", what, err)
		}
		return signal[0]
	}
	require.NoError(t, lock.RelinquishInherited(), "relinquish parent lock copy")

	require.Equal(t, byte('R'), childSignal("pre-adoption readiness"), "pre-adoption readiness signal")
	contender, err := TryAcquireLock(path)
	if contender != nil {
		_ = contender.Release()
	}
	require.ErrorIs(t, err, ErrLockHeld, "lock during pre-adoption child delay = %v, want ErrLockHeld", err)

	_, err = childStdin.Write([]byte("G"))
	require.NoError(t, err, "release child adoption")
	require.Equal(t, byte('A'), childSignal("lock adoption"), "lock adoption signal")
	require.NoError(t, childStdin.Close(), "release child lock helper")
	<-childDone
	require.NoError(t, childErr, "child lock helper")
	reacquired, err := TryAcquireLock(path)
	require.NoError(t, err, "reacquire lock after child exit")
	require.NoError(t, reacquired.Release(), "release reacquired lock")
}
