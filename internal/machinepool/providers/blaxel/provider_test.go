package blaxel

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

func TestBlaxelProviderProvisionCreatesSandboxAndDaemon(t *testing.T) {
	api := newFakeAPI()
	provider := newTestProvider(api)
	machineID := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	machineProvisioning := testMachineProvisioning(t, nil)

	result, err := provider.ProvisionMachine(
		context.Background(),
		testInstallationID(),
		machineID,
		machineProvisioning,
		"machine-token",
		nil,
		true,
	)
	if err != nil {
		t.Fatalf("provision blaxel machine: %v", err)
	}
	wantName, err := providers.MachineAllocationName(testInstallationID(), machineID)
	if err != nil {
		t.Fatalf("blaxel sandbox name: %v", err)
	}
	if result.ProviderResourceID != wantName {
		t.Fatalf("provider resource id = %q, want %q", result.ProviderResourceID, wantName)
	}
	if len(api.createRequests) != 1 {
		t.Fatalf("create requests = %d, want 1", len(api.createRequests))
	}
	create := api.createRequests[0]
	wantLabels := mustSandboxOwnershipLabels(t, testInstallationID(), machineID)
	if create.Metadata.Name != wantName ||
		create.Metadata.Labels[installationLabel] != wantLabels[installationLabel] ||
		create.Metadata.Labels[machineLabel] != wantLabels[machineLabel] ||
		!strings.HasPrefix(create.Metadata.Labels[installationLabel], "inst_") ||
		!strings.HasPrefix(create.Metadata.Labels[machineLabel], "mch_") ||
		create.Spec.Region != "us-pdx-1" ||
		create.Spec.Runtime.Image != "blaxel/base-image:latest" ||
		create.Spec.Runtime.Memory != 1024 || len(create.Spec.Runtime.Ports) != 0 {
		t.Fatalf("unexpected create request: %+v", create)
	}
	env := sandboxEnvMap(create.Spec.Runtime.Envs)
	if len(env) != 3 ||
		env["OMNARA_API_URL"] != "https://api.omnara.test/v1" ||
		env["OMNARA_INSTALLER_URL"] != "https://api.omnara.test/install/omnarad.sh" ||
		env["OMNARA_MACHINE_TOKEN"] != daemonprotocol.ProviderInjectedMachineToken {
		t.Fatalf("unexpected sandbox env: %+v", create.Spec.Runtime.Envs)
	}
	if create.Spec.Network == nil || len(create.Spec.Network.Proxy.Routing) != 1 {
		t.Fatalf("unexpected sandbox network: %+v", create.Spec.Network)
	}
	route := create.Spec.Network.Proxy.Routing[0]
	if !slices.Equal(route.Destinations, []string{"api.omnara.test"}) || len(route.Secrets) != 1 {
		t.Fatalf("unexpected proxy route: %+v", route)
	}
	for secretName, secretValue := range route.Secrets {
		if !strings.HasPrefix(secretName, "omnara-machine-token-") || secretValue != "machine-token" ||
			route.Headers[daemonprotocol.MachineTokenHeader] != "{{SECRET:"+secretName+"}}" || len(route.Headers) != 1 {
			t.Fatalf("unexpected proxy route: %+v", route)
		}
	}
	if _, ok := env[testStartupScriptEnvVar]; ok {
		t.Fatalf("startup payload should be omitted: %+v", create.Spec.Runtime.Envs)
	}
	if len(api.processRequests) != 1 {
		t.Fatalf("process requests = %d, want 1", len(api.processRequests))
	}
	process := api.processRequests[0]
	if process.Name != daemonProcessName || !process.KeepAlive ||
		process.Timeout != 0 || process.WaitForCompletion {
		t.Fatalf("unexpected process request: %+v", process)
	}
	if process.Command != providers.ManagedBootScript() {
		t.Fatalf("process command = %q, want daemon launcher", process.Command)
	}
}

func TestBlaxelProviderProvisionEnablesSleepWithInitialAwakeProcess(t *testing.T) {
	api := newFakeAPI()
	provider := newTestProvider(api)
	result, err := provider.ProvisionMachine(
		context.Background(),
		testInstallationID(),
		uuid.New(),
		testMachineProvisioning(t, map[string]any{"sleep_after_ms": 45000}),
		"machine-token",
		nil,
		true,
	)
	if err != nil {
		t.Fatalf("provision sleeping blaxel machine: %v", err)
	}
	if result.SandboxURL == "" {
		t.Fatal("sleeping blaxel machine omitted sandbox url")
	}
	if provider.ProvisioningTimeout() != time.Minute {
		t.Fatalf("provisioning timeout = %s", provider.ProvisioningTimeout())
	}
	env := sandboxEnvMap(api.createRequests[0].Spec.Runtime.Envs)
	if env[daemonprotocol.SleepAfterEnvVar] != "45000" ||
		env[daemonprotocol.WakeListenAddrEnvVar] != ":"+
			strconv.Itoa(daemonprotocol.WakeListenerPort) ||
		env[daemonprotocol.SleepPlatformEnvVar] != daemonprotocol.SleepPlatformBlaxel {
		t.Fatalf("unexpected sleep env: %+v", env)
	}
	ports := api.createRequests[0].Spec.Runtime.Ports
	if len(ports) != 1 || ports[0].Name != wakePortName ||
		ports[0].Protocol != wakePortProtocol ||
		ports[0].Target != daemonprotocol.WakeListenerPort {
		t.Fatalf("unexpected sleep ports: %+v", ports)
	}
	if len(api.processRequests) != 1 {
		t.Fatalf("process requests = %d, want 1", len(api.processRequests))
	}
	process := api.processRequests[0]
	if process.Name != daemonProcessName || process.KeepAlive || process.Timeout != 0 ||
		process.WaitForCompletion {
		t.Fatalf("unexpected daemon process: %+v", process)
	}
	managedBoot := providers.ManagedBootScript()
	if !strings.HasSuffix(process.Command, managedBoot) ||
		!strings.Contains(
			process.Command,
			"omnara_awake_process_name_prefix="+daemonprotocol.BlaxelAwakeProcessNamePrefix,
		) {
		t.Fatalf("daemon process is missing the awake process boot preamble: %q", process.Command)
	}
	processName := daemonprotocol.BlaxelAwakeProcessName(4242)
	awakeProcess, found := api.processesByName[result.ProviderResourceID+"/"+processName]
	if !found || normalizeSandboxProcessStatus(awakeProcess.Status) != processStatusRunning ||
		!awakeProcess.KeepAlive {
		t.Fatalf("initial awake process = %+v found=%t", awakeProcess, found)
	}
}

