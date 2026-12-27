package processcmd

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestExpandHomeRelativePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, test := range []struct {
		path string
		want string
	}{
		{path: "~", want: home},
		{path: "~/", want: home},
		{path: "~/repo/../file", want: filepath.Join(home, "file")},
		{path: "relative/file", want: "relative/file"},
		{path: "~other/file", want: "~other/file"},
	} {
		got, err := ExpandHomeRelativePath(test.path)
		require.NoError(t, err, "expand %q", test.path)
		require.Equal(t, test.want, got, "expand %q", test.path)
	}
}

func TestResolveShellCommandDefaultUsesExecutionOS(t *testing.T) {
	cases := []struct {
		name string
		goos string
		want []string
	}{
		{name: "unix", goos: "linux", want: []string{"/bin/sh", "-c", "echo ok"}},
		{name: "darwin", goos: "darwin", want: []string{"/bin/sh", "-c", "echo ok"}},
		{name: "windows", goos: "windows", want: []string{"cmd.exe", "/d", "/s", "/c", "echo ok"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveShellCommand("echo ok", ShellDefault, tc.goos)
			require.NoError(t, err, "resolve shell command")
			require.True(t, reflect.DeepEqual(got, tc.want), "argv = %#v, want %#v", got, tc.want)
		})
	}
}

func TestResolveShellCommandExplicitSelectorIgnoresDefaultOS(t *testing.T) {
	got, err := ResolveShellCommand("echo ok", ShellSH, "windows")
	require.NoError(t, err, "resolve explicit sh")
	want := []string{"/bin/sh", "-c", "echo ok"}
	require.True(t, reflect.DeepEqual(got, want), "argv = %#v, want %#v", got, want)
}

func TestNormalizeIOMode(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		value IOMode
		want  IOMode
		ok    bool
	}{
		{want: IOModePipe, ok: true},
		{value: "pipe", want: IOModePipe, ok: true},
		{value: "pty", want: IOModePTY, ok: true},
		{value: "invalid"},
	} {
		got, err := NormalizeIOMode(test.value)
		require.Equal(t, test.ok, err == nil, "NormalizeIOMode(%q) %v", test.value, err)
		require.Equal(t, test.want, got, "NormalizeIOMode(%q) %v", test.value, err)
	}
}

func TestCommandLabelTruncatesAtAUTF8Boundary(t *testing.T) {
	command := strings.Repeat("a", 159) + "界" + "tail"
	label := CommandLabel(command)
	require.Equal(t, strings.Repeat("a", 159), label, "command label")
	require.True(t, utf8.ValidString(label), "command label is not valid UTF-8: %q", label)
}

func TestExecutionSpecRejectsPTYWithoutStdin(t *testing.T) {
	spec := ForShell("python3", ShellDefault, IOModePTY)
	spec.Shell.NoStdin = true
	require.Error(t, spec.ValidateLocal(), "a pty command without stdin passed validation")
}

func TestAgentOutputWaitReturnsEarlyOnlyWithStdin(t *testing.T) {
	for _, test := range []struct {
		name    string
		mode    IOMode
		noStdin bool
		quiet   bool
	}{
		{name: "pty", mode: IOModePTY, quiet: true},
		{name: "pipe with stdin", mode: IOModePipe, quiet: true},
		{name: "pipe without stdin", mode: IOModePipe, noStdin: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := ForShell("python3", ShellDefault, test.mode)
			spec.Shell.NoStdin = test.noStdin
			wait, ok := spec.AgentOutputWait()
			require.True(t, ok, "wait = %+v", wait)
			require.True(t, wait.WaitForExit, "wait = %+v", wait)
			require.Equal(t, test.quiet, wait.QuietMS > 0, "quiet_ms = %d", wait.QuietMS)
		})
	}
}
