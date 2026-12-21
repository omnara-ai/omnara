package sandbox

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	seccomp "github.com/elastic/go-seccomp-bpf"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestSandboxWithoutLandlock(t *testing.T) {
	index := slices.Index(os.Args, "--")
	if index < 0 {
		return
	}
	runtime.LockOSThread()
	require.NoError(t, seccomp.LoadFilter(seccomp.Filter{NoNewPrivs: true, Policy: seccomp.Policy{
		DefaultAction: seccomp.ActionAllow,
		Syscalls:      []seccomp.SyscallGroup{{Names: []string{"landlock_create_ruleset"}, Action: seccomp.ActionErrno}},
	}}))
	args := os.Args[index+1:]
	if err := unix.Exec(args[0], args, os.Environ()); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func sandboxLauncher(t *testing.T) string {
	t.Helper()
	launcher := os.Getenv("OMNARA_TEST_SANDBOX")
	if launcher == "" {
		launcher = filepath.Join(t.TempDir(), "omnara-sandbox")
		build := exec.CommandContext(t.Context(), "go", "build", "-o", launcher, "../../cmd/sandbox")
		output, err := build.CombinedOutput()
		require.NoError(t, err, "build sandbox launcher: %s", output)
	}
	return launcher
}

func TestSandboxSeccomp(t *testing.T) {
	launcher := sandboxLauncher(t)
	probe := filepath.Join(t.TempDir(), "seccomp-probe")
	if compiled := os.Getenv("OMNARA_TEST_SECCOMP_PROBE"); compiled != "" {
		content, err := os.ReadFile(compiled)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(probe, content, 0700))
	} else {
		build := exec.CommandContext(t.Context(), "cc", "-Wall", "-Wextra", "-Werror",
			"-o", probe, "testdata/seccomp_probe.c")
		output, err := build.CombinedOutput()
		require.NoError(t, err, "build seccomp probe: %s", output)
	}
	for _, mode := range []string{"unrestricted", "confined"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "allowed.txt")
			const content = "preserved"
			require.NoError(t, os.WriteFile(path, []byte(content), 0600))
			root, err := os.Open(dir)
			require.NoError(t, err)
			defer func() { _ = root.Close() }()
			writable, err := os.OpenFile(path, os.O_RDWR, 0)
			require.NoError(t, err)
			defer func() { _ = writable.Close() }()
			args := []string{mode, path, "5"}
			command := exec.CommandContext(t.Context(), probe, args...)
			if mode == "confined" {
				command = exec.CommandContext(t.Context(), launcher, append([]string{"1", probe}, args...)...)
			}
			command.ExtraFiles = []*os.File{root, root, writable}
			output, err := command.CombinedOutput()
			require.NoError(t, err, "seccomp probe: %s", output)
			if mode == "confined" {
				got, err := os.ReadFile(path)
				require.NoError(t, err, "file changed: %q", got)
				require.Equal(t, content, string(got), "file changed: %q", got)
			}
		})
	}
}

func TestSandboxArtifactConfinement(t *testing.T) {
	launcher := sandboxLauncher(t)
	rg, err := exec.LookPath("rg")
	require.NoError(t, err)
	const content = "TARGET\nEND\n"
	private := filepath.Join(t.TempDir(), "private.txt")
	require.NoError(t, os.WriteFile(private, []byte(content), 0600))
	large := bytes.Repeat([]byte("padding\n"), daemonprotocol.MaxFileDownloadBytes/8)
	copy(large[len(large)-len(content):], content)
	for _, test := range []struct {
		name, operand string
		content       []byte
		deny          bool
	}{
		{name: "stdin", operand: "-", content: []byte(content)},
		{name: "48 MiB multiline", operand: "-", content: large},
		{name: "filesystem denied", operand: private, deny: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := exec.CommandContext(t.Context(), launcher, "0", rg, "--no-config", "--no-mmap", "--threads", "1",
				"--json", "--encoding", "none", "-U", "-e", `TARGET\nEND`, "--", test.operand)
			command.Stdin = bytes.NewReader(test.content)
			output, err := command.CombinedOutput()
			if test.deny {
				require.Error(t, err, "filesystem access was not denied: %s", output)
				require.Contains(t, string(output), "Permission denied", "filesystem access was not denied: %s", output)
				require.NotContains(t, string(output), `"type":"match"`, "filesystem access was not denied: %s", output)
			} else if err != nil || strings.Count(string(output), `"type":"match"`) != 1 {
				t.Fatalf("stdin search failed: %s, %v", output, err)
			}
		})
	}
	t.Run("confinement required", func(t *testing.T) {
		command := exec.CommandContext(t.Context(), os.Args[0],
			"-test.run=^TestSandboxWithoutLandlock$", "--", launcher, "0", rg, "-e", "TARGET", "--", "-")
		command.Stdin = strings.NewReader(content)
		output, err := command.CombinedOutput()
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit, "did not fail closed: %s", output)
		require.Equal(t, SetupFailureExitCode, exit.ExitCode(), "did not fail closed: %s", output)
		require.Contains(t, string(output), "missing kernel Landlock support", "did not fail closed: %s", output)
		require.NotContains(t, string(output), "TARGET", "did not fail closed: %s", output)
	})
}

