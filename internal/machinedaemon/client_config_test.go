package machinedaemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewRejectsAllRedirectsWithoutMutatingProvidedClient(t *testing.T) {
	t.Parallel()

	provided := &http.Client{}
	client := New(Config{}, provided, nil)
	request := httptest.NewRequest(http.MethodGet, "https://api.example.test/redirect", nil)
	require.ErrorIs(t, client.http.CheckRedirect(request, nil), http.ErrUseLastResponse, "redirect error")
	require.Nil(t, provided.CheckRedirect, "New mutated the provided HTTP client")
}

func TestRegisterSendsEmptyProcessInventoryAsArray(t *testing.T) {
	t.Parallel()

	requestBodies := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		requestBodies <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w,
			`{"runtime":{"id":"drt_test","next_heartbeat_after_ms":1000},"reconciliation":{"processes":[]}}`)
	}))
	t.Cleanup(server.Close)

	client := New(Config{APIURL: server.URL}, server.Client(), nil)
	client.bootstrap = daemonBootstrap{
		InstallationID: "ins_empty_registration",
		MachineID:      "mch_empty_registration",
	}
	_, _, err := client.Register(context.Background(), nil)
	require.NoError(t, err)

	var request struct {
		Processes json.RawMessage `json:"processes"`
	}
	require.NoError(t, json.Unmarshal(<-requestBodies, &request))
	var processes []ProcessReconciliationClaim
	require.NoError(t, json.Unmarshal(request.Processes, &processes), "registration processes are not an array: %s",
		request.Processes)
	require.NotNil(t, processes, "registration processes")
	require.Len(t, processes, 0, "registration processes")
}

func TestSanitizedRunnerEnvDoesNotPropagateDaemonCredentials(t *testing.T) {
	t.Parallel()

	env := sanitizedRunnerEnv([]string{
		"PATH=/bin",
		"Path=/windows/bin",
		"HOME=/tmp/home",
		"ComSpec=C:\\Windows\\System32\\cmd.exe",
		"OMNARA_HOME=/tmp/home/.omnara",
		"OMNARA_MACHINE_TOKEN=secret",
		"OMNARA_API_URL=https://app.omnara.com",
		"UNRELATED_SECRET=value",
		"HTTPS_PROXY=http://localhost:49152",
	}, "/runner/bin:/usr/bin")
	got := strings.Join(env, "\n")
	for _, blocked := range []string{"OMNARA_MACHINE_TOKEN", "OMNARA_API_URL", "UNRELATED_SECRET", "HTTPS_PROXY"} {
		require.NotContains(t, got, blocked, "sanitized env leaked %s in %q", blocked, got)
	}
	require.NotContains(t, got, "PATH=/bin", "sanitized env retained ambient PATH")
	require.NotContains(t, got, "Path=/windows/bin", "sanitized env retained ambient PATH")
	if !strings.Contains(got, "PATH=/runner/bin:/usr/bin") || !strings.Contains(got, "HOME=/tmp/home") ||
		!strings.Contains(got, "OMNARA_HOME=/tmp/home/.omnara") {
		t.Fatalf("sanitized env dropped expected baseline vars: %q", got)
	}
	if strings.Contains(got, "ComSpec=") != (runtime.GOOS == "windows") {
		t.Fatalf("sanitized env ComSpec handling on %s: %q", runtime.GOOS, got)
	}
	pathCount := 0
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(key, "PATH") {
			pathCount++
		}
	}
	require.Equal(t, 1, pathCount, "sanitized env has PATH entries: %q", env)
}

func TestSanitizedRunnerEnvLeavesPathUnsetWhenConfiguredPathIsEmpty(t *testing.T) {
	t.Parallel()

	env := sanitizedRunnerEnv([]string{"PATH=/bin", "Path=/windows/bin", "HOME=/tmp/home"}, "")
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		require.False(t, strings.EqualFold(key, "PATH"), "sanitized env retained PATH: %q", env)
	}
}

func TestProcessRunnerEnvAppliesConfiguredEnvironment(t *testing.T) {
	t.Parallel()

	env := processRunnerEnv([]string{"Path=/windows/bin", "PATH=/bin", "HOME=/tmp/home", "UNRELATED_SECRET=value"},
		"/bin", map[string]string{"path": "/custom/bin", "APP_ENV": "test", "OMNARA_HOME": "/tmp/home/.omnara"})
	want := "APP_ENV=test\nHOME=/tmp/home\nOMNARA_HOME=/tmp/home/.omnara\nPATH=/bin\npath=/custom/bin"
	if runtime.GOOS == "windows" {
		want = "APP_ENV=test\nHOME=/tmp/home\nOMNARA_HOME=/tmp/home/.omnara\nPATH=/custom/bin"
	}
	require.Equal(t, want, strings.Join(env, "\n"), "process runner env")
}

func TestWorkloadProcessEnvRetainsOnlyTrustedOmnaraHome(t *testing.T) {
	t.Parallel()

	env := workloadProcessEnv(
		[]string{"HOME=/tmp/home", "oMnArA_HoMe=/tmp/home/.omnara", "omnara_machine_token=ambient-secret"},
		"/bin",
		map[string]string{
			"APP_ENV":            "test",
			"omnara_home":        "/tmp/untrusted",
			"OmNaRa_Api_Url":     "https://forbidden.example",
			"OMNARA_TEST_SECRET": "explicit-secret",
		},
	)
	got := strings.Join(env, "\n")
	const want = "APP_ENV=test\nHOME=/tmp/home\nOMNARA_HOME=/tmp/home/.omnara\nPATH=/bin"
	require.Equal(t, want, got, "workload environment")
	for _, blocked := range []string{"OMNARA_MACHINE_TOKEN", "OMNARA_API_URL", "OMNARA_TEST_SECRET"} {
		require.NotContains(t, strings.ToUpper(got), blocked,
			"workload environment contains reserved variable %s: %q", blocked, got)
	}
}
