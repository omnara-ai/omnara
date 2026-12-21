package omnarad

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/machinedaemon/localstore"
	"github.com/stretchr/testify/require"
)

const longBackoffDelay = time.Hour

func TestSupervisorStopsAfterCleanExit(t *testing.T) {
	home := t.TempDir()
	setDaemonEnvironment(t, home, "", "")
	args := filepath.Join(t.TempDir(), "args")
	require.NoError(t, os.MkdirAll(filepath.Join(home, "bin"), 0o700))
	writeTestExecutable(t, canonicalDaemonPath(home), "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$SUPERVISOR_ARGS\"\nexit 0\n")
	t.Setenv("SUPERVISOR_ARGS", args)
	err := runSupervisorLoop(context.Background(), home, time.Millisecond, make(chan os.Signal), io.Discard, io.Discard,
		discardLogger(), nil)
	require.NoError(t, err, "run supervisor loop")
	require.Equal(t, "run-service --supervised\n", readTestFile(t, args), "child args")
}

func TestSupervisorRestartBackoff(t *testing.T) {
	home := t.TempDir()
	setDaemonEnvironment(t, home, "", "")
	require.NoError(t, os.MkdirAll(filepath.Join(home, "bin"), 0o700))
	writeTestExecutable(t, canonicalDaemonPath(home), "#!/bin/sh\nexit 7\n")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	logs := newLineChannelWriter()
	done := make(chan error, 1)
	go func() {
		done <- runSupervisorLoop(ctx, home, 3*time.Millisecond, make(chan os.Signal), io.Discard, io.Discard,
			errorLogger(logs), nil)
	}()
	var previous supervisorRestartLog
	for _, delay := range []int{3, 6, 12, 24, 48, 96, 192, 384} {
		entry := readSupervisorRestartLog(t, logs.lines)
		require.Equal(t, time.Duration(delay)*time.Millisecond, entry.RestartAfter)
		if !previous.Time.IsZero() {
			require.GreaterOrEqual(t, entry.Time.Sub(previous.Time), previous.RestartAfter)
		}
		previous = entry
	}
	writeTestExecutable(t, canonicalDaemonPath(home), "#!/bin/sh\nexit 0\n")
	require.NoError(t, <-done)
	require.NoError(t, ctx.Err())
	select {
	case line := <-logs.lines:
		t.Fatalf("unexpected restart: %s", line)
	default:
	}
}

func TestSupervisorStopsDuringBackoff(t *testing.T) {
	home := t.TempDir()
	setDaemonEnvironment(t, home, "", "")
	require.NoError(t, os.MkdirAll(filepath.Join(home, "bin"), 0o700))
	writeTestExecutable(t, canonicalDaemonPath(home), "#!/bin/sh\nexit 7\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logs := newLineChannelWriter()
	done := make(chan error, 1)
	go func() {
		done <- runSupervisorLoop(ctx, home, longBackoffDelay, make(chan os.Signal), io.Discard, io.Discard,
			errorLogger(logs), nil)
	}()
	require.Equal(t, time.Hour, readSupervisorRestartLog(t, logs.lines).RestartAfter)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("supervisor did not stop during backoff")
	}
}

