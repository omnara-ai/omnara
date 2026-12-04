package daytona

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestDaytonaProviderProvisionCreatesSandboxAndDaemonSession(t *testing.T) {
	api := newFakeAPI()
	provider := newTestProvider(api)
	installationID := uuid.New()
	machineID := uuid.New()
	provisioning := testMachineProvisioning(t, "team-snapshot", "us", "echo ready")
	resourceID, err := provider.ProvisionMachine(context.Background(), installationID, machineID, provisioning,
		"machine-token", nil, true)
	require.NoError(t, err, "provision daytona sandbox")
	require.Equal(t, api.sandbox.ID, resourceID.ProviderResourceID, "resource id")
	require.Equal(t, "team-snapshot", api.createRequest.Snapshot, "create request = %+v", api.createRequest)
	require.Equal(t, "us", api.createRequest.Target, "create request = %+v", api.createRequest)
	require.Equal(t, 0, api.createRequest.AutoStopInterval, "create persistence intervals = %+v", api.createRequest)
	require.Equal(t, -1, api.createRequest.AutoDeleteInterval, "create persistence intervals = %+v", api.createRequest)
	name, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err)
	_, ok := api.createRequest.Env["OMNARA_MACHINE_TOKEN"]
	require.False(t, ok, "managed env = %#v", api.createRequest.Env)
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte(providers.StartupScriptWithoutProxyEnv("echo ready"))),
		api.createRequest.Env[testStartupScriptEnvVar], "managed env = %#v", api.createRequest.Env)
	require.Equal(t, []createSecretRequest{{Name: name, Value: "machine-token", Hosts: []string{"api.omnara.test"}}},
		api.secretRequests)
	require.Equal(t, []map[string]string{{"OMNARA_MACHINE_TOKEN": name}}, api.createRequest.Secrets)
	require.Equal(t, []string{"create-secret", "create-sandbox"}, api.calls)
	if api.executedSession != daemonSessionName || !api.executeRequest.RunAsync ||
		!strings.Contains(api.executeRequest.Command, `"${OMNARA_INSTALLER_URL:?}"`) ||
		!strings.Contains(api.executeRequest.Command, "start --no-service") {
		t.Fatalf("daemon session request = session %q request %+v", api.executedSession, api.executeRequest)
	}
}

func TestDaytonaProviderProvisionIncludesMachineEnv(t *testing.T) {
	api := newFakeAPI()
	provider := newTestProvider(api)
	_, err := provider.ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "team-snapshot", "us", ""), "machine-token",
		map[string]string{"APP_ENV": "production", "GITHUB_TOKEN": "resolved-secret"}, true)
	require.NoError(t, err, "provision daytona sandbox")
	if api.createRequest.Env["APP_ENV"] != "production" ||
		api.createRequest.Env["GITHUB_TOKEN"] != "resolved-secret" {
		t.Fatalf("create env missing machine env: %#v", api.createRequest.Env)
	}
	require.NotEmpty(t, api.createRequest.Env["OMNARA_API_URL"], "create env missing bootstrap env: %#v",
		api.createRequest.Env)
}

func TestDaytonaProviderProvisionSendsTheOutboundProxy(t *testing.T) {
	secretID := uuid.New()
	for _, test := range []struct {
		proxy *outboundProxyConfig
		want  string
	}{
		{},
		{proxy: &outboundProxyConfig{URL: "http://proxy.example.com:3128"}, want: "http://proxy.example.com:3128"},
		{
			proxy: &outboundProxyConfig{
				URL:            "https://proxy.example.com:3128",
				Username:       "omnara",
				passwordSecret: secretID,
			},
			want: "https://omnara:p%40ss@proxy.example.com:3128",
		},
	} {
		api := newFakeAPI()
		provider := newTestProvider(api)
		provider.outboundProxy = test.proxy
		provider.readSecret = func(_ context.Context, id uuid.UUID) (string, error) {
			require.Equal(t, secretID, id)
			return "p@ss", nil
		}
		provisioning := testMachineProvisioning(t, "team-snapshot", "us", "")
		_, err := provider.PrepareProvisioning(context.Background(), provisioning)
		require.NoError(t, err)
		_, err = provider.ProvisionMachine(
			context.Background(), uuid.New(), uuid.New(), provisioning, "machine-token", nil, true,
		)
		require.NoError(t, err)
		body, err := json.Marshal(api.createRequest)
		require.NoError(t, err)
		var sent map[string]any
		require.NoError(t, json.Unmarshal(body, &sent))
		if test.want == "" {
			require.NotContains(t, sent, "outboundProxyUrl")
		} else {
			require.Equal(t, test.want, sent["outboundProxyUrl"])
		}
	}
}

