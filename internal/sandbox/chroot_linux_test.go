package sandbox

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestChrootSandboxWithoutPrivileges(t *testing.T) {
	index := slices.Index(os.Args, "--")
	if index < 0 {
		return
	}
	runtime.LockOSThread()
	require.NoError(t, unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0))
	args := os.Args[index+1:]
	require.NoError(t, unix.Exec(args[0], args, os.Environ()))
}

func TestChrootSandboxConfinement(t *testing.T) {
	launcher := os.Getenv("OMNARA_TEST_CHROOT_SANDBOX")
	if launcher == "" {
		t.Skip("run with the installed chroot sandbox in test-worker-image")
	}
	require.NotEqual(t, 0, os.Getuid(), "confinement must be tested from a non-root parent")
	for _, test := range []struct {
		name, script, input, want, diagnostic string
	}{
		{name: "edit", script: "s/foo/bar/", input: "foo\n", want: "bar\n"},
		{name: "unicode", script: "s/./x/g", input: "é", want: "x"},
		{
			name: "unicode replacements", script: `s/[éè]/e/g; s/[“”]/"/g; s/[—–]/-/g`,
			input: "café “hi” — ok", want: `cafe "hi" - ok`,
		},
		{name: "empty", script: "s/foo/bar/"},
		{name: "execution", script: "e id", input: "x", diagnostic: "disabled in sandbox mode"},
		{name: "read", script: "r /etc/passwd", input: "x", diagnostic: "disabled in sandbox mode"},
		{name: "write", script: "w /tmp/out", input: "x", diagnostic: "disabled in sandbox mode"},
		{name: "argument is script", script: "--help", diagnostic: "unknown command"},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := exec.CommandContext(t.Context(), launcher, test.script)
			command.Stdin = strings.NewReader(test.input)
			output, err := command.CombinedOutput()
			if test.diagnostic != "" {
				require.Error(t, err, "expected rejection: %q", output)
				require.Contains(t, string(output), test.diagnostic, "expected rejection: %q", output)
			} else if err != nil || string(output) != test.want {
				t.Fatalf("output = %q, error = %v; want %q", output, err, test.want)
			}
		})
	}
	t.Run("long scripts", func(t *testing.T) {
		for i := range 20 {
			command := exec.CommandContext(t.Context(), launcher, "s/foo/bar/;#"+strings.Repeat("x", 3000*i))
			command.Stdin = strings.NewReader("foo\n")
			output, err := command.CombinedOutput()
			require.NoError(t, err, "script launch %d: %s", i, output)
			require.Equal(t, "bar\n", string(output), "script launch %d: %s", i, output)
		}
	})
	t.Run("extra argument", func(t *testing.T) {
		command := exec.CommandContext(t.Context(), launcher, "", "/etc/passwd")
		if output, err := command.CombinedOutput(); err == nil || !strings.Contains(string(output), "one script argument") {
			t.Fatalf("accepted extra argument: %q, %v", output, err)
		}
	})
	t.Run("privilege required", func(t *testing.T) {
		command := exec.CommandContext(t.Context(), os.Args[0],
			"-test.run=^TestChrootSandboxWithoutPrivileges$", "--", launcher, "s/foo/bar/")
		command.Stdin = strings.NewReader("foo")
		output, err := command.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != SetupFailureExitCode ||
			!strings.Contains(string(output), "chroot") || strings.Contains(string(output), "bar") {
			t.Fatalf("did not fail closed: %q, %v", output, err)
		}
	})
	t.Run("process boundary and cancellation", func(t *testing.T) {
		outside, err := os.CreateTemp(t.TempDir(), "outside")
		require.NoError(t, err)
		defer func() { _ = outside.Close() }()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, launcher, ":a;ba")
		command.Stdin = strings.NewReader("x\n")
		command.ExtraFiles = []*os.File{outside}
		require.NoError(t, command.Start())
		t.Cleanup(func() {
			if command.ProcessState == nil {
				cancel()
				_ = command.Wait()
			}
		})
		proc := filepath.Join("/proc", strconv.Itoa(command.Process.Pid))
		var status []byte
		for {
			status, err = os.ReadFile(filepath.Join(proc, "status"))
			require.NoError(t, err)
			if strings.HasPrefix(string(status), "Name:\tsed\n") {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("sed did not start: %s", status)
			case <-time.After(10 * time.Millisecond):
			}
		}
		for _, field := range []string{"CapInh", "CapPrm", "CapEff", "CapAmb"} {
			require.Contains(t, string(status), field+":\t0000000000000000\n", "retained capabilities: %s", status)
		}
		require.Contains(t, string(status), "NoNewPrivs:\t1\n", "no_new_privs missing: %s", status)
		limits, err := os.ReadFile(filepath.Join(proc, "limits"))
		require.NoError(t, err)
		lines := strings.Split(string(limits), "\n")
		index := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, "Max data size") })
		require.GreaterOrEqual(t, index, 0, "data limit missing: %s", limits)
		limit := strconv.Itoa(scriptMemoryLimitBytes)
		if fields := strings.Fields(lines[index]); len(fields) != 6 || fields[3] != limit || fields[4] != limit {
			t.Fatalf("script memory limit changed: %s", lines[index])
		}
		root, err := os.Readlink(filepath.Join(proc, "root"))
		require.NoError(t, err, "root")
		require.Equal(t, chrootDir, root, "root")
		cwd, err := os.Readlink(filepath.Join(proc, "cwd"))
		require.NoError(t, err, "working directory")
		require.Equal(t, root, cwd, "working directory")
		for _, path := range []string{outside.Name(), "/proc"} {
			_, err := os.Stat(filepath.Join(proc, "root") + path)
			require.ErrorIs(t, err, fs.ErrNotExist, "unexpected path in jail %q", path)
		}
		fds, err := os.ReadDir(filepath.Join(proc, "fd"))
		require.NoError(t, err)
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(proc, "fd", fd.Name()))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			if target == outside.Name() {
				t.Fatalf("inherited descriptor %s retained access to %s", fd.Name(), target)
			}
		}
		cancel()
		if err := command.Wait(); err == nil || command.ProcessState == nil || command.ProcessState.Success() {
			t.Fatalf("cancellation failed: %v", err)
		}
	})
}