func TestSupervisorManualRestartResetsBackoff(t *testing.T) {
	for _, whileRunning := range []bool{false, true} {
		t.Run(fmt.Sprintf("while_running_%t", whileRunning), func(t *testing.T) {
			home := t.TempDir()
			setDaemonEnvironment(t, home, "", "")
			require.NoError(t, os.MkdirAll(filepath.Join(home, "bin"), 0o700))
			t.Setenv("SUPERVISOR_COUNT", filepath.Join(home, "count"))
			t.Setenv("SUPERVISOR_WAIT", strconv.FormatBool(whileRunning))
			t.Setenv("OMNARA_API_URL", "")
			t.Setenv("OMNARA_MACHINE_TOKEN", "")
			t.Setenv("OMNARA_NO_UPDATE", "")
			t.Setenv("OMNARA_RUNNER_PATH", "/temporary/bin")
			writeTestDaemonConfig(t, home, daemonConfig{
				SchemaVersion: daemonConfigVersion, APIURL: defaultAPIURL,
				InstallationID: "inst-test", MachineID: "mch-test", MachineToken: "token",
				GitCredentialsDisabled: true,
			})
			writeTestExecutable(t, canonicalDaemonPath(home), `#!/bin/sh
printf x >> "$SUPERVISOR_COUNT"
if [ "$(wc -c < "$SUPERVISOR_COUNT")" -eq 3 ] && [ "$SUPERVISOR_WAIT" = true ]; then
  trap 'exit 0' USR1 TERM
  printf 'started\n'
  while :; do sleep 0.1; done
fi
exit 7
`)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			restart := make(chan os.Signal, 1)
			logs := newLineChannelWriter()
			output := newLineChannelWriter()
			done := make(chan error, 1)
			go func() {
				done <- runSupervisorLoop(ctx, home, 100*time.Millisecond, restart, output, io.Discard,
					errorLogger(logs), nil)
			}()
			require.Equal(t, 100*time.Millisecond, readSupervisorRestartLog(t, logs.lines).RestartAfter)
			require.Equal(t, 200*time.Millisecond, readSupervisorRestartLog(t, logs.lines).RestartAfter)
			if whileRunning {
				waitForMarkerLine(t, output.lines, "started")
			}
			restart <- daemonRestartSignal
			require.Equal(t, 100*time.Millisecond, readSupervisorRestartLog(t, logs.lines).RestartAfter)
			cancel()
			require.NoError(t, <-done)
			_, set := os.LookupEnv("OMNARA_RUNNER_PATH")
			require.False(t, set)
			_, set = os.LookupEnv("OMNARA_GIT_CREDENTIALS")
			require.False(t, set)
			config, _, _, err := loadRuntimeConfig(true)
			require.NoError(t, err)
			require.True(t, config.GitCredentialsDisabled)
		})
	}
}

func errorLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelError}))
}

type supervisorRestartLog struct {
	Time         time.Time     `json:"time"`
	RestartAfter time.Duration `json:"restart_after"`
}

func readSupervisorRestartLog(t *testing.T, lines <-chan string) supervisorRestartLog {
	t.Helper()
	select {
	case line := <-lines:
		var entry supervisorRestartLog
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		return entry
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for supervisor restart")
		return supervisorRestartLog{}
	}
}

func TestSupervisorSignalsRestartAndStop(t *testing.T) {
	home := t.TempDir()
	setDaemonEnvironment(t, home, "", "")
	environment := filepath.Join(t.TempDir(), "environment")
	require.NoError(t, os.MkdirAll(filepath.Join(home, "bin"), 0o700))
	writeTestExecutable(t, canonicalDaemonPath(home), `#!/bin/sh
printf '%s\n' "${OMNARA_RUNNER_PATH-unset}" >> "$SUPERVISOR_ENVIRONMENT"
printf 'started\n'
trap 'exit 0' USR1 TERM
while :; do sleep 1; done
`)
	t.Setenv("SUPERVISOR_ENVIRONMENT", environment)
	t.Setenv("OMNARA_API_URL", "")
	t.Setenv("OMNARA_MACHINE_TOKEN", "")
	t.Setenv("OMNARA_NO_UPDATE", "")
	t.Setenv("OMNARA_RUNNER_PATH", "/temporary/bin")
	ctx, cancel := context.WithCancel(context.Background())
	restart := make(chan os.Signal, 1)
	childOutput := newLineChannelWriter()
	done := make(chan error, 1)
	go func() {
		done <- runSupervisorLoop(ctx, home, longBackoffDelay, restart, childOutput, io.Discard, discardLogger(), nil)
	}()
	waitForMarkerLine(t, childOutput.lines, "started")
	restart <- daemonRestartSignal
	waitForMarkerLine(t, childOutput.lines, "started")
	require.Equal(t, "/temporary/bin\nunset\n", readTestFile(t, environment), "child environments")
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err, "run supervisor loop")
	case <-time.After(3 * time.Second):
		t.Fatal("supervisor did not stop")
	}
}