func TestDaytonaPrepareProvisioningRejectsAnUnusableProxyPassword(t *testing.T) {
	for _, test := range []struct {
		password string
		err      error
		want     string
	}{
		{err: errors.New("secret is unavailable"), want: "read outbound_proxy password secret: secret is unavailable"},
		{password: strings.Repeat("p", 2048), want: "at most 2048 characters"},
	} {
		provider := newTestProvider(newFakeAPI())
		provider.outboundProxy = &outboundProxyConfig{
			URL:            "https://proxy.example.com:3128",
			Username:       "omnara",
			passwordSecret: uuid.New(),
		}
		provider.readSecret = func(context.Context, uuid.UUID) (string, error) {
			return test.password, test.err
		}
		_, err := provider.PrepareProvisioning(
			context.Background(),
			testMachineProvisioning(t, "team-snapshot", "us", ""),
		)
		require.ErrorContains(t, err, test.want)
	}
}

func TestDaytonaProviderProvisionRejectsAnAPIURLThatCannotBeInjected(t *testing.T) {
	api := newFakeAPI()
	provider := newTestProvider(api)
	provider.omnaraAPIURL = "http://localhost:8080"
	_, err := provider.ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "team-snapshot", "us", "echo ready"), "machine-token", nil, true)
	require.ErrorIs(t, err, providers.ErrPermanent)
	require.Empty(t, api.calls)
}

func TestDaytonaProviderProvisionValidatesTheEnvBeforeCreatingTheSecret(t *testing.T) {
	api := newFakeAPI()
	_, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "team-snapshot", "us", ""), "machine-token",
		map[string]string{"OMNARA_RESERVED": "value"}, true)
	require.ErrorContains(t, err, "reserved")
	require.Empty(t, api.calls)
}

func TestDaytonaProviderProvisionHandlesMachineTokenSecretFailures(t *testing.T) {
	api := newFakeAPI()
	api.secretErr = apiError{StatusCode: http.StatusConflict}
	_, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "team-snapshot", "us", ""), "machine-token", nil, true)
	require.NoError(t, err)
	require.Len(t, api.createRequest.Secrets, 1)

	api = newFakeAPI()
	api.secretErr = apiError{StatusCode: http.StatusInternalServerError}
	_, err = newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "team-snapshot", "us", ""), "machine-token", nil, true)
	require.Error(t, err)
	require.Equal(t, []string{"create-secret"}, api.calls)

	api = newFakeAPI()
	api.secretErr = apiError{StatusCode: http.StatusForbidden}
	_, err = newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "team-snapshot", "us", ""), "machine-token", nil, true)
	require.ErrorIs(t, err, providers.ErrPermanent)
	require.ErrorContains(t, err, "manage:secrets")
	require.Equal(t, []string{"create-secret"}, api.calls)
}

func TestDaytonaProviderProvisionDeletesTheSecretOnlyWhenCreateWasRejected(t *testing.T) {
	for status, wantCalls := range map[int][]string{
		http.StatusBadRequest:          {"create-secret", "create-sandbox", "find-secret", "delete-secret"},
		http.StatusInternalServerError: {"create-secret", "create-sandbox"},
		http.StatusTooManyRequests:     {"create-secret", "create-sandbox"},
	} {
		api := newFakeAPI()
		api.createErr = apiError{StatusCode: status}
		_, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
			testMachineProvisioning(t, "team-snapshot", "us", ""), "machine-token", nil, true)
		require.True(t, isStatus(err, status), "status %d error %v", status, err)
		require.Equal(t, wantCalls, api.calls, "status %d", status)
	}

	api := newFakeAPI()
	api.secretErr = apiError{StatusCode: http.StatusConflict}
	api.createErr = apiError{StatusCode: http.StatusBadRequest}
	_, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "team-snapshot", "us", ""), "machine-token", nil, true)
	require.True(t, isStatus(err, http.StatusBadRequest), "error %v", err)
	require.Equal(t, []string{"create-secret", "create-sandbox"}, api.calls,
		"a secret from an earlier attempt may back a running sandbox")
}

