package freestyle

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestProviderProvisionCreatesResizesAndStartsManagedDaemon(t *testing.T) {
	exitCode := 0
	created := ownedVM(t, vmStateRunning, 1, 2048)
	api := &fakeAPI{createResult: created, execResponse: execVMResponse{StatusCode: &exitCode}}

	result, err := newTestProvider(api).ProvisionMachine(context.Background(), testInstallationID(), testMachineID(),
		testProvisioning(t), "machine-token", map[string]string{"APP_ENV": "production"}, true)
	require.NoError(t, err, "provision freestyle VM")
	require.Equal(t, created.ID, result.ProviderResourceID, "provider resource id")
	name, err := machineName()
	require.NoError(t, err, "machine allocation name")
	request := api.createRequest
	if request.SnapshotID != "ubuntu-24.04" || request.Slug != name || request.DisplayName != name ||
		request.AutoDeleteSeconds != autoDeleteNever || !request.AutomaticRestart {
		t.Fatalf("create request = %+v", request)
	}
	require.Len(t, request.Metadata, 2, "create ownership metadata")
	require.Equal(t, "inst_caaaaaaaaaaaaaaaaaaaaaaaae", request.Metadata[installationMarkerKey],
		"create ownership metadata")
	require.Equal(t, "mch_eaaaaaaaaaaaaaaaaaaaaaaaai", request.Metadata[machineMarkerKey], "create ownership metadata")
	require.Len(t, request.Firewall.Rules, 1, "create firewall = %+v", request.Firewall)
	require.Equal(t, "allow", request.Firewall.Rules[0].Action, "create firewall = %+v", request.Firewall)
	require.True(t, request.Firewall.Rules[0].Destination.Public, "create firewall = %+v", request.Firewall)
	if request.IdleTimeoutSeconds != 0 || request.TLS != nil || result.SandboxURL != "" {
		t.Fatalf("sleep must be disabled by default: request %+v, sandbox url %q", request, result.SandboxURL)
	}
	require.Equal(t, 2, api.resizeRequest.CPU, "resize request = %+v", api.resizeRequest)
	require.Equal(t, 4096, api.resizeRequest.MemoryMB, "resize request = %+v", api.resizeRequest)
	if api.execCalls != 1 || api.execResourceID != created.ID ||
		api.execRequest.LinuxUser != "root" || api.execRequest.TimeoutMS != daemonInstallTimeoutMS {
		t.Fatalf("exec request = resource %q request %+v", api.execResourceID, api.execRequest)
	}
	require.Equal(t, daemonInstallScript, api.execRequest.Command,
		"managed daemon install command must not carry machine env")
	for _, want := range []string{
		"\nUser=root\n",
		"\nKillMode=process\n",
		"\nif cmp -s /etc/omnara/managed-daemon.sh.new /etc/omnara/managed-daemon.sh &&\n",
		"\nsystemctl restart omnara-daemon.service\n",
	} {
		require.Contains(t, daemonInstallScript, want, "managed daemon install missing %q: %s", want,
			daemonInstallScript)
	}
	rawStartScript, err := base64.StdEncoding.DecodeString(api.execRequest.Stdin)
	require.NoError(t, err, "decode start script stdin")
	startScript := string(rawStartScript)
	for _, want := range []string{
		"APP_ENV=production",
		"OMNARA_API_URL=https://api.omnara.test/v1",
		"OMNARA_MACHINE_TOKEN=machine-token",
		providers.ManagedBootstrapScriptEnvVar + "=",
	} {
		require.Contains(t, startScript, want, "managed daemon start script missing %q: %s", want, startScript)
	}
	if strings.Contains(startScript, daemonprotocol.SleepAfterEnvVar) ||
		strings.Contains(startScript, bootstrapKeepAwakeScript) {
		t.Fatalf("managed daemon start script must not enable sleep by default: %s", startScript)
	}
}

