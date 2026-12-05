package omnarad

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinedaemon"
	"github.com/omnara-ai/omnara/internal/machinedaemon/localstore"
	"github.com/stretchr/testify/require"
)

func TestCanonicalAPIURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		value   string
		want    string
		wantErr string
	}{
		{name: "https", value: " HTTPS://Example.COM:443/base/ ", want: "https://example.com/base"},
		{name: "loopback http", value: "http://127.0.0.1:8080/api/", want: "http://127.0.0.1:8080/api"},
		{name: "ipv6 loopback", value: "http://[::1]:80/", want: "http://[::1]"},
		{name: "docker host http", value: "http://host.docker.internal:8080/", want: "http://host.docker.internal:8080"},
		{
			name:  "cluster-local http",
			value: "http://api-trial.omnara.svc:8080/api/v1",
			want:  "http://api-trial.omnara.svc:8080/api/v1",
		},
		{
			name:  "cluster-local fqdn http",
			value: "http://omnara-api.omnara.svc.cluster.local:8080/api/v1/",
			want:  "http://omnara-api.omnara.svc.cluster.local:8080/api/v1",
		},
		{name: "encoded base path", value: "https://example.com/a%2Fb/", want: "https://example.com/a%2Fb"},
		{name: "encoded trailing slash", value: "https://example.com/base%2F/", want: "https://example.com/base%2F"},
		{name: "non-loopback http", value: "http://example.com", wantErr: "must use https"},
		{name: "userinfo", value: "https://user@example.com", wantErr: "user info"},
		{name: "query", value: "https://example.com?x=1", wantErr: "query or fragment"},
		{name: "relative", value: "/api", wantErr: "absolute"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := canonicalAPIURL(tt.value)
			if tt.wantErr != "" {
				require.Error(t, err, "canonical API URL error")
				require.Contains(t, err.Error(), tt.wantErr, "canonical API URL error")
				return
			}
			require.NoError(t, err, "canonical API URL")
			require.Equal(t, tt.want, got, "canonical API URL")
		})
	}
}

func TestGitCredentialsMachineOptOutPersists(t *testing.T) {
	home := t.TempDir()
	server := bootstrapServer(t, "token-a", "inst-a", "mch-a")
	defer server.Close()
	setDaemonEnvironment(t, home, server.URL, "token-a")
	t.Setenv("OMNARA_GIT_CREDENTIALS", "0")
	require.NoError(t, writeDaemonConfig(t.Context(), nil, io.Discard, discardLogger()))
	config, _, _, err := loadRuntimeConfig(false)
	require.NoError(t, err)
	require.True(t, config.GitCredentialsDisabled)
	t.Setenv("OMNARA_GIT_CREDENTIALS", "1")
	require.NoError(t, writeDaemonConfig(t.Context(), nil, io.Discard, discardLogger()))
	config, _, _, err = loadRuntimeConfig(false)
	require.NoError(t, err)
	require.False(t, config.GitCredentialsDisabled)
	t.Setenv("OMNARA_GIT_CREDENTIALS", "maybe")
	_, _, _, err = loadRuntimeConfig(true)
	require.ErrorContains(t, err, "must be 0 or 1")
}

func TestWriteDaemonConfigWritesValidatedBinding(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	server := bootstrapServer(t, "token-a", "inst-a", "mch-a")
	defer server.Close()
	setDaemonEnvironment(t, home, server.URL+"/base/", "token-a")
	t.Setenv("PATH", "/ambient/bin:/usr/bin")

	err := writeDaemonConfig(context.Background(), nil, io.Discard, discardLogger())
	require.NoError(t, err, "configure daemon")
	config, err := loadDaemonConfig(home)
	require.NoError(t, err, "load daemon config")
	require.NotNil(t, config, "daemon config was not written")
	want := daemonConfig{
		SchemaVersion:  daemonConfigVersion,
		APIURL:         server.URL + "/base",
		InstallationID: "inst-a",
		MachineID:      "mch-a",
		MachineToken:   "token-a",
		NoUpdate:       false,
		RunnerPath:     "/ambient/bin:/usr/bin",
	}
	if *config != want {
		t.Fatalf("daemon config = %+v, want %+v", *config, want)
	}
	info, err := os.Stat(filepath.Join(home, daemonConfigFileName))
	require.NoError(t, err, "stat daemon config")
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("daemon config mode = %o, want 600", info.Mode().Perm())
	}
	require.NoError(t, writeDaemonConfig(context.Background(), nil, io.Discard, discardLogger()),
		"reconfigure unchanged daemon")
	after, err := os.Stat(filepath.Join(home, daemonConfigFileName))
	require.NoError(t, err, "stat unchanged daemon config")
	require.True(t, os.SameFile(info, after), "unchanged configuration replaced daemon.json")
}

