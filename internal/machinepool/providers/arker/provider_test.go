package arker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestArkerProviderProvisionForksByAllocationName(t *testing.T) {
	name := testAllocationName(t)
	fake := &fakeArker{}
	machineProvider := newTestProvider(fake.start(t, name).URL)

	result, err := machineProvider.ProvisionMachine(context.Background(), testInstallationID, testMachineID,
		testProvisioning(testOptions()), "tok-1", nil, true)
	require.NoError(t, err, "provision")
	require.Equal(t, testVMID, result.ProviderResourceID, "resource id")
	require.Equal(t, "", result.SandboxURL, "sandbox url")

	_, body, _, _ := fake.snapshot()
	if body["name"] != name {
		t.Fatalf("fork name = %v, want %q", body["name"], name)
	}
	if body["source_vm_name"] != "ubuntu-base" {
		t.Fatalf("fork source = %v, want ubuntu-base", body["source_vm_name"])
	}
	resources, ok := body["resources"].(map[string]any)
	require.True(t, ok, "fork carried no resources: %v", body)
	if resources["vcpu"] != float64(2) || resources["memory_mib"] != float64(4096) {
		t.Fatalf("fork resources = %v, want vcpu 2 and memory_mib 4096", resources)
	}
}

func TestArkerProviderRetryReusesTheForkedVM(t *testing.T) {
	name := testAllocationName(t)
	fake := &fakeArker{}
	machineProvider := newTestProvider(fake.start(t, name).URL)
	config := testProvisioning(testOptions())

	for _, token := range []string{"attempt-1", "attempt-2"} {
		_, err := machineProvider.ProvisionMachine(context.Background(), testInstallationID, testMachineID, config,
			token, nil, true)
		require.NoError(t, err, "provision under %s", token)
	}
	keys, _, env, _ := fake.snapshot()
	require.Len(t, keys, 1, "attempts sent fork keys")
	require.Equal(t, name, keys[0], "attempts sent fork keys")
	require.Equal(t, daemonprotocol.ProviderInjectedMachineToken, env["OMNARA_MACHINE_TOKEN"], "reused machine env token")
}

func TestArkerProviderLaterAttemptForksWhenTheVMIsMissing(t *testing.T) {
	name := testAllocationName(t)
	fake := &fakeArker{vmMissingUntilFork: true}
	machineProvider := newTestProvider(fake.start(t, name).URL)
	_, err := machineProvider.ProvisionMachine(context.Background(), testInstallationID, testMachineID,
		testProvisioning(testOptions()), "tok-1", nil, false)
	require.NoError(t, err, "provision later attempt")
	if keys, _, _, _ := fake.snapshot(); len(keys) != 1 || keys[0] != name {
		t.Fatalf("later attempt sent fork keys %v, want one fork keyed by %q", keys, name)
	}
}

func TestArkerProviderRejectsAnAPIURLThatCannotBeInjected(t *testing.T) {
	fake := &fakeArker{}
	machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)
	machineProvider.omnaraAPIURL = "http://omnara.example"
	_, err := machineProvider.ProvisionMachine(context.Background(), testInstallationID, testMachineID,
		testProvisioning(testOptions()), "tok-1", nil, true)
	if keys, _, _, _ := fake.snapshot(); !errors.Is(err, providers.ErrPermanent) || len(keys) != 0 {
		t.Fatalf("error = %v forks = %d, want a permanent error before any fork", err, len(keys))
	}
}

func TestArkerProviderStartsTheDaemonInASessionWithTheMachineEnv(t *testing.T) {
	fake := &fakeArker{}
	machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)

	_, err := machineProvider.ProvisionMachine(context.Background(), testInstallationID, testMachineID,
		testProvisioning(testOptions()), "tok-1", map[string]string{"MY_VAR": "value", "MY-VAR": "dropped"}, true)
	require.NoError(t, err, "provision")
	_, forkBody, env, command := fake.snapshot()
	var sessionID string
	fake.record(func() { sessionID = fake.runSessionID })
	if _, dropped := env["MY-VAR"]; dropped ||
		env["OMNARA_MACHINE_TOKEN"] != daemonprotocol.ProviderInjectedMachineToken || env["MY_VAR"] != "value" {
		t.Fatalf("session env = %v", env)
	}
	policies, err := json.Marshal(forkBody["policies"])
	require.NoError(t, err, "encode fork policies")
	const wantPolicies = `{"rules":{"omnara-machine-token":{"action":{"rewrite":{"headers":{"authorization":` +
		`"Bearer ${secret:OMNARA_MACHINE_TOKEN}"}}},"match":{"headers":{"authorization":["Bearer provider-injected"]},` +
		`"hosts":["omnara.example"],"ports":[443]},"priority":1000000,"type":"outbound"}},` +
		`"secrets":{"OMNARA_MACHINE_TOKEN":"tok-1"}}`
	require.Equal(t, wantPolicies, string(policies), "fork policies = %s", policies)
	require.Equal(t, providers.ManagedBootScriptPayload(), env[providers.ManagedBootstrapScriptEnvVar],
		"session env is missing the bootstrap payload")
	require.Equal(t, daemonLauncherCommand, command, "daemon run")
	require.Equal(t, "sess_1", sessionID, "daemon run")
}

