package unikraft

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/stretchr/testify/require"
)

func sleepEnabledOverride(sleepAfterMS int) map[string]any {
	return map[string]any{"provider_options": map[string]any{"sleep_after_ms": sleepAfterMS}}
}

func instanceWithFQDN(uuid, name, fqdn string) instance {
	return instance{
		UUID:         uuid,
		Name:         name,
		ServiceGroup: &serviceGroup{Domains: []domain{{FQDN: fqdn}}},
	}
}

func TestProvisionWithSleepEnabled(t *testing.T) {
	machineID := uuid.MustParse("00000000-0000-0000-0000-000000000011")
	name := mustInstanceName(t, machineID)
	api := &fakeAPI{
		instancesByName: map[string]instance{},
		instancesByUUID: map[string]instance{
			"uuid-" + name: instanceWithFQDN("uuid-"+name, name, "sleepy-machine.fra0.unikraft.app."),
		},
	}
	provider := newTestProvider(api)

	result, err := provider.ProvisionMachine(context.Background(), testInstallationID(), machineID,
		testMachineProvisioning(t, sleepEnabledOverride(45_000)), "machine-token", nil, true)
	require.NoError(t, err, "provision sleep-enabled machine")
	require.Equal(t, "https://sleepy-machine.fra0.unikraft.app/", result.SandboxURL, "sandbox url")
	require.Equal(t, 1, len(api.createRequests), "create requests")
	create := api.createRequests[0]
	require.NotNil(t, create.ScaleToZero, "scale_to_zero")
	require.Equal(t, "on", create.ScaleToZero.Policy, "scale_to_zero")
	require.True(t, create.ScaleToZero.Stateful, "scale_to_zero")
	require.Equal(t, scaleToZeroCooldownMS, create.ScaleToZero.CooldownTimeMS, "scale_to_zero")
	require.NotNil(t, create.ServiceGroup, "service_group")
	require.Len(t, create.ServiceGroup.Services, 1, "service_group")
	service := create.ServiceGroup.Services[0]
	if service.Port != 443 || service.DestinationPort != daemonprotocol.WakeListenerPort ||
		len(service.Handlers) != 2 || service.Handlers[0] != "http" ||
		service.Handlers[1] != "tls" {
		t.Fatalf("wake service = %+v", service)
	}
	if create.Env[daemonprotocol.SleepAfterEnvVar] != "45000" ||
		create.Env[daemonprotocol.WakeListenAddrEnvVar] != ":"+
			strconv.Itoa(daemonprotocol.WakeListenerPort) ||
		create.Env[daemonprotocol.SleepPlatformEnvVar] != daemonprotocol.SleepPlatformUnikraft {
		t.Fatalf("sleep env = %+v", create.Env)
	}
	if len(create.Args) != 3 || create.Args[0] != "/bin/sh" || create.Args[1] != "-c" {
		t.Fatalf("create args = %#v, want shell command", create.Args)
	}
	command := create.Args[2]
	require.False(t, strings.ContainsAny(command, " \t\r\n"),
		"sleep-enabled launch command contains literal whitespace: %q", command)
	require.True(t, strings.HasPrefix(command, unikraftScaleToZeroBootGuardScript()),
		"launch command missing leading scale-to-zero guard: %s", command)
	output, err := exec.Command("/bin/sh", "-n", "-c", command).CombinedOutput()
	require.NoError(t, err, "invalid sleep-enabled launch command %s", output)
}

func TestProvisionWithSleepDisabledOmitsSleepSurface(t *testing.T) {
	machineID := uuid.MustParse("00000000-0000-0000-0000-000000000014")
	api := &fakeAPI{instancesByName: map[string]instance{}}
	provider := newTestProvider(api)

	result, err := provider.ProvisionMachine(context.Background(), testInstallationID(), machineID,
		testMachineProvisioning(t, nil), "machine-token", nil, true)
	require.NoError(t, err, "provision sleep-disabled machine")
	require.Equal(t, "", result.SandboxURL, "sandbox url")
	create := api.createRequests[0]
	require.Nil(t, create.ScaleToZero, "sleep surface")
	require.Nil(t, create.ServiceGroup, "sleep surface")
	require.NotContains(t, create.Args[2], daemonprotocol.UnikraftScaleToZeroControlFilePath,
		"sleep-disabled launch command contains scale-to-zero guard")
	for _, key := range []string{
		daemonprotocol.SleepAfterEnvVar,
		daemonprotocol.WakeListenAddrEnvVar,
		daemonprotocol.SleepPlatformEnvVar,
	} {
		_, ok := create.Env[key]
		require.False(t, ok, "env %s must be omitted: %+v", key, create.Env)
	}
}