func TestWriteDaemonConfigUpdatesAPIURLAfterValidatingExistingBinding(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	originalRequests := 0
	original := bootstrapServer(t, "stored-token", "inst-a", "mch-a", func() { originalRequests++ })
	defer original.Close()
	proposedRequests := 0
	proposed := bootstrapServer(t, "stored-token", "inst-a", "mch-a", func() { proposedRequests++ })
	defer proposed.Close()
	writeTestDaemonConfig(t, home, daemonConfig{
		SchemaVersion:  daemonConfigVersion,
		APIURL:         original.URL,
		InstallationID: "inst-a",
		MachineID:      "mch-a",
		MachineToken:   "stored-token",
		RunnerPath:     "/stored/bin",
	})
	setDaemonEnvironment(t, home, testAPIBaseURL(proposed.URL), "")

	require.NoError(t, writeDaemonConfig(context.Background(), nil, io.Discard, discardLogger()),
		"configure daemon with API URL override")
	require.Equal(t, 0, originalRequests, "bootstrap requests")
	require.Equal(t, 1, proposedRequests, "bootstrap requests")
	config, err := loadDaemonConfig(home)
	require.NoError(t, err, "load updated daemon config")
	if config.APIURL != proposed.URL+"/api/v1" || config.MachineToken != "stored-token" ||
		config.InstallationID != "inst-a" || config.MachineID != "mch-a" {
		t.Fatalf("updated daemon config = %+v", *config)
	}
}

func TestWriteDaemonConfigRotatesTokenForSameBinding(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	server := bootstrapServer(t, "new-token", "inst-a", "mch-a")
	defer server.Close()
	writeTestDaemonConfig(t, home, daemonConfig{
		SchemaVersion:  daemonConfigVersion,
		APIURL:         server.URL,
		InstallationID: "inst-a",
		MachineID:      "mch-a",
		MachineToken:   "old-token",
		NoUpdate:       true,
		RunnerPath:     "/stored/bin",
	})
	setDaemonEnvironment(t, home, testAPIBaseURL(server.URL), "new-token")
	t.Setenv("PATH", "/incidental/bin")
	t.Setenv("OMNARA_NO_UPDATE", "0")

	require.NoError(t, writeDaemonConfig(context.Background(), nil, io.Discard, discardLogger()), "configure daemon")
	config, err := loadDaemonConfig(home)
	require.NoError(t, err, "load daemon config")
	require.Equal(t, "new-token", config.MachineToken, "machine token")
	require.Equal(t, "/stored/bin", config.RunnerPath, "runner path")
	require.False(t, config.NoUpdate, "no_update was not cleared by explicit 0")
	t.Setenv("OMNARA_RUNNER_PATH", "/explicit/bin")
	require.NoError(t, writeDaemonConfig(context.Background(), nil, io.Discard, discardLogger()),
		"configure daemon with runner override")
	config, err = loadDaemonConfig(home)
	require.NoError(t, err, "load daemon config after runner override")
	require.Equal(t, "/explicit/bin", config.RunnerPath, "runner path")
}