func TestArkerProviderAdoptsOnlyALiveDaemon(t *testing.T) {
	for _, test := range []struct {
		name    string
		state   string
		command string
		adopted bool
	}{
		{name: "pending", state: "pending", adopted: true},
		{name: "running", state: "running", adopted: true},
		{name: "completed", state: "completed"},
		{name: "other command", state: "running", command: "sleep infinity"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeArker{existingRunState: test.state, existingRunCommand: test.command}
			machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)

			_, err := machineProvider.ProvisionMachine(context.Background(), testInstallationID, testMachineID,
				testProvisioning(testOptions()), "tok-2", nil, true)
			require.NoError(t, err, "provision")
			want := int64(1)
			if test.adopted {
				want = 0
			}
			require.Equal(t, want, fake.sessions.Load(), "started")
			require.Equal(t, want, fake.runs.Load(), "started")
		})
	}
}

func TestArkerProviderProvisionReportsAVMThatIsNotThisMachine(t *testing.T) {
	fake := &fakeArker{vmName: "omnara-mch-somebodyelse"}
	machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)

	result, err := machineProvider.ProvisionMachine(context.Background(), testInstallationID, testMachineID,
		testProvisioning(testOptions()), "tok-1", nil, true)
	require.ErrorIs(t, err, errNotThisMachine, "adopting a foreign vm must fail, got %v", err)
	require.Equal(t, "", result.ProviderResourceID, "resource id")
	require.Equal(t, int64(0), fake.deletes.Load(), "issued")
}

func TestArkerProviderProvisionReportsTheResourceIDWhenTheDaemonFails(t *testing.T) {
	fake := &fakeArker{sessionError: true}
	machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)

	result, err := machineProvider.ProvisionMachine(context.Background(), testInstallationID, testMachineID,
		testProvisioning(testOptions()), "tok-1", nil, true)
	require.Error(t, err, "expected the daemon start to fail")
	require.Equal(t, testVMID, result.ProviderResourceID, "failed provision dropped the resource id")
}

func TestArkerProviderProvisionFailsWhenTheDaemonRunEnds(t *testing.T) {
	for _, state := range []string{"completed", "failed"} {
		t.Run(state, func(t *testing.T) {
			fake := &fakeArker{runState: state}
			machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)

			_, err := machineProvider.ProvisionMachine(context.Background(), testInstallationID, testMachineID,
				testProvisioning(testOptions()), "tok-1", nil, true)
			require.Error(t, err, "a %s", state)
			require.Contains(t, err.Error(), "instead of running", "a %s", state)
		})
	}
}

func TestArkerProviderInspectFindsTheMachineByResourceID(t *testing.T) {
	fake := &fakeArker{}
	machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)

	id, found, err := machineProvider.InspectMachine(context.Background(), testInstallationID, testMachineID,
		testProvisioning(testOptions()), testVMID)
	if err != nil || !found || id != testVMID {
		t.Fatalf("inspect = (%q, %v, %v), want the provisioned id", id, found, err)
	}
	var lookup string
	fake.record(func() { lookup = fake.lookup })
	if lookup != "/v1/vms/"+testVMID {
		t.Fatalf("looked up %q, want the recorded id", lookup)
	}
}

func TestArkerProviderInspectFindsAMachineWhoseIDWasNeverRecorded(t *testing.T) {
	fake := &fakeArker{}
	machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)

	id, found, err := machineProvider.InspectMachine(context.Background(), testInstallationID, testMachineID,
		testProvisioning(testOptions()), "")
	if err != nil || !found || id != testVMID {
		t.Fatalf("inspect by name = (%q, %v, %v), want the vm id", id, found, err)
	}
	var lookup string
	fake.record(func() { lookup = fake.lookup })
	require.Equal(t, "/v1/vms/"+testAllocationName(t), lookup, "looked up")
	require.Equal(t, int64(0), fake.forks.Load(), "inspect must not create anything")
}

