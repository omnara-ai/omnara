package machinedaemon

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/stretchr/testify/require"
)

func TestSleepPlatformSelection(t *testing.T) {
	_, err := newSleepPlatform("unsupported")
	require.Error(t, err, "unsupported sleep platform must fail closed")
	platform, err := newSleepPlatform("")
	require.NoError(t, err, "empty sleep platform")
	require.NoError(t, platform.allowSleep(), "noop allow sleep")
	require.NoError(t, platform.preventSleep(), "noop prevent sleep")
	arker, err := newSleepPlatform(daemonprotocol.SleepPlatformArker)
	if err != nil || arker != (controlFileSleepPlatform{controlPath: daemonprotocol.ArkerAwakeControlFilePath}) {
		t.Fatalf("arker sleep platform = %#v, %v", arker, err)
	}
	createOS, err := newSleepPlatform(daemonprotocol.SleepPlatformCreateOS)
	if selfPause, ok := createOS.(createOSSleepPlatform); err != nil || !ok ||
		selfPause.pauseURL != daemonprotocol.CreateOSSelfPauseURL {
		t.Fatalf("createos sleep platform = %#v, %v", createOS, err)
	}
}

func TestCreateOSSleepPlatformPausesTheSandbox(t *testing.T) {
	status := http.StatusAccepted
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method != http.MethodPost || r.URL.Path != "/self/pause" {
			t.Errorf("self-pause request = %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(status)
	}))
	defer server.Close()
	platform := createOSSleepPlatform{pauseURL: server.URL + "/self/pause", httpClient: server.Client()}
	require.NoError(t, platform.preventSleep(), "prevent sleep error")
	require.Equal(t, 0, requests, "prevent sleep error")
	require.NoError(t, platform.allowSleep(), "allow sleep error")
	require.Equal(t, 1, requests, "allow sleep error")
	status = http.StatusServiceUnavailable
	if err := platform.allowSleep(); err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("allow sleep error = %v, want the rejected pause reported", err)
	}
}

func TestControlFileSleepPlatformWritesCounter(t *testing.T) {
	controlPath := filepath.Join(t.TempDir(), "scale_to_zero_disable")
	require.NoError(t, os.WriteFile(controlPath, []byte("=1"), 0o600), "seed control file")
	platform := controlFileSleepPlatform{controlPath: controlPath}
	require.NoError(t, platform.allowSleep(), "allow sleep")
	data, _ := os.ReadFile(controlPath)
	require.Equal(t, "=0", string(data), "allow sleep wrote %q, want =0", data)
	require.NoError(t, platform.preventSleep(), "prevent sleep")
	data, _ = os.ReadFile(controlPath)
	require.Equal(t, "=1", string(data), "prevent sleep wrote %q, want =1", data)

	missing := controlFileSleepPlatform{controlPath: filepath.Join(t.TempDir(), "missing", "control")}
	require.Error(t, missing.preventSleep(), "missing control file must fail closed")
}

func TestWakeListenerSignalsSleepingDaemon(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := New(Config{
		APIURL:         "https://api.test",
		MachineToken:   "token",
		SleepAfter:     daemonprotocol.MinimumSleepAfter,
		WakeListenAddr: "127.0.0.1:0",
	}, nil, nil)
	client.sleepPlatform = noopSleepPlatform{}

	address, err := client.startWakeListener(ctx)
	require.NoError(t, err, "start wake listener")

	woke := make(chan error, 1)
	go func() { woke <- client.sleepUntilWake(ctx) }()

	conn, err := net.Dial("tcp", address)
	require.NoError(t, err, "dial wake listener")
	_ = conn.Close()

	select {
	case err := <-woke:
		require.NoError(t, err, "sleep until wake")
	case <-time.After(5 * time.Second):
		t.Fatal("wake listener poke did not wake the daemon")
	}
}

type asleepProbeSleepPlatform struct {
	client *Client
	asleep *bool
}

func (p asleepProbeSleepPlatform) allowSleep() error {
	*p.asleep = p.client.Asleep()
	return nil
}

func (asleepProbeSleepPlatform) preventSleep() error { return nil }

func TestSleepUntilWakeReportsAsleepOnlyWhileWaiting(t *testing.T) {
	client := New(Config{
		APIURL:       "https://api.test",
		MachineToken: "token",
		SleepAfter:   daemonprotocol.MinimumSleepAfter,
	}, nil, nil)
	asleepWhileWaiting := false
	client.sleepPlatform = asleepProbeSleepPlatform{client: &client, asleep: &asleepWhileWaiting}

	client.signalWake()
	require.NoError(t, client.sleepUntilWake(context.Background()), "sleep until wake")
	require.True(t, asleepWhileWaiting, "asleep while waiting")
	require.False(t, client.Asleep(), "asleep while waiting")
}

func TestSleepUntilWakeStopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client := New(Config{
		APIURL:       "https://api.test",
		MachineToken: "token",
		SleepAfter:   daemonprotocol.MinimumSleepAfter,
	}, nil, nil)
	client.sleepPlatform = noopSleepPlatform{}

	done := make(chan error, 1)
	go func() { done <- client.sleepUntilWake(ctx) }()
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled, "sleep until wake = %v, want context.Canceled", err)
	case <-time.After(5 * time.Second):
		t.Fatal("sleep until wake did not stop on cancel")
	}
}

func TestSleepMapsNotWakeCapableConflict(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/sleep") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"not_wake_capable","error":"machine is not wake capable"}`))
	}))
	defer server.Close()

	client := New(Config{
		APIURL:       server.URL,
		MachineToken: "token",
		SleepAfter:   daemonprotocol.MinimumSleepAfter,
	}, server.Client(), nil)

	err := client.Sleep(context.Background(), DaemonRuntime{ID: "rt_1"})
	require.ErrorIs(t, err, errDaemonSleepNotWakeCapable, "sleep = %v, want errDaemonSleepNotWakeCapable", err)
}

func TestSleepRequestHasNoBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/sleep") {
			http.NotFound(w, r)
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(data) != 0 {
			http.Error(w, "request body is not allowed", http.StatusBadRequest)
			return
		}
		if contentType := r.Header.Get("Content-Type"); contentType != "" {
			http.Error(w, "content type is not allowed", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"rt_1","state":"ended"}`))
	}))
	defer server.Close()

	client := New(Config{
		APIURL:       server.URL,
		MachineToken: "token",
		SleepAfter:   daemonprotocol.MinimumSleepAfter,
	}, server.Client(), nil)

	require.NoError(t, client.Sleep(context.Background(), DaemonRuntime{ID: "rt_1"}), "sleep")
}

func TestSleepPendingWorkConflictIsVeto(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"pending_work","error":"machine has pending daemon work"}`))
	}))
	defer server.Close()

	client := New(Config{
		APIURL:       server.URL,
		MachineToken: "token",
		SleepAfter:   daemonprotocol.MinimumSleepAfter,
	}, server.Client(), nil)

	require.ErrorIs(t, client.Sleep(context.Background(), DaemonRuntime{ID: "rt_1"}), errDaemonSleepVetoed, "sleep")
}