func TestWriteDaemonConfigRejectsBindingChange(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	originalRequests := 0
	original := bootstrapServer(t, "old-token", "inst-a", "mch-a", func() { originalRequests++ })
	defer original.Close()
	proposedRequests := 0
	proposed := bootstrapServer(t, "new-token", "inst-a", "mch-b", func() { proposedRequests++ })
	defer proposed.Close()
	config := daemonConfig{
		SchemaVersion:  daemonConfigVersion,
		APIURL:         original.URL,
		InstallationID: "inst-a",
		MachineID:      "mch-a",
		MachineToken:   "old-token",
		RunnerPath:     "/stored/bin",
	}
	writeTestDaemonConfig(t, home, config)
	before, err := os.ReadFile(filepath.Join(home, daemonConfigFileName))
	require.NoError(t, err, "read config before")
	setDaemonEnvironment(t, home, testAPIBaseURL(proposed.URL), "new-token")

	err = writeDaemonConfig(context.Background(), nil, io.Discard, discardLogger())
	require.Error(t, err, "configure daemon error")
	require.Contains(t, err.Error(), "does not match configured machine", "configure daemon error")
	require.Equal(t, 0, originalRequests, "bootstrap requests")
	require.Equal(t, 1, proposedRequests, "bootstrap requests")
	after, err := os.ReadFile(filepath.Join(home, daemonConfigFileName))
	require.NoError(t, err, "read config after")
	require.Equal(t, string(before), string(after), "binding mismatch changed daemon config")
}

func TestWriteDaemonConfigRejectsInvalidAuthAtAPIURLOverride(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"code":"unauthorized","error":"rejected"}`, http.StatusUnauthorized)
	}))
	defer server.Close()
	writeTestDaemonConfig(t, home, daemonConfig{
		SchemaVersion:  daemonConfigVersion,
		APIURL:         "https://original.example.com",
		InstallationID: "inst-a",
		MachineID:      "mch-a",
		MachineToken:   "stored-token",
		RunnerPath:     "/stored/bin",
	})
	before, err := os.ReadFile(filepath.Join(home, daemonConfigFileName))
	require.NoError(t, err, "read config before")
	setDaemonEnvironment(t, home, testAPIBaseURL(server.URL), "")

	err = writeDaemonConfig(context.Background(), nil, io.Discard, discardLogger())
	want := "OMNARA_MACHINE_TOKEN was rejected by " + server.URL + "/api/v1"
	require.Error(t, err, "configure daemon error")
	require.Equal(t, want, err.Error(), "configure daemon error")
	after, err := os.ReadFile(filepath.Join(home, daemonConfigFileName))
	require.NoError(t, err, "read config after")
	require.Equal(t, string(before), string(after), "rejected API URL override changed daemon config")
}

func TestWriteDaemonConfigRejectsInvalidAuthWithoutWriting(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"code":"unauthorized","error":"rejected"}`, http.StatusUnauthorized)
	}))
	defer server.Close()
	setDaemonEnvironment(t, home, testAPIBaseURL(server.URL), "bad-token")

	err := writeDaemonConfig(context.Background(), nil, io.Discard, discardLogger())
	want := "OMNARA_MACHINE_TOKEN was rejected by " + server.URL + "/api/v1"
	require.Error(t, err, "configure daemon error")
	require.Equal(t, want, err.Error(), "configure daemon error")
	_, err = os.Stat(filepath.Join(home, daemonConfigFileName))
	require.True(t, os.IsNotExist(err), "daemon config exists after rejected auth: %v", err)
}

func TestWriteDaemonConfigRejectsInvalidNoUpdateBeforeRequest(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
	}))
	defer server.Close()
	setDaemonEnvironment(t, home, testAPIBaseURL(server.URL), "token")
	t.Setenv("OMNARA_NO_UPDATE", "true")

	err := writeDaemonConfig(context.Background(), nil, io.Discard, discardLogger())
	require.Error(t, err, "configure daemon error")
	require.Equal(t, "OMNARA_NO_UPDATE must be 0 or 1", err.Error(), "configure daemon error")
	require.Equal(t, 0, requests, "bootstrap requests")
}