func TestRestartDuringCrashBackoffClearsEnvironmentOverrides(t *testing.T) {
	t.Setenv("OMNARA_API_URL", "")
	t.Setenv("OMNARA_MACHINE_TOKEN", "")
	t.Setenv("OMNARA_NO_UPDATE", "")
	t.Setenv("OMNARA_RUNNER_PATH", "/temporary/bin")
	restart := make(chan os.Signal, 1)
	restart <- daemonRestartSignal
	require.True(t, waitForDaemonRestart(context.Background(), time.Hour, restart))
	_, ok := os.LookupEnv("OMNARA_RUNNER_PATH")
	require.False(t, ok, "restart during crash backoff retained environment override")
}

func TestTerminateSupervisorChildKillsAfterTimeout(t *testing.T) {
	output := newLineChannelWriter()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSupervisorChildSignalHelper$")
	cmd.Stdout = output
	cmd.Env = append(os.Environ(), "OMNARA_SUPERVISOR_CHILD_SIGNAL_HELPER=1")
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	waitForMarkerLine(t, output.lines, "signal-helper-ready")
	require.NoError(t, terminateSupervisorChild(cmd, done, syscall.SIGTERM, 10*time.Millisecond,
		discardLogger()), "terminate supervisor child")
	status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("supervisor child status = %v", cmd.ProcessState)
	}
}

func TestRunForegroundSupervisorOwnsExistingLock(t *testing.T) {
	home := t.TempDir()
	setDaemonEnvironment(t, home, "", "")
	ready := filepath.Join(t.TempDir(), "ready")
	require.NoError(t, syscall.Mkfifo(ready, 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "bin"), 0o700))
	writeTestExecutable(t, canonicalDaemonPath(home), `#!/bin/sh
: > "$SUPERVISOR_READY"
trap 'exit 0' TERM
while :; do sleep 1; done
`)
	installLock, err := localstore.TryAcquireLock(filepath.Join(home, installLockFileName))
	require.NoError(t, err)
	require.NoError(t, installLock.Release())
	t.Setenv("SUPERVISOR_READY", ready)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runForegroundSupervisor(ctx, home, discardLogger()) }()
	readyOpened := make(chan error, 1)
	go func() {
		f, err := os.Open(ready)
		if err == nil {
			err = f.Close()
		}
		readyOpened <- err
	}()
	select {
	case err := <-readyOpened:
		require.NoError(t, err, "open ready fifo")
	case <-time.After(3 * time.Second):
		t.Fatal("supervised daemon did not start")
	}
	store, err := localstore.New(home)
	require.NoError(t, err)
	pid, held, err := localstore.InspectLock(store.DaemonLockPath())
	if err != nil || !held || pid != os.Getpid() {
		t.Fatalf("supervisor lock = pid %d held %t error %v", pid, held, err)
	}
	secondCtx, secondCancel := context.WithCancel(context.Background())
	secondCancel()
	err = runForegroundSupervisor(secondCtx, home, discardLogger())
	require.Error(t, err, "second supervisor error")
	require.Contains(t, err.Error(), "another daemon", "second supervisor error")
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err, "supervisor stop")
	case <-time.After(3 * time.Second):
		t.Fatal("supervisor did not release lock")
	}
}

func TestRunForegroundSupervisorDoesNotRecreateMissingHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "removed-home")
	require.Error(t, runForegroundSupervisor(context.Background(), home, discardLogger()), "foreground start error")
	_, err := os.Lstat(home)
	require.True(t, os.IsNotExist(err), "foreground start recreated removed home: %v", err)
}

func TestRunForegroundSupervisorRejectsInstallInProgress(t *testing.T) {
	home := t.TempDir()
	installLock, err := localstore.TryAcquireLock(filepath.Join(home, installLockFileName))
	require.NoError(t, err)
	defer func() { _ = installLock.Release() }()
	err = runForegroundSupervisor(context.Background(), home, discardLogger())
	require.Error(t, err, "foreground start error")
	require.Contains(t, err.Error(), "being modified", "foreground start error")
	_, err = os.Lstat(filepath.Join(home, "daemon.lock"))
	require.True(t, os.IsNotExist(err), "foreground start created daemon lock: %v", err)
}