func TestDaytonaProviderProvisionConvergesOnExistingSession(t *testing.T) {
	api := newFakeAPI()
	api.createErr = apiError{StatusCode: http.StatusConflict}
	api.sessionFound = true
	api.session = session{Commands: []command{{}}}
	provider := newTestProvider(api)
	resourceID, err := provider.ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "team-snapshot", "us", ""), "machine-token", nil, true)
	require.NoError(t, err, "provision existing daytona sandbox")
	require.Equal(t, api.sandbox.ID, resourceID.ProviderResourceID, "existing session result")
	require.Equal(t, 1, api.getSandboxCalls, "existing session result")
	require.Equal(t, 0, api.executeCalls, "existing session result")
	require.Equal(t, 0, api.createSessionCalls, "existing session result")
}

func TestDaytonaProviderProvisionRejectsUnexpectedOwnership(t *testing.T) {
	api := newFakeAPI()
	api.sandbox.Labels = map[string]string{"omnara-machine": "other"}
	_, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "team-snapshot", "us", ""), "machine-token", nil, true)
	if err == nil || !strings.Contains(err.Error(), "expected ownership label") || api.createSessionCalls != 0 {
		t.Fatalf("ownership error = %v, create session calls = %d", err, api.createSessionCalls)
	}
}

func TestDaytonaProviderProvisionReplacesExitedSession(t *testing.T) {
	exitCode := 1
	api := newFakeAPI()
	api.sessionFound = true
	api.session = session{Commands: []command{{ExitCode: &exitCode}}}
	api.createSessionErr = apiError{StatusCode: http.StatusConflict}
	resourceID, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "team-snapshot", "us", ""), "machine-token", nil, true)
	require.NoError(t, err, "replace session")
	require.Equal(t, api.sandbox.ID, resourceID.ProviderResourceID, "replace session")
	require.Equal(t, 1, api.deleteSessionCalls, "replace session")
	require.Equal(t, 1, api.createSessionCalls, "replace session")
	require.Equal(t, 1, api.executeCalls, "replace session")
}

func TestDaytonaProviderProvisionHandlesUnusableSandbox(t *testing.T) {
	t.Run("transitional", func(t *testing.T) {
		api := newFakeAPI()
		api.sandbox.State = "pulling_snapshot"
		api.sandboxStates = []sandboxState{sandboxStateStarting, sandboxStateStarted}
		provider := newTestProvider(api)
		resourceID, err := provider.ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
			testMachineProvisioning(t, "team-snapshot", "us", ""), "token", nil, true)
		require.NoError(t, err, "transitional result")
		require.Equal(t, api.sandbox.ID, resourceID.ProviderResourceID, "transitional result")
		require.Equal(t, 2, api.getSandboxCalls, "transitional result")
		require.Equal(t, 0, api.deleteCalls, "transitional result")
	})
	t.Run("transitional timeout", func(t *testing.T) {
		api := newFakeAPI()
		api.sandbox.State = "pulling_snapshot"
		provider := newTestProvider(api)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		result, err := provider.ProvisionMachine(ctx, uuid.New(), uuid.New(),
			testMachineProvisioning(t, "team-snapshot", "us", ""), "token", nil, true)
		require.ErrorIs(t, err, context.DeadlineExceeded, "transitional timeout")
		require.Equal(t, api.sandbox.ID, result.ProviderResourceID, "transitional timeout")
		require.Equal(t, 0, api.deleteCalls, "transitional timeout")
	})
	t.Run("terminal", func(t *testing.T) {
		api := newFakeAPI()
		api.sandbox.State = "error"
		provider := newTestProvider(api)
		_, err := provider.ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
			testMachineProvisioning(t, "team-snapshot", "us", ""), "token", nil, true)
		require.ErrorIs(t, err, providers.ErrResourceReplaced, "terminal result")
		require.Equal(t, 1, api.deleteCalls, "terminal result")
	})
	t.Run("resource mismatch", func(t *testing.T) {
		api := newFakeAPI()
		api.sandbox.CPU = 4
		provider := newTestProvider(api)
		result, err := provider.ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
			testMachineProvisioning(t, "team-snapshot", "us", ""), "token", nil, true)
		require.Error(t, err, "resource mismatch = resource %q", result.ProviderResourceID)
		require.Contains(t, err.Error(),
			"resources cpu=4 memory_mb=4096 do not match resolved machine resources cpu=2 memory_mb=4096",
			"resource mismatch = resource %q", result.ProviderResourceID)
		require.Equal(t, api.sandbox.ID, result.ProviderResourceID, "resource mismatch id")
	})
}