func TestWriteDaemonConfigRequiresAPIURLBeforeDurableRecovery(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	machine, err := localstore.Machine(home, "inst-a", "mch-a")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(machine.MachineDir(), 0o700), "create durable state")
	t.Setenv("OMNARA_HOME", home)
	t.Setenv("OMNARA_API_URL", "")
	t.Setenv("OMNARA_MACHINE_TOKEN", "self-hosted-token")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err = writeDaemonConfig(ctx, nil, io.Discard, discardLogger())
	require.Error(t, err, "configure daemon error")
	require.Contains(t, err.Error(), "OMNARA_API_URL is required", "configure daemon error")
}

func TestWriteDaemonConfigRecoversOnlyMatchingDurableState(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		machine string
		wantErr bool
	}{{name: "matching", machine: "mch-a"}, {name: "different", machine: "mch-b", wantErr: true}} {
		t.Run(testCase.name, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "home")
			machine, err := localstore.Machine(home, "inst-a", testCase.machine)
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(machine.MachineDir(), 0o700), "create durable state")
			server := bootstrapServer(t, "token-a", "inst-a", "mch-a")
			defer server.Close()
			setDaemonEnvironment(t, home, testAPIBaseURL(server.URL), "token-a")

			err = writeDaemonConfig(context.Background(), nil, io.Discard, discardLogger())
			if testCase.wantErr {
				require.Error(t, err, "configure daemon error")
				require.Contains(t, err.Error(), "does not match existing durable state", "configure daemon error")
				return
			}
			require.NoError(t, err, "recover daemon config")
			_, err = loadDaemonConfig(home)
			require.NoError(t, err, "load recovered daemon config")
		})
	}
}

func TestWriteDaemonConfigTreatsCompleteStateDeletionAsFreshBootstrap(
	t *testing.T,
) {
	home := filepath.Join(t.TempDir(), "home")
	oldServer := bootstrapServer(t, "old-token", "inst-old", "mch-old")
	t.Cleanup(oldServer.Close)
	setDaemonEnvironment(t, home, testAPIBaseURL(oldServer.URL), "old-token")
	require.NoError(t, writeDaemonConfig(context.Background(), nil, io.Discard,
		discardLogger()), "configure original daemon")
	oldServer.Close()
	oldMachine, err := localstore.Machine(home, "inst-old", "mch-old")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(oldMachine.MachineDir(), 0o700))
	oldArtifact := filepath.Join(oldMachine.MachineDir(), "old-state")
	require.NoError(t, os.WriteFile(oldArtifact, []byte("old"), 0o600))

	require.NoError(t, os.RemoveAll(home), "remove complete daemon state")
	newServer := bootstrapServer(t, "new-token", "inst-new", "mch-new")
	defer newServer.Close()
	setDaemonEnvironment(t, home, testAPIBaseURL(newServer.URL), "new-token")
	require.NoError(t, writeDaemonConfig(context.Background(), nil, io.Discard,
		discardLogger()), "configure fresh daemon after state deletion")
	config, err := loadDaemonConfig(home)
	require.NoError(t, err)
	if config.InstallationID != "inst-new" ||
		config.MachineID != "mch-new" ||
		config.MachineToken != "new-token" {
		t.Fatalf("fresh daemon config = %+v", *config)
	}
	_, err = os.Stat(oldArtifact)
	require.ErrorIs(t, err, os.ErrNotExist, "old local state survived complete reset")
}

func TestWriteDaemonConfigDoesNotUseInstallLock(t *testing.T) {
	home := t.TempDir()
	server := bootstrapServer(t, "token-a", "inst-a", "mch-a")
	defer server.Close()
	setDaemonEnvironment(t, home, testAPIBaseURL(server.URL), "token-a")
	lock, err := acquireInstallLock(context.Background(), home)
	require.NoError(t, err, "acquire install lock")
	defer func() {
		require.NoError(t, lock.Release(), "release install lock")
	}()
	err = writeDaemonConfig(context.Background(), nil, io.Discard, discardLogger())
	require.NoError(t, err, "configure daemon while install lock is held")
}