func TestBlaxelProviderWakeUsesSandboxPort(t *testing.T) {
	api := newFakeAPI()
	provider := newTestProvider(api)
	input := providers.WakeMachineInput{
		ProviderResourceID: "omnara-mch-test",
		SandboxURL:         "https://sbx-test.bl.run",
	}
	if err := provider.WakeMachine(context.Background(), input); err != nil {
		t.Fatalf("wake blaxel machine: %v", err)
	}
	if api.wakeTarget.Metadata.Name != input.ProviderResourceID ||
		api.wakeTarget.Metadata.URL != input.SandboxURL {
		t.Fatalf("unexpected wake target: %+v", api.wakeTarget)
	}

	wakeErr := errors.New("wake failed")
	api.wakeErr = wakeErr
	if err := provider.WakeMachine(context.Background(), input); !errors.Is(err, wakeErr) {
		t.Fatalf("failed wake error = %v, want %v", err, wakeErr)
	}
}

func TestBlaxelProviderProvisionIncludesMachineEnv(t *testing.T) {
	api := newFakeAPI()
	provider := newTestProvider(api)

	_, err := provider.ProvisionMachine(
		context.Background(),
		testInstallationID(),
		uuid.New(),
		testMachineProvisioning(t, nil),
		"machine-token",
		map[string]string{"APP_ENV": "production", "GITHUB_TOKEN": "resolved-secret"},
		true,
	)
	if err != nil {
		t.Fatalf("provision blaxel machine: %v", err)
	}
	if len(api.createRequests) != 1 {
		t.Fatalf("create requests = %d, want 1", len(api.createRequests))
	}
	env := sandboxEnvMap(api.createRequests[0].Spec.Runtime.Envs)
	if env["APP_ENV"] != "production" || env["GITHUB_TOKEN"] != "resolved-secret" {
		t.Fatalf("sandbox env missing machine env: %+v", env)
	}
	if env["OMNARA_API_URL"] == "" || env["OMNARA_MACHINE_TOKEN"] != daemonprotocol.ProviderInjectedMachineToken {
		t.Fatalf("sandbox env missing bootstrap env: %+v", env)
	}
}

func TestBlaxelProviderProvisionRejectsAnAPIURLThatCannotBeInjected(t *testing.T) {
	for _, apiURL := range []string{"http://api.omnara.test/v1", "https://203.0.113.10/v1"} {
		api := newFakeAPI()
		provider := newTestProvider(api)
		provider.omnaraAPIURL = apiURL

		_, err := provider.ProvisionMachine(
			context.Background(),
			testInstallationID(),
			uuid.New(),
			testMachineProvisioning(t, map[string]any{"startup_script": "echo ready\n"}),
			"machine-token",
			nil,
			true,
		)
		if !errors.Is(err, providers.ErrPermanent) || len(api.createRequests) != 0 {
			t.Fatalf("api url %s: error = %v creates = %d, want a permanent error before any sandbox",
				apiURL, err, len(api.createRequests))
		}
	}
}

func TestBlaxelProviderProvisionRunsStartupScriptBeforeDaemon(t *testing.T) {
	api := newFakeAPI()
	provider := newTestProvider(api)
	startupScript := "echo startup-ready\n"

	_, err := provider.ProvisionMachine(
		context.Background(),
		testInstallationID(),
		uuid.New(),
		testMachineProvisioning(t, map[string]any{"startup_script": startupScript}),
		"machine-token",
		nil,
		true,
	)
	if err != nil {
		t.Fatalf("provision blaxel machine: %v", err)
	}
	process := api.processRequests[0]
	wantCommand := providers.ManagedBootScript()
	if process.Command != wantCommand {
		t.Fatalf("process command does not run startup before daemon")
	}
	env := sandboxEnvMap(api.createRequests[0].Spec.Runtime.Envs)
	wantPayload := base64.StdEncoding.EncodeToString([]byte(providers.StartupScriptWithoutProxyEnv(startupScript)))
	if env[testStartupScriptEnvVar] != wantPayload {
		t.Fatalf("startup payload = %q, want %q", env[testStartupScriptEnvVar], wantPayload)
	}
}