func TestDaytonaProviderInspectAndDelete(t *testing.T) {
	api := newFakeAPI()
	provider := newTestProvider(api)
	installationID := uuid.New()
	machineID := uuid.New()
	name, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err)
	api.sandbox.Name = name
	api.sandbox.Labels = map[string]string{"omnara-machine": name}
	resourceID, found, err := provider.InspectMachine(context.Background(), installationID, machineID,
		testMachineProvisioning(t, "team-snapshot", "us", ""), "")
	if err != nil || !found || resourceID != api.sandbox.ID {
		t.Fatalf("inspect = resource %q found %v error %v", resourceID, found, err)
	}
	require.NoError(t, provider.DeleteMachine(context.Background(), installationID, machineID,
		testMachineProvisioning(t, "team-snapshot", "us", ""), resourceID), "delete daytona sandbox")
	require.Equal(t, resourceID, api.deletedResourceID, "deleted resource id")
	api.sandbox.Labels = map[string]string{"omnara-machine": "other"}
	if err := provider.DeleteMachine(context.Background(), installationID, machineID,
		testMachineProvisioning(t, "team-snapshot", "us", ""),
		resourceID); err == nil || !strings.Contains(err.Error(), "ownership label") {
		t.Fatalf("foreign machine error = %v, want ownership error", err)
	}
	if api.deleteCalls != 1 {
		t.Fatalf("deleted foreign sandbox %d times", api.deleteCalls-1)
	}
	api.sandbox.Labels = map[string]string{"omnara-machine": name}
	api.missingSandboxIDs = map[string]bool{"stale": true}
	require.NoError(t, provider.DeleteMachine(context.Background(), installationID, machineID,
		testMachineProvisioning(t, "team-snapshot", "us", ""), "stale"), "delete sandbox by allocation name")
	require.Equal(t, 2, api.deleteCalls, "delete calls")
	require.Equal(t, resourceID, api.deletedResourceID, "delete calls")
	api.missingSandboxIDs = map[string]bool{"already-absent": true, name: true}
	require.NoError(t, provider.DeleteMachine(context.Background(), installationID, machineID,
		testMachineProvisioning(t, "team-snapshot", "us", ""), "already-absent"), "delete already absent machine")
	if api.deleteCalls != 2 {
		t.Fatalf("already absent machine caused %d delete calls", api.deleteCalls-2)
	}
}

func TestDaytonaProviderDeleteMachineDeletesTheTokenSecretAfterTheSandbox(t *testing.T) {
	installationID := uuid.New()
	machineID := uuid.New()
	name, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err)
	deleteMachine := func(api *fakeAPI) error {
		api.sandbox.Name = name
		api.sandbox.Labels = map[string]string{"omnara-machine": name}
		return newTestProvider(api).DeleteMachine(context.Background(), installationID, machineID,
			testMachineProvisioning(t, "team-snapshot", "us", ""), api.sandbox.ID)
	}

	api := newFakeAPI()
	api.secretIDs = map[string]string{name: "secret-id"}
	require.NoError(t, deleteMachine(api))
	require.Equal(t, []string{"delete-sandbox", "find-secret", "delete-secret"}, api.calls)
	require.Equal(t, []string{"secret-id"}, api.deletedSecretIDs)

	api = newFakeAPI()
	api.findSecretErr = apiError{StatusCode: http.StatusInternalServerError}
	require.Error(t, deleteMachine(api))
	require.Equal(t, []string{"delete-sandbox", "find-secret"}, api.calls)

	api = newFakeAPI()
	api.findSecretErr = apiError{StatusCode: http.StatusForbidden}
	require.NoError(t, deleteMachine(api))
	require.Equal(t, []string{"delete-sandbox", "find-secret"}, api.calls)

	api = newFakeAPI()
	api.secretIDs = map[string]string{name: "secret-id"}
	api.missingSandboxIDs = map[string]bool{api.sandbox.ID: true, name: true}
	require.NoError(t, deleteMachine(api))
	require.Equal(t, []string{"find-secret", "delete-secret"}, api.calls)
}

func TestProviderCheckConnectionListsOneSandbox(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/sandbox" || r.URL.Query().Get("limit") != "1" {
			t.Errorf("request = %s %s", r.Method, r.URL)
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	err := newTestProvider(newRESTClient(server.URL, "test-token", server.Client())).CheckConnection(
		context.Background(),
		executionstore.MachineProvisioningConfig{},
	)
	require.Error(t, err, "check connection error")
	require.Contains(t, err.Error(), "401", "check connection error")
}