func TestLoadDaemonConfigRejectsUnsafeOrInvalidFiles(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		mode    os.FileMode
		wantErr string
	}{
		{
			name: "unknown field",
			body: `{"schema_version":1,"api_url":"https://app.omnara.com",` +
				`"installation_id":"inst-a","machine_id":"mch-a","machine_token":"token",` +
				`"no_update":false,"runner_path":"/bin","extra":true}`,
			mode:    0o600,
			wantErr: "unknown field",
		},
		{
			name: "unknown schema",
			body: `{"schema_version":2,"api_url":"https://app.omnara.com",` +
				`"installation_id":"inst-a","machine_id":"mch-a","machine_token":"token",` +
				`"no_update":false,"runner_path":"/bin"}`,
			mode:    0o600,
			wantErr: "unsupported daemon config schema_version 2",
		},
		{
			name: "missing field",
			body: `{"schema_version":1,"api_url":"https://app.omnara.com",` +
				`"installation_id":"inst-a","machine_id":"mch-a","machine_token":"token",` +
				`"no_update":false}`,
			mode:    0o600,
			wantErr: "missing required fields",
		},
		{
			name: "broad permissions",
			body: `{"schema_version":1,"api_url":"https://app.omnara.com",` +
				`"installation_id":"inst-a","machine_id":"mch-a","machine_token":"token",` +
				`"no_update":false,"runner_path":"/bin"}`,
			mode:    0o644,
			wantErr: "permissions allow group or other access",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, daemonConfigFileName)
			require.NoError(t, os.WriteFile(path, []byte(tt.body), tt.mode), "write daemon config")
			require.NoError(t, os.Chmod(path, tt.mode), "chmod daemon config")
			_, err := loadDaemonConfig(home)
			require.Error(t, err, "load daemon config error")
			require.Contains(t, err.Error(), tt.wantErr, "load daemon config error")
		})
	}
}

func TestLoadDaemonConfigRejectsSymlink(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(t.TempDir(), "daemon.json")
	writeTestDaemonConfig(t, filepath.Dir(target), daemonConfig{
		SchemaVersion:  daemonConfigVersion,
		APIURL:         defaultAPIURL,
		InstallationID: "inst-a",
		MachineID:      "mch-a",
		MachineToken:   "token",
		RunnerPath:     "/bin",
	})
	if err := os.Symlink(target, filepath.Join(home, daemonConfigFileName)); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	_, err := loadDaemonConfig(home)
	require.Error(t, err, "load daemon config error")
	require.Contains(t, err.Error(), "must not be a symlink", "load daemon config error")
}

func TestLoadDaemonConfigMigratesLegacyAPIURLs(t *testing.T) {
	for _, tc := range []struct {
		name, stored, want string
	}{
		{name: "legacy hosted", stored: legacyHostedAPIURL, want: defaultAPIURL},
		{name: "hosted origin", stored: hostedAPIOrigin, want: defaultAPIURL},
		{name: "self-hosted origin", stored: "https://omnara.example.com", want: "https://omnara.example.com/api/v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "home")
			writeTestDaemonConfig(t, home, daemonConfig{
				SchemaVersion:  daemonConfigVersion,
				APIURL:         tc.stored,
				InstallationID: "inst-legacy",
				MachineID:      "mch-legacy",
				MachineToken:   "legacy-token",
				RunnerPath:     "/bin",
			})
			config, err := loadDaemonConfig(home)
			require.NoError(t, err, "load daemon config")
			require.Equal(t, tc.want, config.APIURL, "api_url")
		})
	}
}