func TestSupervisorChildRejectsInvalidParentLock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OMNARA_HOME", home)
	var stdout strings.Builder
	var stderr strings.Builder
	if code := Run(context.Background(), []string{"run-service", supervisedServiceFlag}, nil, &stdout, &stderr,
		discardLogger()); code != 1 || stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("supervisor child without lock = code %d stdout %q stderr %q", code, stdout.String(), stderr.String())
	}
	store, err := localstore.New(home)
	require.NoError(t, err)
	lock, err := localstore.TryAcquireLock(store.DaemonLockPath())
	require.NoError(t, err)
	defer func() { _ = lock.Release() }()
	require.NoError(t, lock.WritePID(os.Getpid()))
	require.Error(t, runSupervisorChild(context.Background(), discardLogger()),
		"supervisor child with wrong parent PID succeeded")
	require.NoError(t, lock.Release())
	require.Error(t, runSupervisorChild(context.Background(), discardLogger()),
		"supervisor child with unlocked lock succeeded")
}

func TestSupervisorChildSignalHelper(t *testing.T) {
	if os.Getenv("OMNARA_SUPERVISOR_CHILD_SIGNAL_HELPER") != "1" {
		return
	}
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, daemonRestartSignal, syscall.SIGTERM)
	defer signal.Stop(signals)
	_, err := os.Stdout.WriteString("signal-helper-ready\n")
	require.NoError(t, err)
	select {}
}

