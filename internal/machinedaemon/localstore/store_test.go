package localstore

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestResolveHome(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		env     map[string]string
		home    string
		want    string
		wantErr bool
	}{
		{
			name: "override",
			env:  map[string]string{"OMNARA_HOME": "/custom/omnara"},
			home: "/home/alice",
			want: "/custom/omnara",
		},
		{
			name: "linux default",
			env:  map[string]string{"XDG_STATE_HOME": "/state"},
			home: "/home/alice",
			want: filepath.Join("/home/alice", ".omnarad"),
		},
		{
			name: "macos default",
			env:  map[string]string{},
			home: "/Users/alice",
			want: filepath.Join("/Users/alice", ".omnarad"),
		},
		{
			name:    "padded override",
			env:     map[string]string{"OMNARA_HOME": " /custom/omnara "},
			home:    "/home/alice",
			wantErr: true,
		},
		{
			name:    "unclean override",
			env:     map[string]string{"OMNARA_HOME": "/custom/../omnara"},
			home:    "/home/alice",
			wantErr: true,
		},
		{
			name: "trailing slash user home",
			env:  map[string]string{},
			home: "/home/alice/",
			want: filepath.Join("/home/alice", ".omnarad"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolveHome(func(key string) string { return tt.env[key] },
				func() (string, error) { return tt.home, nil })
			if tt.wantErr {
				require.Error(t, err, "resolve home succeeded")
				return
			}
			require.NoError(t, err, "resolve home")
			require.Equal(t, filepath.Clean(tt.want), got, "home")
		})
	}
}

func TestNewRejectsFilesystemRoot(t *testing.T) {
	root := filepath.VolumeName(t.TempDir()) + string(os.PathSeparator)
	_, err := New(root)
	require.Error(t, err, "new store accepted a filesystem root")
}

func TestMachinePaths(t *testing.T) {
	t.Parallel()

	store, err := New(filepath.Join(t.TempDir(), "omnara"))
	require.NoError(t, err, "new store")
	machine, err := store.Machine("ins_123", "mach_456")
	require.NoError(t, err, "machine store")
	require.Equal(t, filepath.Join(store.HomeDir(), "installations", "ins_123", "machines", "mach_456",
		"processes"), machine.ProcessesDir(), "processes dir")
	require.Equal(t, filepath.Join(store.HomeDir(), "daemon.lock"), store.DaemonLockPath(), "daemon lock path")
	require.Equal(t, filepath.Join(machine.MachineDir(), "state.sqlite"), machine.StateDBPath(), "state db path")
	got, err := machine.LifetimeLockPath("proc_789")
	require.NoError(t, err, "lifetime lock path")
	require.Equal(t, filepath.Join(machine.ProcessesDir(), "proc_789.lifetime.lock"), got, "lifetime lock path")
	got, err = machine.OutputBufferPath("proc_789")
	require.NoError(t, err, "output buffer path")
	require.Equal(t, filepath.Join(machine.ProcessesDir(), "proc_789", "output.buf"), got, "output buffer path")
	got, err = machine.ControlEndpointPath("proc_789")
	require.NoError(t, err, "control endpoint")
	require.Equal(t, filepath.Join(machine.RunDir(), "proc_789.sock"), got, "control endpoint")
	got, err = machine.SkillDir("skl_abc", "skr_def")
	require.NoError(t, err, "skill revision dir")
	require.Equal(t, filepath.Join(store.HomeDir(), "installations", "ins_123", "machines", "mach_456", "skills",
		"skl_abc", "revisions", "skr_def"), got, "skill revision dir")
}