func TestBlaxelProviderProvisionWithInternetAllowlistTurnsOnFirewall(t *testing.T) {
	api := newFakeAPI()
	provider := newTestProvider(api)
	provider.daemonDownloadURLs = []string{"https://releases.omnara.test/omnarad/"}
	startupScript := "git clone https://github.com/acme/repo\n"

	_, err := provider.ProvisionMachine(
		context.Background(),
		testInstallationID(),
		uuid.New(),
		testMachineProvisioning(t, map[string]any{
			"internet_allowlist": []string{" GET:docs.example.com"},
			"startup_script":     startupScript,
		}),
		"machine-token",
		map[string]string{
			"SANDBOX_DISABLE_PROCESS_LOGGING": "true", "HTTPS_PROXY": "http://user:1", "http_proxy": "http://user:2",
			"Ssl_Cert_File": "/user/mixed.pem",
		},
		true,
	)
	if err != nil {
		t.Fatalf("provision blaxel machine: %v", err)
	}
	network := api.createRequests[0].Spec.Network
	if network == nil || network.Firewall == nil || !slices.Equal(network.Firewall.Rulesets, []string{"proxy"}) {
		t.Fatalf("firewall = %+v, want proxy ruleset", network)
	}
	wantDomains := []string{
		"api.omnara.test/v1/daemon/",
		"GET:api.omnara.test/install/",
		"GET:releases.omnara.test/omnarad/",
		"GET:docs.example.com",
	}
	if !slices.Equal(network.Proxy.AllowedDomains, wantDomains) {
		t.Fatalf("allowed domains = %q, want %q", network.Proxy.AllowedDomains, wantDomains)
	}
	route := network.Proxy.Routing[0]
	if len(route.Secrets) != 1 {
		t.Fatalf("proxy route secrets = %d, want 1", len(route.Secrets))
	}
	for secretName := range route.Secrets {
		secret := "{{SECRET:" + secretName + "}}"
		if len(route.Headers) != 2 || route.Headers["Authorization"] != "Bearer "+secret ||
			route.Headers[daemonprotocol.MachineTokenHeader] != secret {
			t.Fatalf("proxy route headers = %+v, want injected Authorization and machine token", route.Headers)
		}
	}
	env := sandboxEnvMap(api.createRequests[0].Spec.Runtime.Envs)
	wantProviderEnv := "HTTP_PROXY,HTTPS_PROXY,NO_PROXY,http_proxy,https_proxy,no_proxy," +
		"SSL_CERT_FILE,REQUESTS_CA_BUNDLE,CURL_CA_BUNDLE,NODE_EXTRA_CA_CERTS"
	if env[daemonprotocol.ProviderEnvVar] != wantProviderEnv {
		t.Fatalf("provider env = %q, want %q", env[daemonprotocol.ProviderEnvVar], wantProviderEnv)
	}
	_, hasUserHTTPSProxy := env["HTTPS_PROXY"]
	_, hasUserLowercaseProxy := env["http_proxy"]
	if hasUserHTTPSProxy || hasUserLowercaseProxy || env["Ssl_Cert_File"] != "/user/mixed.pem" ||
		env["SANDBOX_DISABLE_PROCESS_LOGGING"] != "true" {
		t.Fatalf("sandbox env = %+v, want the machine env without connection settings", env)
	}
	wantStartupScript := "export HTTPS_PROXY='http://user:1' http_proxy='http://user:2'\n" + startupScript
	if env[testStartupScriptEnvVar] != base64.StdEncoding.EncodeToString([]byte(wantStartupScript)) {
		t.Fatalf("startup payload = %q, want the user's connection settings before the script",
			env[testStartupScriptEnvVar])
	}
	if api.processRequests[0].Command != testConnectionEnvExport+"\n"+providers.ManagedBootScript() {
		t.Fatalf("process command = %q, want the connection export before the daemon launcher",
			api.processRequests[0].Command)
	}

	provider.daemonDownloadURLs = []string{
		"https://github.com/omnara-ai/omnara/releases/download/", "https://release-assets.githubusercontent.com/",
	}
	if _, err := provider.ProvisionMachine(
		context.Background(),
		testInstallationID(),
		uuid.New(),
		testMachineProvisioning(t, map[string]any{"internet_allowlist": []string{}}),
		"machine-token",
		nil,
		true,
	); err != nil {
		t.Fatalf("provision with GitHub download URLs: %v", err)
	}
	domains := api.createRequests[len(api.createRequests)-1].Spec.Network.Proxy.AllowedDomains
	wantDownloadDomains := []string{
		"GET:github.com/omnara-ai/omnara/releases/download/", "GET:release-assets.githubusercontent.com/",
	}
	if !slices.Equal(domains[2:], wantDownloadDomains) {
		t.Fatalf("download domains = %q, want %q", domains[2:], wantDownloadDomains)
	}

	for _, downloadURLs := range [][]string{nil, {"https://releases.example.test:8443/omnarad/"}} {
		provider.daemonDownloadURLs = downloadURLs
		_, err = provider.ProvisionMachine(
			context.Background(),
			testInstallationID(),
			uuid.New(),
			testMachineProvisioning(t, map[string]any{"internet_allowlist": []string{}}),
			"machine-token",
			nil,
			true,
		)
		if !errors.Is(err, providers.ErrPermanent) || !strings.Contains(err.Error(), "daemon download URLs") {
			t.Fatalf("provision with download URLs %q error = %v, want permanent download URL error", downloadURLs, err)
		}
	}
}