func TestStoppedLifecycleCommandsDoNotNeedConfiguration(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	t.Setenv("OMNARA_HOME", home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("OMNARA_API_URL", "://invalid")
	var stdout strings.Builder
	var stderr strings.Builder
	require.Equal(t, 0, Run(context.Background(), []string{"stop"}, nil, &stdout, &stderr, discardLogger()),
		"stop exit code stderr = %q", stderr.String())
	_, err := os.Stat(filepath.Join(home, daemonConfigFileName))
	require.True(t, os.IsNotExist(err), "stop wrote daemon config: %v", err)
	_, err = os.Lstat(home)
	require.True(t, os.IsNotExist(err), "stop created daemon home: %v", err)
	stdout.Reset()
	stderr.Reset()
	require.Equal(t, 1, Run(context.Background(), []string{"status"}, nil, &stdout, &stderr, discardLogger()),
		"stopped status exit code stderr = %q", stderr.String())
	require.Equal(t, "omnarad is stopped\n", stdout.String(), "stopped status output")
}

func TestNoServiceStatusStopAndRestart(t *testing.T) {
	home := t.TempDir()
	process, lines := startLockOwnerHelper(t, home)
	t.Setenv("OMNARA_HOME", home)
	t.Setenv("PATH", t.TempDir())

	var stdout strings.Builder
	var stderr strings.Builder
	require.Equal(t, 0, Run(context.Background(), []string{"status"}, nil, &stdout, &stderr, discardLogger()),
		"status exit code stderr = %q", stderr.String())
	wantStatus := "omnarad is running (no-service, pid " + strconv.Itoa(process.Process.Pid) + ")\n"
	require.Equal(t, wantStatus, stdout.String(), "status output")

	server := bootstrapServer(t, "token-a", "inst-a", "mch-a")
	defer server.Close()
	writeTestDaemonConfig(t, home, daemonConfig{
		SchemaVersion:  daemonConfigVersion,
		APIURL:         server.URL,
		InstallationID: "inst-a",
		MachineID:      "mch-a",
		MachineToken:   "token-a",
		RunnerPath:     "/bin",
	})
	setDaemonEnvironment(t, home, testAPIBaseURL(server.URL), "token-a")
	t.Setenv("PATH", t.TempDir())
	stdout.Reset()
	stderr.Reset()
	require.Equal(t, 0, Run(context.Background(), []string{"restart"}, nil, &stdout, &stderr, discardLogger()),
		"restart exit code stderr = %q", stderr.String())
	waitForMarkerLine(t, lines, "restart-received")
	require.Equal(t, "omnarad is restarting (no-service)\n", stdout.String(), "restart output")

	stdout.Reset()
	stderr.Reset()
	require.Equal(t, 0, Run(context.Background(), []string{"stop"}, nil, &stdout, &stderr, discardLogger()),
		"stop exit code stderr = %q", stderr.String())
	require.Equal(t, "omnarad is stopped\n", stdout.String(), "stop output")
	require.NoError(t, process.Wait(), "wait for lock owner")
	stdout.Reset()
	stderr.Reset()
	require.Equal(t, 0, Run(context.Background(), []string{"stop"}, nil, &stdout, &stderr, discardLogger()),
		"idempotent stop exit code stderr = %q", stderr.String())
}

func TestTemporaryRestartReplacesNoServiceDaemon(t *testing.T) {
	home := t.TempDir()
	process, _ := startLockOwnerHelper(t, home)
	server := bootstrapServer(t, "token-a", "inst-a", "mch-a")
	defer server.Close()
	setConfiguredDaemonEnvironment(t, home, server.URL, "/stored/bin")
	before, err := os.ReadFile(filepath.Join(home, daemonConfigFileName))
	require.NoError(t, err, "read daemon config before restart")
	require.NoError(t, os.MkdirAll(filepath.Join(home, "bin"), 0o700))
	runnerPath := filepath.Join(t.TempDir(), "runner-path")
	writeTestExecutable(t, canonicalDaemonPath(home),
		"#!/bin/sh\nprintf '%s\\n' \"$OMNARA_RUNNER_PATH\" > \"$TEMPORARY_RUNNER_PATH\"\n")
	t.Setenv("OMNARA_RUNNER_PATH", "/temporary/bin")
	t.Setenv("TEMPORARY_RUNNER_PATH", runnerPath)
	t.Setenv("PATH", t.TempDir())

	var stdout strings.Builder
	var stderr strings.Builder
	require.Equal(t, 0, Run(context.Background(), []string{"restart"}, nil, &stdout, &stderr, discardLogger()),
		"temporary restart exit code stderr = %q", stderr.String())
	if stdout.Len() != 0 || stderr.String() != noServiceWarning+"\n" {
		t.Fatalf("temporary restart stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	require.NoError(t, process.Wait(), "wait for replaced daemon")
	require.Equal(t, "/temporary/bin\n", readTestFile(t, runnerPath), "temporary runner path")
	after, err := os.ReadFile(filepath.Join(home, daemonConfigFileName))
	require.NoError(t, err, "read daemon config after restart")
	require.Equal(t, string(before), string(after), "restart changed daemon config")
}

func TestRestartValidatesBeforeSignalingNoServiceDaemon(t *testing.T) {
	home := t.TempDir()
	process, lines := startLockOwnerHelper(t, home)
	server := bootstrapServer(t, "good-token", "inst-a", "mch-a")
	defer server.Close()
	writeTestDaemonConfig(t, home, daemonConfig{
		SchemaVersion:  daemonConfigVersion,
		APIURL:         server.URL,
		InstallationID: "inst-a",
		MachineID:      "mch-a",
		MachineToken:   "good-token",
		RunnerPath:     "/bin",
	})
	setDaemonEnvironment(t, home, testAPIBaseURL(server.URL), "bad-token")
	t.Setenv("PATH", t.TempDir())
	var stdout strings.Builder
	var stderr strings.Builder
	require.Equal(t, 1, Run(context.Background(), []string{"restart"}, nil, &stdout, &stderr, discardLogger()),
		"invalid restart exit code")
	require.NoError(t, process.Process.Signal(syscall.SIGTERM), "stop lock owner")
	require.NoError(t, process.Wait(), "wait for lock owner")
	for {
		select {
		case line := <-lines:
			require.NotEqual(t, "restart-received", line, "daemon was signaled after failed validation")
		default:
			return
		}
	}
}

func TestLockOwnerHelper(t *testing.T) {
	if os.Getenv("OMNARA_LOCK_OWNER_HELPER") != "1" {
		return
	}
	store, err := localstore.New(os.Getenv("OMNARA_HOME"))
	require.NoError(t, err)
	lock, err := localstore.TryAcquireLock(store.DaemonLockPath())
	require.NoError(t, err)
	defer func() { _ = lock.Release() }()
	require.NoError(t, lock.WritePID(os.Getpid()))
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, daemonRestartSignal, syscall.SIGTERM)
	defer signal.Stop(signals)
	_, err = os.Stdout.WriteString("lock-ready\n")
	require.NoError(t, err)
	for received := range signals {
		if received == daemonRestartSignal {
			_, err := os.Stdout.WriteString("restart-received\n")
			require.NoError(t, err)
			continue
		}
		return
	}
}

func startLockOwnerHelper(t *testing.T, home string) (*exec.Cmd, <-chan string) {
	t.Helper()
	output := newLineChannelWriter()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockOwnerHelper$")
	cmd.Stdout = output
	cmd.Env = append(os.Environ(), "OMNARA_LOCK_OWNER_HELPER=1", "OMNARA_HOME="+home)
	require.NoError(t, cmd.Start(), "start lock owner")
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	waitForMarkerLine(t, output.lines, "lock-ready")
	return cmd, output.lines
}

type lineChannelWriter struct {
	mu      sync.Mutex
	partial []byte
	lines   chan string
}

func newLineChannelWriter() *lineChannelWriter {
	return &lineChannelWriter{lines: make(chan string, 64)}
}

func (w *lineChannelWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.partial = append(w.partial, p...)
	for {
		i := bytes.IndexByte(w.partial, '\n')
		if i < 0 {
			return len(p), nil
		}
		w.lines <- string(w.partial[:i])
		w.partial = w.partial[i+1:]
	}
}

func waitForMarkerLine(t *testing.T, lines <-chan string, want string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case line := <-lines:
			if line == want {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for marker %q", want)
		}
	}
}

type enospcWriter struct{}

func (enospcWriter) Write([]byte) (int, error) {
	return 0, syscall.ENOSPC
}

func TestSupervisorChildSurvivesOutputWriteFailure(t *testing.T) {
	for _, failedDestination := range []string{"stdout", "stderr", "service_log"} {
		t.Run(failedDestination, func(t *testing.T) {
			home := t.TempDir()
			setDaemonEnvironment(t, home, "", "")
			count := filepath.Join(t.TempDir(), "count")
			require.NoError(t, os.MkdirAll(filepath.Join(home, "bin"), 0o700))
			writeTestExecutable(t, canonicalDaemonPath(home), `#!/bin/sh
printf x >> "$SUPERVISOR_COUNT"
echo first
echo first-error >&2
sleep 0.2
echo second
echo second-error >&2
exit 0
`)
			t.Setenv("SUPERVISOR_COUNT", count)
			var stdout, stderr bytes.Buffer
			logPath := filepath.Join(t.TempDir(), "service.log")
			logFile, err := os.Create(logPath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, logFile.Close()) })
			var stdoutWriter, stderrWriter, logWriter io.Writer = &stdout, &stderr, logFile
			switch failedDestination {
			case "stdout":
				stdoutWriter = enospcWriter{}
			case "stderr":
				stderrWriter = enospcWriter{}
			case "service_log":
				logWriter = enospcWriter{}
			}
			childStdout, childStderr := supervisorChildWriters(stdoutWriter, stderrWriter, logWriter)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err = runSupervisorLoop(ctx, home, 10*time.Millisecond, make(chan os.Signal), childStdout, childStderr,
				discardLogger(), nil)
			require.NoError(t, err)
			require.NoError(t, ctx.Err())
			require.Equal(t, "x", readTestFile(t, count))
			if failedDestination != "stdout" {
				require.Equal(t, "first\nsecond\n", stdout.String())
			}
			if failedDestination != "stderr" {
				require.Equal(t, "first-error\nsecond-error\n", stderr.String())
			}
			if failedDestination != "service_log" {
				require.ElementsMatch(t, []string{"first", "second", "first-error", "second-error"},
					strings.Fields(readTestFile(t, logPath)))
			}
		})
	}
}