func TestPathIDsRejectTraversal(t *testing.T) {
	t.Parallel()

	store, err := New(filepath.Join(t.TempDir(), "omnara"))
	require.NoError(t, err, "new store")
	for _, bad := range []string{"", ".", "..", "a/b", `a\b`, filepath.Clean("a/..")} {
		_, err := store.Machine("ins_123", bad)
		require.Error(t, err, "expected bad machine id %q to fail", bad)
	}
	machine, err := store.Machine("ins_123", "mach_456")
	require.NoError(t, err, "machine store")
	for _, bad := range []string{"", ".", "..", "a/b", `a\b`} {
		_, err := machine.ProcessDir(bad)
		require.Error(t, err, "expected bad process id %q to fail", bad)
		_, err = machine.SkillDir(bad, "skr_valid")
		require.Error(t, err, "expected bad skill id %q to fail", bad)
		_, err = machine.SkillDir("skl_valid", bad)
		require.Error(t, err, "expected bad skill revision id %q to fail", bad)
	}
}

func TestWriteJSONAtomic(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state", "state.json")
	require.NoError(t, WriteJSONAtomic(path, map[string]string{"key_1": "value_1"}, 0o600), "write json atomic")
	body, err := ReadPrivateFile(path)
	require.NoError(t, err, "read json")
	var got map[string]string
	require.NoError(t, json.Unmarshal(body, &got), "decode json")
	require.Equal(t, "value_1", got["key_1"], "unexpected json: %+v", got)
	info, err := os.Stat(path)
	require.NoError(t, err, "stat json")
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("json file permissions too broad: %v", info.Mode().Perm())
	}
}

func TestWriteFileAtomicPreservingParentMode(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "shared")
	require.NoError(t, os.Mkdir(dir, 0o755), "create shared directory")
	require.NoError(t, WriteFileAtomicPreservingParentMode(filepath.Join(dir, "service"), []byte("service"), 0o644),
		"write file atomically")
	info, err := os.Stat(dir)
	require.NoError(t, err, "stat shared directory")
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("shared directory mode = %o, want 755", got)
	}
}

func TestWriteFileAtomicReportsPublishedBeforeDirectorySync(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state", "published")
	injected := errors.New("injected directory sync failure")
	published, err := writeFileAtomic(
		path,
		0o600,
		true,
		func(file *os.File) error {
			_, err := file.WriteString("new generation")
			return err
		},
		func(string) error { return injected },
	)
	require.True(t, published, "published")
	require.ErrorIs(t, err, injected, "published")
	body, err := os.ReadFile(path)
	require.NoError(t, err, "read published target")
	require.Equal(t, "new generation", string(body), "published target = %q", body)
}

func TestWriteFileAtomicRejectsSymlinkParent(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	target := filepath.Join(root, "target")
	require.NoError(t, os.Mkdir(target, 0o700), "mkdir target")
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	require.Error(t, WriteFileAtomic(filepath.Join(link, "state.json"), []byte(`{}`), 0o600),
		"expected symlink parent to be rejected")
}

func TestReadPrivateFileRejectsSymlinkFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	target := filepath.Join(root, "target.json")
	require.NoError(t, os.WriteFile(target, []byte(`{"ok":true}`), 0o600), "write target")
	link := filepath.Join(root, "manifest.json")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	_, err := ReadPrivateFile(link)
	require.Error(t, err, "expected symlink private file to be rejected")
}

func TestReadPrivateFileRejectsBroadPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permission contract")
	}
	path := filepath.Join(t.TempDir(), "daemon.json")
	require.NoError(t, os.WriteFile(path, []byte(`{}`), 0o644), "write private file")
	_, err := ReadPrivateFile(path)
	require.Error(t, err, "read private file error")
	require.Contains(t, err.Error(), "permissions allow group or other access", "read private file error")
}

func TestHasDurableMachineState(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	hasState, err := HasDurableMachineState(home)
	require.NoError(t, err, "missing installations")
	require.False(t, hasState, "missing installations")
	installations := filepath.Join(home, InstallationsDirName)
	require.NoError(t, os.Mkdir(installations, 0o700), "mkdir installations")
	hasState, err = HasDurableMachineState(home)
	require.NoError(t, err, "empty installations")
	require.False(t, hasState, "empty installations")
	require.NoError(t, os.Mkdir(filepath.Join(installations, "inst-a"), 0o700), "mkdir installation")
	hasState, err = HasDurableMachineState(home)
	require.NoError(t, err, "durable installations")
	require.True(t, hasState, "durable installations")
}