func TestLoadRuntimeConfigAppliesTemporaryEnvironment(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	writeTestDaemonConfig(t, home, daemonConfig{
		SchemaVersion:  daemonConfigVersion,
		APIURL:         "https://stored.example.com/base",
		InstallationID: "inst-stored",
		MachineID:      "mch-stored",
		MachineToken:   "stored-token",
		NoUpdate:       true,
		RunnerPath:     "/stored/bin",
	})
	t.Setenv("OMNARA_HOME", home)
	t.Setenv("OMNARA_API_URL", "https://other.example.com")
	t.Setenv("OMNARA_MACHINE_TOKEN", "environment-token")
	t.Setenv("OMNARA_NO_UPDATE", "0")
	t.Setenv("OMNARA_RUNNER_PATH", "/environment/bin")

	persisted, persistedNoUpdate, overridden, err := loadRuntimeConfig(false)
	require.NoError(t, err, "load persisted runtime config")
	if persisted.APIURL != "https://stored.example.com/base" ||
		persisted.MachineToken != "stored-token" || persisted.RunnerPath != "/stored/bin" ||
		!persistedNoUpdate || overridden {
		t.Fatalf("persisted runtime config = %+v no_update=%t overridden=%t", persisted, persistedNoUpdate, overridden)
	}

	config, noUpdate, overridden, err := loadRuntimeConfig(true)
	require.NoError(t, err, "load runtime config")
	if config.APIURL != "https://other.example.com/api/v1" || config.MachineToken != "environment-token" ||
		config.DaemonVersion != version ||
		config.ExpectedInstallationID != "inst-stored" || config.ExpectedMachineID != "mch-stored" ||
		config.RunnerPath != "/environment/bin" {
		t.Fatalf("runtime config = %+v", config)
	}
	require.False(t, noUpdate, "runtime update policy ignored environment override")
	require.True(t, overridden, "runtime environment override was not detected")
}

func TestApplyRuntimeEnvironmentSleepSettings(t *testing.T) {
	t.Setenv(daemonprotocol.SleepAfterEnvVar, "5000")
	require.Error(t, applyRuntimeEnvironment(&machinedaemon.Config{}), "sleep_after below the floor must be rejected")

	t.Setenv(daemonprotocol.SleepAfterEnvVar, "30000")
	t.Setenv(daemonprotocol.SleepPlatformEnvVar, daemonprotocol.SleepPlatformUnikraft)
	config := machinedaemon.Config{}
	require.NoError(t, applyRuntimeEnvironment(&config), "apply runtime environment")
	if config.SleepAfter != 30*time.Second ||
		config.SleepPlatform != daemonprotocol.SleepPlatformUnikraft {
		t.Fatalf("sleep config = %v/%q, want 30s/unikraft", config.SleepAfter, config.SleepPlatform)
	}
	defaultWakeListen := ":" + strconv.Itoa(daemonprotocol.WakeListenerPort)
	require.Equal(t, defaultWakeListen, config.WakeListenAddr, "wake listen addr")

	t.Setenv(daemonprotocol.WakeListenAddrEnvVar, ":9000")
	config = machinedaemon.Config{}
	require.NoError(t, applyRuntimeEnvironment(&config), "apply runtime environment with explicit wake address")
	require.Equal(t, ":9000", config.WakeListenAddr, "wake listen addr")

	t.Setenv(daemonprotocol.SleepAfterEnvVar, strconv.FormatInt(daemonprotocol.MaximumSleepAfterMS, 10))
	config = machinedaemon.Config{}
	require.NoError(t, applyRuntimeEnvironment(&config), "maximum sleep_after rejected")
	if config.SleepAfter != time.Duration(daemonprotocol.MaximumSleepAfterMS)*time.Millisecond {
		t.Fatalf("maximum sleep_after = %v", config.SleepAfter)
	}

	t.Setenv(daemonprotocol.SleepAfterEnvVar, strconv.FormatInt(daemonprotocol.MaximumSleepAfterMS+1, 10))
	require.Error(t, applyRuntimeEnvironment(&machinedaemon.Config{}),
		"sleep_after above the duration limit must be rejected")
}

func TestRunGitCredentialHelperCommand(t *testing.T) {
	var stdout, stderr strings.Builder
	code := Run(t.Context(), []string{"__omnara_git_credential", "unused", "unused", "unsupported"},
		nil, &stdout, &stderr, discardLogger())
	require.Equal(t, 1, code)
	require.Equal(t, "quit=true\n\n", stdout.String())
	require.Contains(t, stderr.String(), "unsupported Git credential operation")
}