func TestBlaxelProviderProvisionWithoutInternetAllowlistKeepsMachineEnvOnTheSandbox(t *testing.T) {
	api := newFakeAPI()
	machineEnv := map[string]string{"APP_ENV": "test", "HTTPS_PROXY": "http://user:1"}
	if _, err := newTestProvider(api).ProvisionMachine(
		context.Background(), testInstallationID(), uuid.New(),
		testMachineProvisioning(t, nil), "machine-token", machineEnv, true,
	); err != nil {
		t.Fatalf("provision blaxel machine: %v", err)
	}
	env := sandboxEnvMap(api.createRequests[0].Spec.Runtime.Envs)
	_, hasProviderEnv := env[daemonprotocol.ProviderEnvVar]
	if hasProviderEnv || env["APP_ENV"] != "test" || env["HTTPS_PROXY"] != "http://user:1" {
		t.Fatalf("sandbox env = %+v, want the machine env and no provider env", env)
	}
}

func TestBlaxelProviderProvisionRetryConvergesOnExistingSandbox(t *testing.T) {
	api := newFakeAPI()
	provider := newTestProvider(api)
	machineID := uuid.New()
	name, err := providers.MachineAllocationName(testInstallationID(), machineID)
	if err != nil {
		t.Fatalf("blaxel sandbox name: %v", err)
	}
	target := sandbox{
		Metadata: resourceMetadata{
			Name: name, URL: "https://sbx-existing.test.bl.run",
			Labels: mustSandboxOwnershipLabels(t, testInstallationID(), machineID),
		},
		Status: "DEPLOYED",
	}
	api.sandboxesByName[name] = target
	api.processesByName[name+"/"+daemonProcessName] = sandboxProcess{
		Status: processStatusRunning, KeepAlive: true,
	}

	result, err := provider.ProvisionMachine(
		context.Background(),
		testInstallationID(),
		machineID,
		testMachineProvisioning(t, nil),
		"retry-token",
		nil,
		true,
	)
	if err != nil {
		t.Fatalf("provision existing blaxel machine: %v", err)
	}
	if result.ProviderResourceID != name || len(api.sandboxesByName) != 1 ||
		len(api.processRequests) != 0 {
		t.Fatalf(
			"result=%q sandboxes=%d process requests=%d",
			result.ProviderResourceID,
			len(api.sandboxesByName),
			len(api.processRequests),
		)
	}
}

func TestBlaxelProviderProvisionRejectsMissingCreateConflict(t *testing.T) {
	api := newFakeAPI()
	api.createErr = apiError{StatusCode: http.StatusConflict}
	provider := newTestProvider(api)

	_, err := provider.ProvisionMachine(
		context.Background(),
		testInstallationID(),
		uuid.New(),
		testMachineProvisioning(t, nil),
		"machine-token",
		nil,
		true,
	)
	if err == nil || !strings.Contains(err.Error(), "create conflicted but the sandbox is not usable") {
		t.Fatalf("provision error = %v, want unusable conflict error", err)
	}
	if len(api.createRequests) != 1 || len(api.processRequests) != 0 || len(api.deletedNames) != 0 {
		t.Fatalf(
			"creates=%d processes=%d deleted=%v",
			len(api.createRequests),
			len(api.processRequests),
			api.deletedNames,
		)
	}
}

func TestBlaxelProviderProvisionReturnsDaemonStartError(t *testing.T) {
	api := newFakeAPI()
	startErr := errors.New("start failed")
	api.startProcessErr = startErr
	provider := newTestProvider(api)

	result, err := provider.ProvisionMachine(
		context.Background(),
		testInstallationID(),
		uuid.New(),
		testMachineProvisioning(t, nil),
		"machine-token",
		nil,
		true,
	)
	if !errors.Is(err, startErr) {
		t.Fatalf("provision error = %v, want %v", err, startErr)
	}
	if result.ProviderResourceID == "" {
		t.Fatal("daemon start error omitted the observed provider resource id")
	}
}

func TestBlaxelProviderProvisionRejectsNonRunningDaemonProcess(t *testing.T) {
	api := newFakeAPI()
	api.processStatus = "completed"
	provider := newTestProvider(api)

	result, err := provider.ProvisionMachine(
		context.Background(),
		testInstallationID(),
		uuid.New(),
		testMachineProvisioning(t, nil),
		"machine-token",
		nil,
		true,
	)
	if err == nil || !strings.Contains(err.Error(), `started with status "completed"`) {
		t.Fatalf("provision error = %v, want non-running daemon process error", err)
	}
	if result.ProviderResourceID == "" {
		t.Fatal("daemon status error omitted the observed provider resource id")
	}
}