func TestTryAcquireLockCreatesRestrictedLockFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "locks", "daemon.lock")
	lock, err := TryAcquireLock(path)
	require.NoError(t, err, "acquire lock")
	require.NoError(t, lock.Release(), "release lock")
	info, err := os.Stat(path)
	require.NoError(t, err, "stat lock")
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("lock file permissions too broad: %v", info.Mode().Perm())
	}
}

func TestTryAcquireLockRejectsSymlinkParent(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	target := filepath.Join(root, "target")
	require.NoError(t, os.Mkdir(target, 0o700), "mkdir target")
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	lock, err := TryAcquireLock(filepath.Join(link, "daemon.lock"))
	if err == nil {
		_ = lock.Release()
		t.Fatal("expected symlink parent to be rejected")
	}
}

func TestTryAcquireLockRejectsSymlinkFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	target := filepath.Join(root, "target")
	want := []byte("preserve")
	require.NoError(t, os.WriteFile(target, want, 0o600), "write target")
	path := filepath.Join(root, "daemon.lock")
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	lock, err := TryAcquireLock(path)
	if err == nil {
		_ = lock.Release()
		t.Fatal("expected symlink lock file to be rejected")
	}
	got, err := os.ReadFile(target)
	require.NoError(t, err, "read target")
	require.Equal(t, string(want), string(got), "target contents = %q, want %q", got, want)
}

func TestTryAcquireLockRejectsContender(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "locks", "daemon.lock")
	first, err := TryAcquireLock(path)
	require.NoError(t, err, "first lock")
	defer func() { _ = first.Release() }()
	second, err := TryAcquireLock(path)
	if !errors.Is(err, ErrLockHeld) {
		if second != nil {
			_ = second.Release()
		}
		t.Fatalf("second lock error = %v, want ErrLockHeld", err)
	}
	require.NoError(t, first.Release(), "release first lock")
	third, err := TryAcquireLock(path)
	require.NoError(t, err, "third lock after release")
	require.NoError(t, third.Release(), "release third lock")
}

func TestLockPIDInspection(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "locks", "daemon.lock")
	lock, err := TryAcquireLock(path)
	require.NoError(t, err, "acquire lock")
	require.NoError(t, lock.WritePID(12345), "write lock PID")
	pid, held, err := InspectLock(path)
	if err != nil || !held || pid != 12345 {
		t.Fatalf("inspect held lock = pid %d held %t error %v", pid, held, err)
	}
	require.NoError(t, lock.Release(), "release lock")
	pid, held, err = InspectLock(path)
	if err != nil || held || pid != 0 {
		t.Fatalf("inspect released lock = pid %d held %t error %v", pid, held, err)
	}
}

func TestLockPIDRejectsInvalidValues(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "locks", "daemon.lock")
	lock, err := TryAcquireLock(path)
	require.NoError(t, err, "acquire lock")
	defer func() { _ = lock.Release() }()
	require.Error(t, lock.WritePID(0), "zero lock PID succeeded")
	require.NoError(t, os.WriteFile(path, []byte("invalid\n"), 0o600), "write invalid lock PID")
	if _, held, err := InspectLock(path); err == nil || !held {
		t.Fatalf("inspect invalid held lock = held %t error %v", held, err)
	}
}

func TestLockIsNotInheritedByChildProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("lock inheritance semantics are covered with Windows handle flags")
	}
	t.Parallel()

	path := filepath.Join(t.TempDir(), "locks", "daemon.lock")
	lock, err := TryAcquireLock(path)
	require.NoError(t, err, "acquire lock")
	cmd := exec.Command("sleep", "1")
	if err := cmd.Start(); err != nil {
		_ = lock.Release()
		t.Fatalf("start child: %v", err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	require.NoError(t, lock.Release(), "release parent lock")
	reacquired, err := TryAcquireLock(path)
	require.NoError(t, err, "lock should be reacquirable while child is alive")
	require.NoError(t, reacquired.Release(), "release reacquired lock")
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("child did not exit")
	}
}