func TestRunGitHubCLICommandForwardsFlagsAndReportsMissingGH(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var stdout, stderr strings.Builder
	args := []string{"__omnara_gh", "unused", "unused", "unused", "--", "pr", "create", "--title", "x", "--help"}
	code := Run(t.Context(), args, nil, &stdout, &stderr, discardLogger())
	require.Equal(t, 127, code)
	require.Empty(t, stdout.String())
	require.Equal(t, "gh: command not found\n", stderr.String())
}

func TestRunVersionHelpAndUsage(t *testing.T) {
	var stdout strings.Builder
	var stderr strings.Builder
	require.Equal(t, 0, Run(context.Background(), []string{"--version"}, nil, &stdout, &stderr, discardLogger()),
		"version exit code")
	require.Equal(t, version+"\n", stdout.String(), "version stdout stderr=%q", stderr.String())
	require.Equal(t, 0, stderr.Len(), "version stdout stderr=%q", stderr.String())
	stdout.Reset()
	require.Equal(t, 0, Run(context.Background(), []string{"--help"}, nil, &stdout, &stderr, discardLogger()),
		"help exit code")
	if help := stdout.String(); !strings.Contains(help, "Usage: omnarad") ||
		strings.Contains(help, "run-service") || strings.Contains(help, "__omnara_process_runner") ||
		strings.Contains(help, "__omnara_file_transfer") {
		t.Fatalf("help output = %q", help)
	}
	stdout.Reset()
	require.Equal(t, 1, Run(context.Background(), []string{"unknown"}, nil, &stdout, &stderr, discardLogger()),
		"invalid command exit code")
	const usage = "error: invalid subcommand: unknown\nUsage: omnarad [--version] <command> [<args>]\n"
	require.Equal(t, usage, stderr.String(), "invalid command stderr")
}

func TestRunNoServiceBypassesServiceManager(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	server := bootstrapServer(t, "token-a", "inst-a", "mch-a")
	defer server.Close()
	setConfiguredDaemonEnvironment(t, home, server.URL, "/bin")
	configBefore, err := os.ReadFile(filepath.Join(home, daemonConfigFileName))
	require.NoError(t, err, "read daemon config before start")
	require.NoError(t, os.MkdirAll(filepath.Join(home, "bin"), 0o700), "create daemon bin")
	writeTestExecutable(t, canonicalDaemonPath(home), "#!/bin/sh\nexit 0\n")
	commandDir := t.TempDir()
	writeTestExecutable(t, filepath.Join(commandDir, "launchctl"), "#!/bin/sh\necho 'Could not find domain' >&2\nexit 3\n")
	writeTestExecutable(t, filepath.Join(commandDir, "systemctl"),
		"#!/bin/sh\necho 'Failed to connect to bus: No medium found' >&2\nexit 1\n")
	t.Setenv("PATH", commandDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var stdout strings.Builder
	var stderr strings.Builder
	require.Equal(t, 0, Run(context.Background(), []string{"start", "--no-service"}, nil, &stdout, &stderr,
		discardLogger()), "no-service exit code")
	require.Equal(t, 0, stdout.Len(), "no-service stdout=%q stderr=%q", stdout.String(), stderr.String())
	require.Equal(t, 0, stderr.Len(), "no-service stdout=%q stderr=%q", stdout.String(), stderr.String())
	configAfter, err := os.ReadFile(filepath.Join(home, daemonConfigFileName))
	require.NoError(t, err, "read daemon config after start")
	require.Equal(t, string(configBefore), string(configAfter), "start changed daemon config")
}

func TestRunServiceRejectsInvalidRetryInterval(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	setConfiguredDaemonEnvironment(t, home, "https://example.com", "/bin")
	t.Setenv("OMNARA_DAEMON_RETRY_INTERVAL_MS", "invalid")
	err := runService(context.Background(), discardLogger(), false, false)
	if err == nil || err.Error() != "OMNARA_DAEMON_RETRY_INTERVAL_MS must be positive integer milliseconds" {
		t.Fatalf("run service error = %v", err)
	}
}

func TestWriteDaemonConfigDoesNotUseRuntimeLock(t *testing.T) {
	home := t.TempDir()
	server := bootstrapServer(t, "new-token", "inst-a", "mch-a")
	defer server.Close()
	existing := daemonConfig{
		SchemaVersion:  daemonConfigVersion,
		APIURL:         server.URL,
		InstallationID: "inst-a",
		MachineID:      "mch-a",
		MachineToken:   "old-token",
		RunnerPath:     "/bin",
	}
	writeTestDaemonConfig(t, home, existing)
	setDaemonEnvironment(t, home, testAPIBaseURL(server.URL), "new-token")
	store, err := localstore.New(home)
	require.NoError(t, err, "open local store")
	lock, err := localstore.TryAcquireLock(store.DaemonLockPath())
	require.NoError(t, err, "acquire daemon lock")
	t.Cleanup(func() { _ = lock.Release() })

	require.NoError(t, writeDaemonConfig(context.Background(), nil, io.Discard, discardLogger()),
		"configure daemon while runtime lock is held")
	config, err := loadDaemonConfig(home)
	require.NoError(t, err, "load daemon config")
	require.Equal(t, "new-token", config.MachineToken, "machine token")
}

func bootstrapServer(
	t *testing.T,
	token string,
	installationID string,
	machineID string,
	afterResponse ...func(),
) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/daemon/bootstrap") {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+token {
			http.Error(w, `{"code":"unauthorized","error":"bad token"}`, http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"installation_id": installationID,
			"machine_id":      machineID,
		})
		for _, fn := range afterResponse {
			fn()
		}
	}))
}