func TestProvisionSleepRecoversSandboxURLForExistingInstance(t *testing.T) {
	machineID := uuid.MustParse("00000000-0000-0000-0000-000000000017")
	name := mustInstanceName(t, machineID)
	api := &fakeAPI{
		instancesByName: map[string]instance{name: {UUID: "uuid-existing", Name: name}},
		instancesByUUID: map[string]instance{
			"uuid-existing": instanceWithFQDN("uuid-existing", name, "recovered.fra0.unikraft.app"),
		},
	}
	provider := newTestProvider(api)

	result, err := provider.ProvisionMachine(context.Background(), testInstallationID(), machineID,
		testMachineProvisioning(t, sleepEnabledOverride(30_000)), "machine-token", nil, true)
	require.NoError(t, err, "provision existing sleep-enabled machine")
	require.Equal(t, 0, len(api.createRequests), "create requests")
	require.Equal(t, "uuid-existing", result.ProviderResourceID, "result = %+v", result)
	require.Equal(t, "https://recovered.fra0.unikraft.app/", result.SandboxURL, "result = %+v", result)
}

func TestProvisionSleepFailsWithoutFQDN(t *testing.T) {
	machineID := uuid.MustParse("00000000-0000-0000-0000-00000000001a")
	name := mustInstanceName(t, machineID)
	api := &fakeAPI{
		instancesByName: map[string]instance{},
		instancesByUUID: map[string]instance{"uuid-" + name: {UUID: "uuid-" + name, Name: name}},
	}
	provider := newTestProvider(api)

	result, err := provider.ProvisionMachine(context.Background(), testInstallationID(), machineID,
		testMachineProvisioning(t, sleepEnabledOverride(30_000)), "machine-token", nil, true)
	require.Error(t, err, "missing fqdn error")
	require.Contains(t, err.Error(), "fqdn", "missing fqdn error")
	require.Equal(t, "uuid-"+name, result.ProviderResourceID, "provider resource id")
}

func TestSleepAfterBounds(t *testing.T) {
	if _, err := parseProviderOptions(
		testMachineProvisioning(t, sleepEnabledOverride(5_000)).ProviderOptions,
	); err == nil || !strings.Contains(err.Error(), "sleep_after_ms") {
		t.Fatalf("sleep floor error = %v", err)
	}
	_, err := parseProviderOptions(testMachineProvisioning(t, sleepEnabledOverride(30_000)).ProviderOptions)
	require.NoError(t, err, "minimum sleep_after_ms rejected")
	_, err = parseProviderOptions(
		testMachineProvisioning(t, sleepEnabledOverride(int(daemonprotocol.MaximumSleepAfterMS))).ProviderOptions,
	)
	require.NoError(t, err, "maximum sleep_after_ms rejected")
	if _, err := parseProviderOptions(
		testMachineProvisioning(t, sleepEnabledOverride(int(daemonprotocol.MaximumSleepAfterMS+1))).ProviderOptions,
	); err == nil || !strings.Contains(err.Error(), "sleep_after_ms must be at most") {
		t.Fatalf("sleep ceiling error = %v", err)
	}
}

func TestProvisionSleepRecoversSandboxURLAfterCreateError(t *testing.T) {
	machineID := uuid.MustParse("00000000-0000-0000-0000-00000000001d")
	name := mustInstanceName(t, machineID)
	api := &fakeAPI{
		instancesByName: map[string]instance{},
		instancesByUUID: map[string]instance{
			"uuid-" + name: instanceWithFQDN("uuid-"+name, name, "raced.fra0.unikraft.app."),
		},
		createErr:                   errors.New("simulated create conflict"),
		createErrStillCreatesRecord: true,
	}
	provider := newTestProvider(api)

	result, err := provider.ProvisionMachine(context.Background(), testInstallationID(), machineID,
		testMachineProvisioning(t, sleepEnabledOverride(30_000)), "machine-token", nil, true)
	require.NoError(t, err, "provision after create error")
	require.Equal(t, "uuid-"+name, result.ProviderResourceID, "result = %+v", result)
	require.Equal(t, "https://raced.fra0.unikraft.app/", result.SandboxURL, "result = %+v", result)
}

func TestWakeMachineRejectsRedirectWithoutFollowingIt(t *testing.T) {
	methods := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods <- r.Method
		http.Redirect(w, r, "/redirected", http.StatusFound)
	}))
	defer server.Close()

	err := (&provider{wakeTransport: server.Client().Transport}).WakeMachine(context.Background(),
		providers.WakeMachineInput{SandboxURL: server.URL})
	require.Error(t, err, "wake machine error")
	require.Contains(t, err.Error(), "unexpected HTTP status 302", "wake machine error")
	require.Equal(t, http.MethodGet, <-methods, "method")
	require.Equal(t, 0, len(methods), "follow-up requests")
}

func TestWakeMachineAcceptsNoContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	require.NoError(t, (&provider{wakeTransport: server.Client().Transport}).WakeMachine(context.Background(),
		providers.WakeMachineInput{SandboxURL: server.URL}), "wake machine")
}

func TestWakeMachineRejectsLoopback(t *testing.T) {
	err := (&provider{}).WakeMachine(context.Background(), providers.WakeMachineInput{SandboxURL: "http://127.0.0.1"})
	require.ErrorIs(t, err, ssrf.ErrBlockedAddress, "wake machine error = %v, want ErrBlockedAddress", err)
}

func TestWakeMachineRequiresSandboxURL(t *testing.T) {
	err := (&provider{}).WakeMachine(context.Background(), providers.WakeMachineInput{})
	require.Error(t, err, "missing sandbox url must fail")
}
