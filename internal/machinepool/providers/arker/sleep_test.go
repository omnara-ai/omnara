package arker

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/require"
)

func sleepOptions(sleepAfterMS string) map[string]json.RawMessage {
	options := testOptions()
	options["sleep_after_ms"] = json.RawMessage(sleepAfterMS)
	return options
}

func TestArkerProvisionWithSleepStartsADetachedDaemon(t *testing.T) {
	fake := &fakeArker{}
	server := fake.start(t, testAllocationName(t))

	result, err := newTestProvider(server.URL).ProvisionMachine(context.Background(), testInstallationID, testMachineID,
		testProvisioning(sleepOptions("45000")), "tok-1", nil, true)
	require.NoError(t, err, "provision")
	require.Equal(t, server.URL, result.SandboxURL, "sandbox url")
	_, _, env, command := fake.snapshot()
	require.Equal(t, "45000", env[daemonprotocol.SleepAfterEnvVar], "session env = %v", env)
	require.Equal(t, ":"+strconv.Itoa(daemonprotocol.WakeListenerPort), env[daemonprotocol.WakeListenAddrEnvVar],
		"session env = %v", env)
	require.Equal(t, daemonprotocol.SleepPlatformArker, env[daemonprotocol.SleepPlatformEnvVar], "session env = %v", env)
	require.Equal(t, sleepBootCommand, command, "daemon run")
}

func TestArkerProvisionWithoutSleepSetsNoSleepEnv(t *testing.T) {
	fake := &fakeArker{}
	_, err := newTestProvider(fake.start(t, testAllocationName(t)).URL).ProvisionMachine(context.Background(),
		testInstallationID, testMachineID, testProvisioning(testOptions()), "tok-1", nil, true)
	require.NoError(t, err, "provision")
	_, _, env, _ := fake.snapshot()
	for _, key := range []string{
		daemonprotocol.SleepAfterEnvVar,
		daemonprotocol.WakeListenAddrEnvVar,
		daemonprotocol.SleepPlatformEnvVar,
	} {
		_, ok := env[key]
		require.False(t, ok, "session env has %s without sleep enabled", key)
	}
}

func TestArkerWakeMachineRunsTheWakeCommandInTheWakeSession(t *testing.T) {
	fake := &fakeArker{}
	server := fake.start(t, testAllocationName(t))

	require.NoError(t, newTestProvider(server.URL).WakeMachine(context.Background(), providers.WakeMachineInput{
		ProviderResourceID: testVMID,
		SandboxURL:         server.URL,
	}), "wake")
	var command, sessionID string
	var sessionIdx *int
	fake.record(func() { command, sessionID, sessionIdx = fake.runCommand, fake.runSessionID, fake.runSessionIdx })
	if command != wakeCommand || sessionID != "" || sessionIdx == nil || *sessionIdx != wakeSessionIdx {
		t.Fatalf("wake run = %q in session %q / %v", command, sessionID, sessionIdx)
	}
	require.Equal(t, int64(0), fake.sessions.Load(), "wake must not create a session")
}

func TestArkerWakeMachineFailsWhenTheWakeRunIsNotRunning(t *testing.T) {
	fake := &fakeArker{runState: "failed"}
	server := fake.start(t, testAllocationName(t))

	err := newTestProvider(server.URL).WakeMachine(context.Background(), providers.WakeMachineInput{
		ProviderResourceID: testVMID,
		SandboxURL:         server.URL,
	})
	require.Error(t, err, "wake with a failed run")
	require.Contains(t, err.Error(), "failed", "wake with a failed run")
}

func TestArkerWakeMachineRequiresSandboxURL(t *testing.T) {
	require.Error(t, (&provider{}).WakeMachine(context.Background(), providers.WakeMachineInput{}),
		"missing sandbox url must fail")
}

func TestArkerSleepAfterBounds(t *testing.T) {
	for _, value := range []string{"29999", "1.5", `"30000"`} {
		_, err := parseProviderOptions(sleepOptions(value))
		require.Error(t, err, "sleep_after_ms %s was accepted", value)
	}
	_, err := parseProviderOptions(sleepOptions("30000"))
	require.NoError(t, err, "minimum sleep_after_ms rejected")
}

func TestArkerSleepCommandsAreValidShell(t *testing.T) {
	for _, command := range []string{sleepBootCommand, wakeCommand} {
		output, err := exec.Command("/bin/sh", "-n", "-c", command).CombinedOutput()
		require.NoError(t, err, "%q %s", command, output)
	}
}

func TestArkerWakeCommandHoldsTheRunWhileTheDaemonIsAwake(t *testing.T) {
	var pokes atomic.Int64
	poked := make(chan struct{})
	wakeListener := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		if pokes.Add(1) == 1 {
			close(poked)
		}
	}))
	t.Cleanup(wakeListener.Close)
	_, wakePort, _ := net.SplitHostPort(wakeListener.Listener.Addr().String())
	dir := t.TempDir()
	controlPath := filepath.Join(dir, "awake")
	pidPath := filepath.Join(dir, "pid")
	loop := strings.NewReplacer(daemonprotocol.ArkerAwakeControlFilePath, controlPath, daemonPIDPath, pidPath,
		"omnara_wake_port="+strconv.Itoa(daemonprotocol.WakeListenerPort),
		"omnara_wake_port="+wakePort).Replace(wakeCommand)
	write := func(path, value string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(value), 0o600))
	}
	startLoop := func() <-chan error {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", loop)
		cmd.Env = append(os.Environ(), "http_proxy=http://127.0.0.1:9", "HTTP_PROXY=http://127.0.0.1:9", "no_proxy=",
			"NO_PROXY=")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		return done
	}
	expectRunning := func(done <-chan error, why string) {
		t.Helper()
		select {
		case <-done:
			t.Fatalf("loop exited while %s", why)
		case <-time.After(1500 * time.Millisecond):
		}
	}
	expectExit := func(done <-chan error, why string) {
		t.Helper()
		select {
		case err := <-done:
			require.NoError(t, err, "loop failed after %s", why)
		case <-time.After(5 * time.Second):
			t.Fatalf("loop kept running after %s", why)
		}
	}
	daemon := exec.Command("sleep", "60")
	require.NoError(t, daemon.Start())
	t.Cleanup(func() { _ = daemon.Process.Kill() })

	write(controlPath, "=0")
	done := startLoop()
	select {
	case <-poked:
	case err := <-done:
		t.Fatalf("loop exited before contacting the wake listener: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("loop did not contact the wake listener")
	}
	expectRunning(done, "the daemon was starting")
	write(pidPath, strconv.Itoa(daemon.Process.Pid))
	expectRunning(done, "the daemon was awake")
	write(controlPath, "=0")
	expectExit(done, "the daemon allowed sleep")
	require.Equal(t, int64(1), pokes.Load(), "wake listener pokes")

	done = startLoop()
	_ = daemon.Process.Kill()
	_ = daemon.Wait()
	expectExit(done, "the daemon exited")
}