func TestProviderProvisionEnablesSleep(t *testing.T) {
	exitCode := 0
	api := &fakeAPI{
		createResult: ownedVM(t, vmStateRunning, 2, 4096),
		execResponse: execVMResponse{StatusCode: &exitCode},
	}
	provisioning := testProvisioning(t)
	provisioning.ProviderOptions["sleep_after_ms"] = rawJSON(t, 60000)

	result, err := newTestProvider(api).ProvisionMachine(context.Background(), testInstallationID(), testMachineID(),
		provisioning, "machine-token", nil, true)
	require.NoError(t, err, "provision sleeping freestyle VM")
	name, err := machineName()
	require.NoError(t, err, "machine allocation name")
	require.Equal(t, "https://"+name+".style.dev/", result.SandboxURL, "sandbox url")
	rawRequest, err := json.Marshal(api.createRequest)
	require.NoError(t, err, "encode create request")
	for _, want := range []string{
		`"idleTimeoutSeconds":60`,
		`"tls":{"rules":[{"action":"allow","domain":"` + name + `.style.dev","protocol":"http",` +
			`"source":{"public":true},"destination":{"port":8377}}]}`,
	} {
		require.Contains(t, string(rawRequest), want, "create request missing %s: %s", want, rawRequest)
	}
	startScript, err := base64.StdEncoding.DecodeString(api.execRequest.Stdin)
	require.NoError(t, err, "decode start script stdin")
	for _, want := range []string{
		daemonprotocol.SleepAfterEnvVar + "=60000",
		daemonprotocol.WakeListenAddrEnvVar + "=:8377",
		" /bin/sh -c '" + bootstrapKeepAwakeScript,
	} {
		require.Contains(t, string(startScript), want, "managed daemon start script missing %q: %s", want,
			startScript)
	}
}

func TestProviderProvisionAdoptsOwnedVMAfterAmbiguousCreate(t *testing.T) {
	exitCode := 0
	existing := ownedVM(t, vmStateRunning, 2, 4096)
	api := &fakeAPI{
		createErr:    errors.New("ambiguous transport failure"),
		execResponse: execVMResponse{StatusCode: &exitCode},
	}
	api.getFunc = func(string) (vm, bool, error) {
		if len(api.getLookups) == 1 {
			return vm{}, false, nil
		}
		return existing, true, nil
	}

	result, err := newTestProvider(api).ProvisionMachine(context.Background(), testInstallationID(), testMachineID(),
		testProvisioning(t), "machine-token", nil, true)
	require.NoError(t, err, "adopt existing VM = %+v", result)
	require.Equal(t, existing.ID, result.ProviderResourceID, "adopt existing VM = %+v", result)
	require.Len(t, api.getLookups, 2, "adoption lookups")
	require.Equal(t, 1, api.execCalls, "adoption lookups")
}

func TestProviderProvisionRejectsForeignVMBeforeMutation(t *testing.T) {
	foreign := ownedVM(t, vmStateRunning, 2, 4096)
	foreign.Metadata[machineMarkerKey] = "someone-else"
	api := &fakeAPI{getFunc: func(string) (vm, bool, error) { return foreign, true, nil }}

	result, err := newTestProvider(api).ProvisionMachine(context.Background(), testInstallationID(), testMachineID(),
		testProvisioning(t), "machine-token", nil, true)
	require.Error(t, err, "foreign VM error")
	require.Contains(t, err.Error(), "expected ownership metadata", "foreign VM error")
	if result.ProviderResourceID != "" || api.startCalls != 0 || api.execCalls != 0 {
		t.Fatalf("foreign VM result = %+v starts = %d execs = %d", result, api.startCalls, api.execCalls)
	}
}

func TestProviderProvisionRejectsOversizedSnapshotPermanently(t *testing.T) {
	oversized := ownedVM(t, vmStateRunning, 4, 8192)
	api := &fakeAPI{getFunc: func(string) (vm, bool, error) { return oversized, true, nil }}

	result, err := newTestProvider(api).ProvisionMachine(context.Background(), testInstallationID(), testMachineID(),
		testProvisioning(t), "machine-token", nil, true)
	require.ErrorIs(t, err, providers.ErrPermanent, "oversized snapshot error = %v, want permanent error", err)
	if result.ProviderResourceID != oversized.ID || api.resizeRequest != (resizeVMRequest{}) || api.execCalls != 0 {
		t.Fatalf("oversized result = %+v resize = %+v execs = %d", result, api.resizeRequest, api.execCalls)
	}
}