func TestSandboxConfinement(t *testing.T) {
	launcher := sandboxLauncher(t)
	rg, err := exec.LookPath("rg")
	require.NoError(t, err)
	base := t.TempDir()
	for _, name := range []string{"allowed/first.md", "allowed/nested/second.md", "second/other.md", "private/secret.md"} {
		path := filepath.Join(base, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, []byte("TARGET "+name+"\n"), 0600))
	}
	require.NoError(t, os.Symlink("../private", filepath.Join(base, "allowed", "escape")))
	root, err := os.Open(filepath.Join(base, "allowed"))
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	second, err := os.Open(filepath.Join(base, "second"))
	require.NoError(t, err)
	defer func() { _ = second.Close() }()
	viewPath := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(viewPath, "memory"), 0700))
	for i, name := range []string{"allowed", "second"} {
		require.NoError(t, os.Symlink(fmt.Sprintf("/proc/self/fd/%d", i+4), filepath.Join(viewPath, "memory", name)))
	}
	view, err := os.Open(viewPath)
	require.NoError(t, err)
	defer func() { _ = view.Close() }()
	for _, test := range []struct {
		name string
		args []string
		deny bool
	}{
		{"multiple stores", []string{"--json", "-e", "TARGET", "memory/allowed", "memory/second"}, false},
		{"parent traversal", []string{"--json", "-e", "TARGET", "memory/allowed/../private"}, true},
		{"absolute path", []string{"--json", "-e", "TARGET", filepath.Join(base, "private/secret.md")}, true},
		{"outward symlink", []string{"--json", "--follow", "-e", "TARGET", "memory/allowed/escape"}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := []string{"2", rg,
				"--no-config", "--no-mmap", "--threads", "1", "--hidden", "--no-ignore"}
			command := exec.CommandContext(t.Context(), launcher, append(args, test.args...)...)
			command.ExtraFiles = []*os.File{view, root, second}
			command.Env = []string{"LANG=C.UTF-8"}
			output, err := command.CombinedOutput()
			if test.deny {
				require.Error(t, err, "access was not denied: %s", output)
				require.Contains(t, string(output), "Permission denied", "access was not denied: %s", output)
				require.NotContains(t, string(output), "TARGET private", "access was not denied: %s", output)
			} else if err != nil ||
				strings.Count(string(output), `"type":"match"`) != 3 {
				t.Fatalf("whole-store search failed: %s, %v", output, err)
			}
		})
	}
	t.Run("pinned directory", func(t *testing.T) {
		require.NoError(t, os.Rename(filepath.Join(base, "allowed"), filepath.Join(base, "moved")))
		require.NoError(t, os.Mkdir(filepath.Join(base, "allowed"), 0700))
		require.NoError(t, os.WriteFile(filepath.Join(base, "allowed", "secret.md"), []byte("TARGET REPLACEMENT\n"),
			0600))
		command := exec.CommandContext(t.Context(), launcher, "2", rg,
			"--json", "--no-config", "--no-mmap", "--threads", "1", "-e", "TARGET", "memory/allowed", "memory/second")
		command.ExtraFiles = []*os.File{view, root, second}
		command.Env = []string{"LANG=C.UTF-8"}
		output, err := command.CombinedOutput()
		require.NoError(t, err, "searched replacement directory: %s", output)
		require.NotContains(t, string(output), "REPLACEMENT", "searched replacement directory: %s", output)
		require.Equal(t, 3, strings.Count(string(output), `"type":"match"`), "searched replacement directory: %s", output)
	})
	t.Run("confinement required", func(t *testing.T) {
		command := exec.CommandContext(t.Context(), os.Args[0],
			"-test.run=^TestSandboxWithoutLandlock$", "--", launcher, "1", rg, "-e", "TARGET", "memory/allowed")
		command.ExtraFiles = []*os.File{view, root}
		command.Env = []string{"LANG=C.UTF-8"}
		output, err := command.CombinedOutput()
		require.Error(t, err, "did not fail closed: %s", output)
		require.Contains(t, string(output), "missing kernel Landlock support", "did not fail closed: %s", output)
		require.NotContains(t, string(output), "TARGET", "did not fail closed: %s", output)
	})
	t.Run("GC before exec", func(t *testing.T) {
		for i := range 20 {
			command := exec.CommandContext(t.Context(), launcher, "2", rg,
				"--json", "--no-config", "--no-mmap", "--threads", "1", "-e", "TARGET",
				"-e", strings.Repeat("x", 50*i+1), "--", "memory/allowed", "memory/second")
			command.ExtraFiles = []*os.File{view, root, second}
			command.Env = []string{"LANG=C.UTF-8", "GOGC=1"}
			output, err := command.CombinedOutput()
			require.NoError(t, err, "launch %d with GC pressure: %s", i, output)
			require.Equal(t, 3, strings.Count(string(output), `"type":"match"`), "launch %d with GC pressure: %s", i, output)
		}
	})
}