func TestStartupScriptWithConnectionOverrides(t *testing.T) {
	for _, test := range []struct {
		name       string
		script     string
		machineEnv map[string]string
		want       string
	}{
		{name: "no script", machineEnv: map[string]string{"REQUESTS_CA_BUNDLE": "/user/ca.pem"}, want: ""},
		{
			name: "no overrides", script: "echo ready\n",
			machineEnv: map[string]string{"APP_ENV": "prod"}, want: "echo ready\n",
		},
		{
			name: "certificate override", script: "echo ready\n",
			machineEnv: map[string]string{"REQUESTS_CA_BUNDLE": "/user/it's.pem", "APP_ENV": "prod"},
			want:       "export REQUESTS_CA_BUNDLE='/user/it'\\''s.pem'\necho ready\n",
		},
		{
			name: "one proxy spelling", script: "echo ready\n",
			machineEnv: map[string]string{"https_proxy": "http://corp:3128"},
			want:       "export https_proxy='http://corp:3128'\necho ready\n",
		},
		{
			name: "both proxy spellings", script: "echo ready\n",
			machineEnv: map[string]string{"HTTPS_PROXY": "http://upper:1", "https_proxy": "http://lower:2"},
			want:       "export HTTPS_PROXY='http://upper:1' https_proxy='http://lower:2'\necho ready\n",
		},
		{
			name: "mixed case is another variable", script: "echo ready\n",
			machineEnv: map[string]string{"Https_Proxy": "http://corp:3128"}, want: "echo ready\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := startupScriptWithConnectionOverrides(test.script, test.machineEnv); got != test.want {
				t.Fatalf("startup script = %q, want %q", got, test.want)
			}
		})
	}
}

const testConnectionEnvExport = `export http_proxy="$HTTP_PROXY" https_proxy="$HTTPS_PROXY" no_proxy="$NO_PROXY"`

func TestEnsureDaemonProcessExportsConnectionEnvFirstWhenFirewalled(t *testing.T) {
	for _, test := range []struct {
		name         string
		sleepEnabled bool
		firewalled   bool
		want         string
	}{
		{name: "normal", want: providers.ManagedBootScript()},
		{name: "firewalled", firewalled: true, want: testConnectionEnvExport + "\n" + providers.ManagedBootScript()},
		{
			name: "firewalled with sleep", sleepEnabled: true, firewalled: true,
			want: testConnectionEnvExport + "\n" + managedBootScriptWithAwakeProcess(providers.ManagedBootScript()),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := newFakeAPI()
			api.processKeepAlive = new(bool)
			*api.processKeepAlive = !test.sleepEnabled
			target := sandbox{Metadata: resourceMetadata{Name: "sandbox"}}
			if _, err := ensureDaemonProcess(
				context.Background(), api, target, "", test.sleepEnabled, test.firewalled,
			); err != nil {
				t.Fatalf("ensure daemon process: %v", err)
			}
			if api.processRequests[0].Command != test.want {
				t.Fatalf("process command = %q, want %q", api.processRequests[0].Command, test.want)
			}
		})
	}
}

func TestEnsureDaemonProcessRejectsMismatchedKeepAlive(t *testing.T) {
	tests := []struct {
		name         string
		sleepEnabled bool
		keepAlive    bool
		existing     bool
	}{
		{name: "existing with sleep disabled", keepAlive: false, existing: true},
		{name: "existing with sleep enabled", sleepEnabled: true, keepAlive: true, existing: true},
		{name: "started with sleep disabled", keepAlive: false},
		{name: "started with sleep enabled", sleepEnabled: true, keepAlive: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			api := newFakeAPI()
			target := sandbox{Metadata: resourceMetadata{Name: "sandbox"}}
			if test.existing {
				api.processesByName["sandbox/"+daemonProcessName] = sandboxProcess{
					Status: processStatusRunning, KeepAlive: test.keepAlive,
				}
			} else {
				api.processKeepAlive = &test.keepAlive
			}

			_, err := ensureDaemonProcess(
				context.Background(), api, target, "", test.sleepEnabled, false,
			)
			if err == nil || !strings.Contains(err.Error(), "keep-alive") {
				t.Fatalf("ensure daemon process error = %v, want keep-alive mismatch", err)
			}
		})
	}
}

func TestBlaxelProviderProvisionReplacesUnusableSandbox(t *testing.T) {
	for _, status := range []string{"FAILED", "TERMINATED", "DEACTIVATED"} {
		t.Run(status, func(t *testing.T) {
			api := newFakeAPI()
			provider := newTestProvider(api)
			machineID := uuid.New()
			name, err := providers.MachineAllocationName(testInstallationID(), machineID)
			if err != nil {
				t.Fatalf("blaxel sandbox name: %v", err)
			}
			api.sandboxesByName[name] = sandbox{
				Metadata: resourceMetadata{
					Name: name, URL: "https://sbx-old.test.bl.run",
					Labels: mustSandboxOwnershipLabels(t, testInstallationID(), machineID),
				},
				Status: sandboxDeploymentStatus(status),
			}

			_, err = provider.ProvisionMachine(
				context.Background(),
				testInstallationID(),
				machineID,
				testMachineProvisioning(t, nil),
				"machine-token",
				nil,
				true,
			)
			if !errors.Is(err, providers.ErrResourceReplaced) {
				t.Fatalf("first provision after %s conflict error = %v", status, err)
			}
			if len(api.deletedNames) != 1 || api.deletedNames[0] != name ||
				len(api.createRequests) != 1 || len(api.processRequests) != 0 {
				t.Fatalf(
					"deleted=%v creates=%d processes=%d",
					api.deletedNames,
					len(api.createRequests),
					len(api.processRequests),
				)
			}

			result, err := provider.ProvisionMachine(
				context.Background(),
				testInstallationID(),
				machineID,
				testMachineProvisioning(t, nil),
				"machine-token",
				nil,
				true,
			)
			if err != nil {
				t.Fatalf("retry provision after %s conflict: %v", status, err)
			}
			if result.ProviderResourceID != name || len(api.deletedNames) != 1 ||
				len(api.createRequests) != 2 || len(api.processRequests) != 1 {
				t.Fatalf(
					"result=%q deleted=%v creates=%d processes=%d",
					result.ProviderResourceID,
					api.deletedNames,
					len(api.createRequests),
					len(api.processRequests),
				)
			}
		})
	}
}