func writeTestDaemonConfig(t *testing.T, home string, config daemonConfig) {
	t.Helper()
	require.NoError(t, localstore.WriteJSONAtomic(filepath.Join(home, daemonConfigFileName), config, 0o600),
		"write daemon config")
}

func setDaemonEnvironment(t *testing.T, home, apiURL, token string) {
	t.Helper()
	t.Setenv("OMNARA_HOME", home)
	t.Setenv("OMNARA_API_URL", apiURL)
	t.Setenv("OMNARA_MACHINE_TOKEN", token)
	t.Setenv("OMNARA_NO_UPDATE", "0")
	t.Setenv("OMNARA_GIT_CREDENTIALS", "1")
	t.Setenv("OMNARA_RUNNER_PATH", "")
}

func setConfiguredDaemonEnvironment(t *testing.T, home, apiOrigin, runnerPath string) {
	t.Helper()
	apiURL := testAPIBaseURL(apiOrigin)
	setDaemonEnvironment(t, home, apiURL, "token-a")
	writeTestDaemonConfig(t, home, daemonConfig{
		SchemaVersion:  daemonConfigVersion,
		APIURL:         apiURL,
		InstallationID: "inst-a",
		MachineID:      "mch-a",
		MachineToken:   "token-a",
		RunnerPath:     runnerPath,
	})
}

func testAPIBaseURL(origin string) string {
	return strings.TrimRight(origin, "/") + "/api/v1"
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestApplyRuntimeEnvironmentCapturesProviderEnv(t *testing.T) {
	config := machinedaemon.Config{}
	t.Setenv("HTTPS_PROXY", "http://localhost:49152")
	t.Setenv("SSL_CERT_FILE", "/etc/ssl/certs/sandbox-ca-bundle.crt")
	if err := applyRuntimeEnvironment(&config); err != nil || config.ProviderEnv != nil {
		t.Fatalf("provider env = %+v, %v; want none by default", config.ProviderEnv, err)
	}
	t.Setenv("https_proxy", "http://localhost:49152")
	t.Setenv(daemonprotocol.ProviderEnvVar, "HTTPS_PROXY,https_proxy,SSL_CERT_FILE,NOT_SET")
	want := map[string]string{
		"HTTPS_PROXY":   "http://localhost:49152",
		"https_proxy":   "http://localhost:49152",
		"SSL_CERT_FILE": "/etc/ssl/certs/sandbox-ca-bundle.crt",
	}
	if err := applyRuntimeEnvironment(&config); err != nil || !maps.Equal(config.ProviderEnv, want) {
		t.Fatalf("provider env = %+v, %v; want %+v", config.ProviderEnv, err, want)
	}
}