func TestProviderProvisionStartsPausedVM(t *testing.T) {
	exitCode := 0
	api := &fakeAPI{
		getFunc:      func(string) (vm, bool, error) { return ownedVM(t, vmStatePaused, 2, 4096), true, nil },
		startResult:  ownedVM(t, vmStateRunning, 2, 4096),
		execResponse: execVMResponse{StatusCode: &exitCode},
	}

	_, err := newTestProvider(api).ProvisionMachine(context.Background(), testInstallationID(), testMachineID(),
		testProvisioning(t), "machine-token", nil, true)
	require.NoError(t, err, "provision paused VM")
	require.Equal(t, 1, api.startCalls, "paused VM starts")
	require.Equal(t, 1, api.execCalls, "paused VM starts")
}

func TestProviderProvisionReportsFailedDaemonInstall(t *testing.T) {
	failedExit := 1
	for _, test := range []struct {
		name     string
		response execVMResponse
		want     string
	}{
		{name: "non-zero exit", response: execVMResponse{StatusCode: &failedExit}, want: "exited with status 1"},
		{name: "timeout", response: execVMResponse{}, want: "timed out"},
	} {
		t.Run(test.name, func(t *testing.T) {
			running := ownedVM(t, vmStateRunning, 2, 4096)
			api := &fakeAPI{
				getFunc:      func(string) (vm, bool, error) { return running, true, nil },
				execResponse: test.response,
			}
			result, err := newTestProvider(api).ProvisionMachine(context.Background(), testInstallationID(),
				testMachineID(), testProvisioning(t), "machine-token", nil, true)
			require.Error(t, err, "daemon install error")
			require.Contains(t, err.Error(), test.want, "daemon install error")
			require.Equal(t, running.ID, result.ProviderResourceID, "provider resource id")
		})
	}
}

func TestProviderWakeRequestsSandboxURL(t *testing.T) {
	for _, test := range []struct {
		status  int
		wantErr bool
	}{{status: http.StatusNoContent}, {status: http.StatusBadGateway, wantErr: true}} {
		methods := make(chan string, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			methods <- r.Method
			w.WriteHeader(test.status)
		}))
		err := (&provider{wakeTransport: server.Client().Transport}).WakeMachine(context.Background(),
			providers.WakeMachineInput{SandboxURL: server.URL})
		server.Close()
		require.Equal(t, test.wantErr, err != nil, "wake with HTTP %d error = %v", test.status, err)
		require.Equal(t, http.MethodGet, <-methods, "wake method")
	}
}

func TestProviderInspectFindsVMByAllocationName(t *testing.T) {
	name, err := machineName()
	require.NoError(t, err)
	target := ownedVM(t, vmStateRunning, 2, 4096)
	api := &fakeAPI{getFunc: func(string) (vm, bool, error) { return target, true, nil }}
	resourceID, found, err := newTestProvider(api).InspectMachine(context.Background(), testInstallationID(),
		testMachineID(), testProvisioning(t), "")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, target.ID, resourceID)
	require.Equal(t, []string{name}, api.getLookups)
}

func TestProviderDeleteChecksOwnership(t *testing.T) {
	foreign := ownedVM(t, vmStateRunning, 2, 4096)
	foreign.Metadata[installationMarkerKey] = "someone-else"
	api := &fakeAPI{getFunc: func(string) (vm, bool, error) { return foreign, true, nil }}
	err := newTestProvider(api).DeleteMachine(context.Background(), testInstallationID(), testMachineID(),
		testProvisioning(t), foreign.ID)
	if err == nil || !strings.Contains(err.Error(), "expected ownership metadata") || api.deleteCalls != 0 {
		t.Fatalf("foreign delete error = %v, delete calls = %d", err, api.deleteCalls)
	}
}

func TestProviderCheckConnectionListsOneVM(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/vms" || r.URL.Query().Get("limit") != "1" {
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