func TestBlaxelProviderProvisionWaitsForDeployingSandbox(t *testing.T) {
	savedPollInterval := sandboxDeploymentPollInterval
	sandboxDeploymentPollInterval = time.Millisecond
	t.Cleanup(func() { sandboxDeploymentPollInterval = savedPollInterval })
	machineID := uuid.New()
	sandboxName, err := providers.MachineAllocationName(testInstallationID(), machineID)
	if err != nil {
		t.Fatalf("blaxel sandbox name: %v", err)
	}
	for _, test := range []struct {
		name           string
		nextStatuses   []sandboxDeploymentStatus
		timeout        time.Duration
		wantErr        error
		wantResourceID string
		wantDeleted    []string
		wantProcesses  int
	}{
		{
			name:           "deployed",
			nextStatuses:   []sandboxDeploymentStatus{"DEPLOYING", "DEPLOYED"},
			wantResourceID: sandboxName,
			wantProcesses:  1,
		},
		{
			name:         "failed",
			nextStatuses: []sandboxDeploymentStatus{"FAILED"},
			wantErr:      providers.ErrResourceReplaced,
			wantDeleted:  []string{sandboxName},
		},
		{
			name:           "timeout",
			timeout:        10 * time.Millisecond,
			wantErr:        context.DeadlineExceeded,
			wantResourceID: sandboxName,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := newFakeAPI()
			api.nextStatuses = test.nextStatuses
			api.sandboxesByName[sandboxName] = sandbox{
				Metadata: resourceMetadata{
					Name: sandboxName, URL: "https://sbx-deploying.test.bl.run",
					Labels: mustSandboxOwnershipLabels(t, testInstallationID(), machineID),
				},
				Status: "DEPLOYING",
			}
			ctx := context.Background()
			if test.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, test.timeout)
				defer cancel()
			}

			result, err := newTestProvider(api).ProvisionMachine(
				ctx,
				testInstallationID(),
				machineID,
				testMachineProvisioning(t, nil),
				"machine-token",
				nil,
				true,
			)
			if !errors.Is(err, test.wantErr) || result.ProviderResourceID != test.wantResourceID ||
				len(api.nextStatuses) != 0 || !slices.Equal(api.deletedNames, test.wantDeleted) ||
				len(api.processRequests) != test.wantProcesses {
				t.Fatalf(
					"provision error = %v resource = %q unread statuses = %v deleted = %v process requests = %d",
					err,
					result.ProviderResourceID,
					api.nextStatuses,
					api.deletedNames,
					len(api.processRequests),
				)
			}
		})
	}
}

func TestBlaxelProviderProvisionRejectsNonReadySandbox(t *testing.T) {
	for _, test := range []struct {
		name   string
		status string
	}{
		{name: "uploading", status: "UPLOADING"},
		{name: "building", status: "BUILDING"},
		{name: "built", status: "BUILT"},
		{name: "deleting", status: "DELETING"},
		{name: "deactivating", status: "DEACTIVATING"},
		{name: "empty", status: ""},
		{name: "unknown", status: "UNKNOWN"},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := newFakeAPI()
			provider := newTestProvider(api)
			machineID := uuid.New()
			name, err := providers.MachineAllocationName(testInstallationID(), machineID)
			if err != nil {
				t.Fatalf("blaxel sandbox name: %v", err)
			}
			api.sandboxesByName[name] = sandbox{
				Metadata: resourceMetadata{
					Name: name, URL: "https://sbx-old.test.bl.run",
					Labels: mustSandboxOwnershipLabels(t, testInstallationID(), machineID),
				},
				Status: sandboxDeploymentStatus(test.status),
			}

			_, err = provider.ProvisionMachine(
				context.Background(),
				testInstallationID(),
				machineID,
				testMachineProvisioning(t, nil),
				"machine-token",
				nil,
				true,
			)
			if err == nil || !strings.Contains(err.Error(), "not ready") {
				t.Fatalf("provision error = %v, want non-ready sandbox error", err)
			}
			if len(api.deletedNames) != 0 || len(api.processRequests) != 0 {
				t.Fatalf("deleted=%v process requests=%d", api.deletedNames, len(api.processRequests))
			}
		})
	}
}