func TestArkerProviderInspectRejectsAVMBelongingToAnotherMachine(t *testing.T) {
	for _, resourceID := range []string{testVMID, ""} {
		fake := &fakeArker{vmName: "omnara-mch-somebodyelse"}
		machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)

		_, found, err := machineProvider.InspectMachine(context.Background(), testInstallationID, testMachineID,
			testProvisioning(testOptions()), resourceID)
		require.False(t, found, "inspect %q", resourceID)
		require.ErrorIs(t, err, errNotThisMachine, "inspect %q", resourceID)
	}
}

func TestArkerProviderDeletesTheRecordedVMUsingOnlyItsRegion(t *testing.T) {
	fake := &fakeArker{}
	machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)

	require.NoError(t, machineProvider.DeleteMachine(
		context.Background(), testInstallationID, testMachineID,
		testProvisioning(map[string]json.RawMessage{
			"region":         json.RawMessage(`"aws-us-west-2"`),
			"retired_option": json.RawMessage(`"value"`),
		}), testVMID,
	), "delete")
	require.Equal(t, int64(1), fake.deletes.Load(), "issued")
}

func TestArkerProviderDeleteRefusesAVMBelongingToAnotherMachine(t *testing.T) {
	fake := &fakeArker{vmName: "omnara-mch-somebodyelse"}
	machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)

	err := machineProvider.DeleteMachine(context.Background(), testInstallationID, testMachineID,
		testProvisioning(testOptions()), testVMID)
	require.ErrorIs(t, err, errNotThisMachine, "deleting a foreign vm must fail, got %v", err)
	require.Equal(t, int64(0), fake.deletes.Load(), "issued")
}

func TestArkerProviderDeleteFindsTheMachineByNameWhenTheRecordedIDIsGone(t *testing.T) {
	name := testAllocationName(t)
	deleted := make(chan string, 2)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/vms/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete:
			deleted <- r.URL.Path
			fmt.Fprint(w, `{"deleted":true}`)
		case r.URL.Path == "/v1/vms/"+name:
			writeVM(w, name, "idle")
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":"not_found","message":"gone"}}`)
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	require.NoError(t, newTestProvider(server.URL).DeleteMachine(context.Background(), testInstallationID,
		testMachineID, testProvisioning(testOptions()), "vmh-stale"), "delete")
	if got := <-deleted; got != "/v1/vms/"+testVMID {
		t.Fatalf("deleted %s, want the vm found by name", got)
	}
}

func TestArkerProviderDeleteIsRetrySafeWhenAlreadyAbsent(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/vms/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":{"code":"not_found","message":"gone"}}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	require.NoError(t, newTestProvider(server.URL).DeleteMachine(context.Background(), testInstallationID,
		testMachineID, testProvisioning(testOptions()), testVMID), "delete on an absent machine must succeed")
}

func TestArkerProviderDeleteRequiresAResourceID(t *testing.T) {
	err := newTestProvider("https://example.invalid").DeleteMachine(context.Background(), testInstallationID,
		testMachineID, testProvisioning(testOptions()), "")
	require.Error(t, err, "delete without a resource id must fail")
}

func TestArkerProviderPrepareProvisioningEchoesTheRequestedSize(t *testing.T) {
	fake := &fakeArker{}
	machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)

	facts, err := machineProvider.PrepareProvisioning(context.Background(), testProvisioning(testOptions()))
	require.NoError(t, err, "prepare")
	if facts.CPU == nil || *facts.CPU != 2 || facts.MemoryMB == nil || *facts.MemoryMB != 4096 {
		t.Fatalf("facts = %+v, want the requested size", facts)
	}
	require.Equal(t, int64(0), fake.forks.Load(), "PrepareProvisioning must not touch external resources")
}

func TestArkerProviderTargetsTheRegionEndpoint(t *testing.T) {
	require.Equal(t, "https://aws-us-west-2.arker.ai/api", (&provider{}).regionBaseURL("aws-us-west-2"),
		"regional base url")
	overridden := &provider{apiBaseURL: "https://arker.example/api"}
	require.Equal(t, "https://arker.example/api", overridden.regionBaseURL("aws-us-west-2"), "overridden base url")
}

func TestArkerProviderCheckConnectionListsOneVM(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/vms" || r.URL.Query().Get("limit") != "1" {
			t.Errorf("request = %s %s", r.Method, r.URL)
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	err := newTestProvider(server.URL).CheckConnection(context.Background(), testProvisioning(testOptions()))
	require.Error(t, err, "check connection error")
	require.Contains(t, err.Error(), "401", "check connection error")
	options := testOptions()
	options["region"] = json.RawMessage(`"bad region"`)
	err = newTestProvider(server.URL).CheckConnection(context.Background(), testProvisioning(options))
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "check connection error = %v, want an invalid request", err)
}