func TestBlaxelProviderProvisionRejectsNameCollision(t *testing.T) {
	for _, status := range []string{"DEPLOYED", "FAILED"} {
		t.Run(status, func(t *testing.T) {
			api := newFakeAPI()
			provider := newTestProvider(api)
			machineID := uuid.New()
			name, err := providers.MachineAllocationName(testInstallationID(), machineID)
			if err != nil {
				t.Fatalf("blaxel sandbox name: %v", err)
			}
			api.sandboxesByName[name] = sandbox{
				Metadata: resourceMetadata{
					Name: name, URL: "https://sbx-collision.test.bl.run",
					Labels: map[string]string{
						installationLabel: mustSandboxOwnershipLabels(
							t, testInstallationID(), machineID,
						)[installationLabel],
						machineLabel: "other",
					},
				},
				Status: sandboxDeploymentStatus(status),
			}

			_, err = provider.ProvisionMachine(
				context.Background(),
				testInstallationID(),
				machineID,
				testMachineProvisioning(t, nil),
				"machine-token",
				nil,
				true,
			)
			if err == nil || !strings.Contains(err.Error(), "ownership label") {
				t.Fatalf("provision collision error = %v", err)
			}
			if len(api.deletedNames) != 0 || len(api.processRequests) != 0 {
				t.Fatalf("deleted=%v process requests=%d", api.deletedNames, len(api.processRequests))
			}
		})
	}
}

func TestBlaxelProviderInspectAndDelete(t *testing.T) {
	machineID := uuid.New()
	owners := mustSandboxOwnershipLabels(t, testInstallationID(), machineID)
	installationOwner := owners[installationLabel]
	machineOwner := owners[machineLabel]
	name, err := providers.MachineAllocationName(testInstallationID(), machineID)
	if err != nil {
		t.Fatalf("blaxel sandbox name: %v", err)
	}
	for _, test := range []struct {
		name              string
		status            string
		installationOwner string
		machineOwner      string
		exists            bool
		found             bool
		wantErr           bool
	}{
		{"deployed", "DEPLOYED", installationOwner, machineOwner, true, true, false},
		{"failed", "FAILED", installationOwner, machineOwner, true, true, false},
		{"deactivating", "DEACTIVATING", installationOwner, machineOwner, true, true, false},
		{"terminated", "TERMINATED", installationOwner, machineOwner, true, true, false},
		{"missing", "", "", "", false, false, false},
		{"missing ownership labels", "DEPLOYED", "", "", true, false, true},
		{"foreign installation label", "DEPLOYED", "other", machineOwner, true, false, true},
		{"foreign machine label", "DEPLOYED", installationOwner, "other", true, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := newFakeAPI()
			if test.exists {
				labels := map[string]string{
					installationLabel: test.installationOwner,
					machineLabel:      test.machineOwner,
				}
				api.sandboxesByName[name] = sandbox{
					Metadata: resourceMetadata{Name: name, Labels: labels},
					Status:   sandboxDeploymentStatus(test.status),
				}
			}
			provider := newTestProvider(api)
			resourceID, found, err := provider.InspectMachine(
				context.Background(),
				testInstallationID(),
				machineID,
				testMachineProvisioning(t, nil),
				"",
			)
			if (err != nil) != test.wantErr || found != test.found {
				t.Fatalf("inspect resource=%q found=%t err=%v", resourceID, found, err)
			}
			wantResourceID := ""
			if test.found {
				wantResourceID = name
			}
			if resourceID != wantResourceID {
				t.Fatalf("resource id = %q, want %q", resourceID, wantResourceID)
			}
		})
	}

	api := newFakeAPI()
	api.sandboxesByName[name] = sandbox{
		Metadata: resourceMetadata{
			Name: name,
			Labels: map[string]string{
				installationLabel: installationOwner,
				machineLabel:      machineOwner,
			},
		},
	}
	provider := newTestProvider(api)
	if err := provider.DeleteMachine(
		context.Background(),
		testInstallationID(),
		machineID,
		executionstore.MachineProvisioningConfig{},
		"",
	); err == nil {
		t.Fatal("expected missing provider resource id error")
	}
	if err := provider.DeleteMachine(
		context.Background(),
		testInstallationID(),
		machineID,
		executionstore.MachineProvisioningConfig{},
		name,
	); err != nil {
		t.Fatalf("delete machine: %v", err)
	}
	if len(api.deletedNames) != 1 || api.deletedNames[0] != name {
		t.Fatalf("deleted names = %v", api.deletedNames)
	}
	foreignName := "foreign"
	api.sandboxesByName[foreignName] = sandbox{
		Metadata: resourceMetadata{
			Name: foreignName,
			Labels: map[string]string{
				installationLabel: installationOwner,
				machineLabel:      machineOwner,
			},
		},
	}
	if err := provider.DeleteMachine(
		context.Background(),
		testInstallationID(),
		machineID,
		executionstore.MachineProvisioningConfig{},
		foreignName,
	); err == nil || !strings.Contains(err.Error(), "ownership labels") {
		t.Fatalf("foreign machine error = %v, want ownership error", err)
	}
	if len(api.deletedNames) != 1 {
		t.Fatalf("deleted foreign sandbox: %v", api.deletedNames)
	}
	api.sandboxesByName[name] = sandbox{Metadata: resourceMetadata{
		Name: name,
		Labels: map[string]string{
			installationLabel: installationOwner,
			machineLabel:      machineOwner,
		},
	}}
	if err := provider.DeleteMachine(
		context.Background(),
		testInstallationID(),
		machineID,
		executionstore.MachineProvisioningConfig{},
		"stale",
	); err != nil {
		t.Fatalf("delete machine by allocation name: %v", err)
	}
	if len(api.deletedNames) != 2 || api.deletedNames[1] != name {
		t.Fatalf("deleted names = %v", api.deletedNames)
	}
	if err := provider.DeleteMachine(
		context.Background(),
		testInstallationID(),
		machineID,
		executionstore.MachineProvisioningConfig{},
		"already-absent",
	); err != nil {
		t.Fatalf("delete already absent machine: %v", err)
	}
	if len(api.deletedNames) != 2 {
		t.Fatalf("already absent machine caused a delete request: %v", api.deletedNames)
	}
}

func newTestProvider(api apiClient) *provider {
	return &provider{
		api:          api,
		workspace:    "omnara",
		apiToken:     "api-token",
		omnaraAPIURL: "https://api.omnara.test/v1",
	}
}

type fakeAPI struct {
	sandboxesByName  map[string]sandbox
	processesByName  map[string]sandboxProcess
	createRequests   []createSandboxRequest
	processRequests  []processRequest
	wakeTarget       sandbox
	nextStatuses     []sandboxDeploymentStatus
	deletedNames     []string
	createErr        error
	startProcessErr  error
	wakeErr          error
	processStatus    sandboxProcessStatus
	processKeepAlive *bool
}

func newFakeAPI() *fakeAPI {
	return &fakeAPI{
		sandboxesByName: map[string]sandbox{},
		processesByName: map[string]sandboxProcess{},
		processStatus:   processStatusRunning,
	}
}

func (f *fakeAPI) CreateSandbox(
	_ context.Context,
	request createSandboxRequest,
) (sandbox, error) {
	f.createRequests = append(f.createRequests, request)
	if f.createErr != nil {
		return sandbox{}, f.createErr
	}
	if existing, exists := f.sandboxesByName[request.Metadata.Name]; exists {
		if slices.Contains(
			[]sandboxDeploymentStatus{
				sandboxDeploymentFailed,
				sandboxDeploymentTerminated,
				sandboxDeploymentDeactivating,
			},
			normalizeSandboxDeploymentStatus(existing.Status),
		) {
			return sandbox{}, apiError{StatusCode: http.StatusConflict}
		}
		return existing, nil
	}
	created := sandbox{
		Metadata: resourceMetadata{
			Name: request.Metadata.Name, Labels: request.Metadata.Labels,
			URL: "https://sbx-" + request.Metadata.Name + ".test.bl.run",
		},
		Status: "DEPLOYED",
	}
	f.sandboxesByName[request.Metadata.Name] = created
	return created, nil
}

func (f *fakeAPI) GetSandbox(
	_ context.Context,
	name string,
) (sandbox, bool, error) {
	target, found := f.sandboxesByName[name]
	if found && len(f.nextStatuses) > 0 {
		target.Status, f.nextStatuses = f.nextStatuses[0], f.nextStatuses[1:]
		f.sandboxesByName[name] = target
	}
	return target, found, nil
}

func (f *fakeAPI) DeleteSandbox(_ context.Context, name string) error {
	f.deletedNames = append(f.deletedNames, name)
	delete(f.sandboxesByName, name)
	return nil
}

func (f *fakeAPI) StartSandboxProcess(
	_ context.Context,
	target sandbox,
	request processRequest,
) (sandboxProcess, error) {
	f.processRequests = append(f.processRequests, request)
	if f.startProcessErr != nil {
		return sandboxProcess{}, f.startProcessErr
	}
	key := target.Metadata.Name + "/" + request.Name
	keepAlive := request.KeepAlive
	if f.processKeepAlive != nil {
		keepAlive = *f.processKeepAlive
	}
	process := sandboxProcess{
		PID:       "4242",
		Status:    f.processStatus,
		KeepAlive: keepAlive,
	}
	f.processesByName[key] = process
	if request.Name == daemonProcessName && !request.KeepAlive &&
		normalizeSandboxProcessStatus(process.Status) == processStatusRunning {
		processName := daemonprotocol.BlaxelAwakeProcessName(4242)
		f.processesByName[target.Metadata.Name+"/"+processName] = sandboxProcess{
			PID: "4243", Status: processStatusRunning, KeepAlive: true,
		}
	}
	return process, nil
}

func (f *fakeAPI) GetSandboxProcess(
	_ context.Context,
	target sandbox,
	name string,
) (sandboxProcess, bool, error) {
	process, found := f.processesByName[target.Metadata.Name+"/"+name]
	return process, found, nil
}

func (f *fakeAPI) WakeSandbox(_ context.Context, target sandbox) error {
	f.wakeTarget = target
	return f.wakeErr
}

func TestProviderCheckConnectionListsOneSandbox(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/sandboxes" || r.URL.Query().Get("limit") != "1" {
			t.Errorf("request = %s %s", r.Method, r.URL)
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	err := (&provider{api: newTestRESTClient(server.URL)}).CheckConnection(
		context.Background(),
		executionstore.MachineProvisioningConfig{},
	)
	if !isStatus(err, http.StatusUnauthorized) {
		t.Fatalf("check connection error = %v, want HTTP 401", err)
	}
}
