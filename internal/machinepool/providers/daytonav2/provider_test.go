package daytonav2

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	daytona "go.daytona.com/sdk/v2"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

func TestProvisionCreatesSandboxAndStartsDaemon(t *testing.T) {
	cloud := newFakeCloud(t)
	machineID := uuid.New()
	name := testMachineName(t, machineID)
	result, err := testProvider(t, cloud, `{"outbound_proxy_url":"https://proxy.example.com:3128"}`).ProvisionMachine(
		t.Context(), testInstallationID(), machineID,
		testProvisioning(t, map[string]string{"image": "team-image", "region": "us", "startup_script": "echo ready"}),
		"machine-token", map[string]string{"APP_ENV": "production"}, true)
	require.NoError(t, err)
	require.Equal(t, "sbx_1", result.ProviderResourceID)
	require.Equal(t, map[string]any{
		"name":                   name,
		"image":                  "team-image",
		"region_id":              "us",
		"labels":                 map[string]any{"name": name, machineLabel: name},
		"cpu":                    1.5,
		"cores_max":              1.5,
		"memory_mib":             4096.0,
		"memory_max_mib":         4096.0,
		"create_timeout_seconds": 90.0,
		"wait_seconds":           100.0,
		"lifecycle_policy": map[string]any{
			"timeout_seconds": 86400.0, "on_timeout": "delete", "idle_expiry_seconds": -1.0,
		},
		"network_policy": map[string]any{"outbound_proxy": map[string]any{"url": "https://proxy.example.com:3128"}},
		"secrets":        []any{map[string]any{"name": name, "env": "OMNARA_MACHINE_TOKEN"}},
	}, cloud.createRequest)
	require.Equal(t, map[string]fakeSecret{
		name: {Value: "machine-token", AllowedDomains: []string{"api.omnara.test"}},
	}, cloud.secrets)
	require.Len(t, cloud.sandboxes[0].processes, 1)
	daemon := cloud.sandboxes[0].processes[0]
	require.Equal(t, "omnara-daemon", daemon.Name)
	require.Equal(t, providers.ManagedBootScript(), daemon.ShellCommand)
	require.Equal(t, "production", daemon.Env["APP_ENV"])
	require.Equal(t, "https://api.omnara.test/v1", daemon.Env["OMNARA_API_URL"])
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("echo ready")), daemon.Env["OMNARA_STARTUP_SCRIPT_PAYLOAD"])
	require.NotContains(t, daemon.Env, providers.MachineTokenEnvVar)
	require.NotContains(t, slices.Collect(maps.Values(daemon.Env)), "machine-token")
}

func TestProvisionLeavesUnsetOptionsToDaytona(t *testing.T) {
	cloud := newFakeCloud(t)
	_, err := testProvider(t, cloud, `{}`).ProvisionMachine(t.Context(), testInstallationID(), uuid.New(),
		testProvisioning(t, nil), "machine-token", nil, true)
	require.NoError(t, err)
	for _, field := range []string{"image", "region_id", "network_policy"} {
		require.NotContains(t, cloud.createRequest, field)
	}
}

func TestProvisionWaitsForAQueuedSandbox(t *testing.T) {
	cloud := newFakeCloud(t)
	cloud.queuedReads = 2
	result, err := testProvider(t, cloud, `{}`).ProvisionMachine(t.Context(), testInstallationID(), uuid.New(),
		testProvisioning(t, nil), "machine-token", nil, true)
	require.NoError(t, err)
	require.Equal(t, "sbx_1", result.ProviderResourceID)
	require.Equal(t, 2, cloud.called("wait"))
	require.Equal(t, 1, cloud.called("start-process"))
}

func TestProvisionConvergesOnTheExistingSandbox(t *testing.T) {
	cloud := newFakeCloud(t)
	machineID := uuid.New()
	provisioning := testProvisioning(t, nil)
	for index, config := range []string{
		`{}`, `{}`, `{"outbound_proxy_url":"https://proxy.example.com:3128"}`,
	} {
		result, err := testProvider(t, cloud, config).ProvisionMachine(t.Context(), testInstallationID(), machineID,
			provisioning, "machine-token-"+string(rune('a'+index)), nil, index == 0)
		require.NoError(t, err, "attempt %d", index)
		require.Equal(t, "sbx_1", result.ProviderResourceID, "attempt %d", index)
	}
	require.Len(t, cloud.sandboxes, 1)
	require.Len(t, cloud.sandboxes[0].processes, 1, "the running daemon must stay the only one")
	require.Equal(t, "machine-token-a", cloud.secrets[testMachineName(t, machineID)].Value,
		"the running daemon uses the first token")
}

func TestProvisionDoesNotAdoptAForeignSandbox(t *testing.T) {
	cloud := newFakeCloud(t)
	machineID := uuid.New()
	cloud.add(testMachineName(t, machineID), "running").labels[machineLabel] = "other"
	_, err := testProvider(t, cloud, `{}`).ProvisionMachine(t.Context(), testInstallationID(), machineID,
		testProvisioning(t, nil), "machine-token", nil, true)
	require.ErrorContains(t, err, "conflicted")
	require.Zero(t, cloud.called("delete"))
	require.Zero(t, cloud.called("start-process"))
}

func TestProvisionDeletesASandboxThatFailedToStart(t *testing.T) {
	for _, test := range []struct{ name, status, reason, want string }{
		{"queue timeout", "failed", "queue_timed_out", "daytona had no free capacity for 1m30s"},
		{"boot timeout", "failed", "boot_timed_out", "boot_timed_out"},
		{"deleted by Daytona", "deleted", "", "destroyed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cloud := newFakeCloud(t)
			cloud.status, cloud.reason = test.status, test.reason
			p := testProvider(t, cloud, `{}`)
			machineID := uuid.New()
			provision := func() (providers.ProvisionMachineResult, error) {
				return p.ProvisionMachine(t.Context(), testInstallationID(), machineID, testProvisioning(t, nil),
					"machine-token", nil, true)
			}
			result, err := provision()
			require.ErrorIs(t, err, providers.ErrResourceReplaced)
			require.NotErrorIs(t, err, providers.ErrPermanent)
			require.ErrorContains(t, err, test.want)
			var queueTimeout *daytona.QueueTimeoutError
			require.Equal(t, test.reason == "queue_timed_out", errors.As(err, &queueTimeout))
			require.Empty(t, result.ProviderResourceID)
			require.True(t, cloud.sandboxes[0].released)
			require.Empty(t, cloud.secrets)
			require.Zero(t, cloud.called("start-process"))

			cloud.status, cloud.reason = "running", ""
			result, err = provision()
			require.NoError(t, err, "retry")
			require.Equal(t, "sbx_2", result.ProviderResourceID, "retry")
		})
	}
}

func TestProvisionDeletesAPendingSandboxWhenItsContextEnds(t *testing.T) {
	cloud := newFakeCloud(t)
	cloud.queuedReads = 1000
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	result, err := testProvider(t, cloud, `{}`).ProvisionMachine(ctx, testInstallationID(), uuid.New(),
		testProvisioning(t, nil), "machine-token", nil, true)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, providers.ErrResourceReplaced)
	require.Empty(t, result.ProviderResourceID)
	require.True(t, cloud.sandboxes[0].released, "a queued sandbox could start later")
	require.Empty(t, cloud.secrets)
}

func TestProvisionReportsASandboxThatItCouldNotDelete(t *testing.T) {
	cloud := newFakeCloud(t)
	cloud.status, cloud.reason = "failed", "queue_timed_out"
	cloud.refusals["delete"] = fakeRefusal{status: http.StatusInternalServerError, code: "INTERNAL"}
	result, err := testProvider(t, cloud, `{}`).ProvisionMachine(t.Context(), testInstallationID(), uuid.New(),
		testProvisioning(t, nil), "machine-token", nil, true)
	require.ErrorContains(t, err, "no free capacity")
	require.ErrorContains(t, err, "delete daytona sandbox")
	require.NotErrorIs(t, err, providers.ErrResourceReplaced)
	require.Equal(t, "sbx_1", result.ProviderResourceID)
}

func TestProvisionClassifiesRefusedCreates(t *testing.T) {
	for _, test := range []struct {
		refusal   fakeRefusal
		permanent bool
	}{
		{fakeRefusal{status: http.StatusBadRequest, code: "BAD_REQUEST"}, true},
		{fakeRefusal{status: http.StatusNotFound, code: "IMAGE_NOT_FOUND"}, true},
		{fakeRefusal{status: http.StatusTooManyRequests, code: "LIMIT_EXCEEDED"}, true},
		{fakeRefusal{status: http.StatusInternalServerError, code: "INTERNAL"}, false},
	} {
		t.Run(test.refusal.code, func(t *testing.T) {
			cloud := newFakeCloud(t)
			cloud.refusals["create"] = test.refusal
			result, err := testProvider(t, cloud, `{}`).ProvisionMachine(t.Context(), testInstallationID(), uuid.New(),
				testProvisioning(t, nil), "machine-token", nil, true)
			require.Error(t, err)
			require.Equal(t, test.permanent, errors.Is(err, providers.ErrPermanent), "error = %v", err)
			status, _ := providers.HTTPStatus(err)
			require.Equal(t, test.refusal.status, status)
			require.Empty(t, result.ProviderResourceID)
			require.Equal(t, 1, cloud.called("create"))
			require.Equal(t, test.permanent, len(cloud.secrets) == 0, "only a retry needs the secret")
		})
	}
}

func TestProvisionExplainsAMissingImage(t *testing.T) {
	cloud := newFakeCloud(t)
	cloud.refusals["create"] = fakeRefusal{status: http.StatusNotFound, code: "IMAGE_NOT_FOUND"}
	_, err := testProvider(t, cloud, `{}`).ProvisionMachine(t.Context(), testInstallationID(), uuid.New(),
		testProvisioning(t, map[string]string{"image": "team-snapshot"}), "machine-token", nil, true)
	require.ErrorIs(t, err, providers.ErrPermanent)
	require.ErrorContains(t, err, `daytona image "team-snapshot" was not found; build or pull it on Daytona v2`)
	require.ErrorContains(t, err, "v0 snapshots")
}

func TestProvisionHandlesMachineTokenSecretFailures(t *testing.T) {
	for _, test := range []struct {
		refusal   fakeRefusal
		permanent bool
		want      string
	}{
		{fakeRefusal{status: http.StatusForbidden, code: "FORBIDDEN"}, true, "write:secrets"},
		{fakeRefusal{status: http.StatusTooManyRequests, code: "LIMIT_EXCEEDED"}, true, "machine token secret"},
		{fakeRefusal{status: http.StatusTooManyRequests, code: "RATE_LIMITED"}, false, "machine token secret"},
		{fakeRefusal{status: http.StatusInternalServerError, code: "INTERNAL"}, false, "machine token secret"},
	} {
		t.Run(test.refusal.code, func(t *testing.T) {
			cloud := newFakeCloud(t)
			test.refusal.retryAfter = "7"
			cloud.refusals["set-secret"] = test.refusal
			_, err := testProvider(t, cloud, `{}`).ProvisionMachine(t.Context(), testInstallationID(), uuid.New(),
				testProvisioning(t, nil), "machine-token", nil, true)
			require.ErrorContains(t, err, test.want)
			require.Equal(t, test.permanent, errors.Is(err, providers.ErrPermanent), "error = %v", err)
			retryAfter, _ := providers.RetryAfter(err)
			require.Equal(t, 7*time.Second, retryAfter)
			require.Equal(t, []string{"set-secret"}, cloud.calls)
		})
	}
}

func TestProvisionRejectsInvalidInputBeforeAnyRequest(t *testing.T) {
	cloud := newFakeCloud(t)
	p := testProvider(t, cloud, `{}`)
	_, err := p.ProvisionMachine(t.Context(), testInstallationID(), uuid.New(), testProvisioning(t, nil),
		"machine-token", map[string]string{"OMNARA_RESERVED": "value"}, true)
	require.ErrorContains(t, err, "reserved")
	p.omnaraAPIURL = "http://localhost:8080"
	_, err = p.ProvisionMachine(t.Context(), testInstallationID(), uuid.New(), testProvisioning(t, nil),
		"machine-token", nil, true)
	require.ErrorIs(t, err, providers.ErrPermanent, "an API URL that cannot be injected")
	require.Empty(t, cloud.calls)
}

func TestProvisionReturnsTheSandboxWhenTheDaemonDoesNotStart(t *testing.T) {
	cloud := newFakeCloud(t)
	cloud.refusals["start-process"] = fakeRefusal{status: http.StatusBadGateway, code: "BAD_GATEWAY"}
	result, err := testProvider(t, cloud, `{}`).ProvisionMachine(t.Context(), testInstallationID(), uuid.New(),
		testProvisioning(t, nil), "machine-token", nil, true)
	require.ErrorContains(t, err, "start omnara daemon")
	require.Equal(t, "sbx_1", result.ProviderResourceID)
	require.Zero(t, cloud.called("delete"))
}

func TestInspectMachine(t *testing.T) {
	cloud := newFakeCloud(t)
	p := testProvider(t, cloud, `{}`)
	machineID := uuid.New()
	inspect := func(id string) (string, bool, error) {
		return p.InspectMachine(t.Context(), testInstallationID(), machineID, testProvisioning(t, nil), id)
	}
	_, found, err := inspect("")
	require.NoError(t, err)
	require.False(t, found, "no sandbox")

	sandbox := cloud.add(testMachineName(t, machineID), "running")
	for _, lookup := range []string{"", sandbox.id} {
		id, found, err := inspect(lookup)
		require.NoError(t, err, "lookup %q", lookup)
		require.True(t, found, "lookup %q", lookup)
		require.Equal(t, sandbox.id, id, "lookup %q", lookup)
	}
	_, found, err = inspect("sbx_unknown")
	require.NoError(t, err)
	require.False(t, found, "unknown id")

	sandbox.labels[machineLabel] = "other"
	for _, lookup := range []string{"", sandbox.id} {
		_, _, err = inspect(lookup)
		require.ErrorContains(t, err, "ownership label", "lookup %q", lookup)
	}
	for _, status := range []string{"deleting", "deleted"} {
		sandbox.status = status
		for _, lookup := range []string{"", sandbox.id} {
			_, found, err = inspect(lookup)
			require.NoError(t, err, "%s sandbox, lookup %q", status, lookup)
			require.False(t, found, "%s sandbox, lookup %q", status, lookup)
		}
	}
}

func TestDeleteMachine(t *testing.T) {
	for _, test := range []struct {
		name      string
		prepare   func(*fakeCloud, *fakeSandbox)
		id        string
		wantCalls []string
		wantError string
	}{
		{name: "running", id: "sbx_1", wantCalls: []string{"get", "delete", "delete-secret"}},
		{
			name: "secret still in use", id: "sbx_1",
			prepare:   func(cloud *fakeCloud, _ *fakeSandbox) { cloud.slowDeletion = true },
			wantCalls: []string{"get", "delete", "delete-secret", "delete-secret"},
		},
		{
			name: "stale id", id: "sbx_stale",
			wantCalls: []string{"get", "search", "delete", "delete-secret"},
		},
		{
			name: "already deleted", id: "sbx_1",
			prepare:   func(_ *fakeCloud, sandbox *fakeSandbox) { sandbox.status = "deleted" },
			wantCalls: []string{"get", "search", "delete-secret"},
		},
		{
			name: "key without access to secrets", id: "sbx_1",
			prepare: func(cloud *fakeCloud, _ *fakeSandbox) {
				cloud.refusals["delete-secret"] = fakeRefusal{status: http.StatusForbidden, code: "FORBIDDEN"}
			},
			wantCalls: []string{"get", "delete", "delete-secret"},
		},
		{
			name: "secret failure", id: "sbx_1",
			prepare: func(cloud *fakeCloud, _ *fakeSandbox) {
				cloud.refusals["delete-secret"] = fakeRefusal{status: http.StatusInternalServerError, code: "INTERNAL"}
			},
			wantCalls: []string{"get", "delete", "delete-secret"},
			wantError: "machine token secret",
		},
		{
			name: "foreign sandbox", id: "sbx_1",
			prepare:   func(_ *fakeCloud, sandbox *fakeSandbox) { sandbox.labels[machineLabel] = "other" },
			wantCalls: []string{"get"},
			wantError: "ownership label",
		},
		{name: "missing id", wantError: "provider resource id is required"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cloud := newFakeCloud(t)
			p := testProvider(t, cloud, `{}`)
			machineID := uuid.New()
			name := testMachineName(t, machineID)
			sandbox := cloud.add(name, "running")
			cloud.secrets[name] = fakeSecret{Value: "machine-token"}
			if test.prepare != nil {
				test.prepare(cloud, sandbox)
			}
			err := p.DeleteMachine(t.Context(), testInstallationID(), machineID, testProvisioning(t, nil), test.id)
			if test.wantError == "" {
				require.NoError(t, err)
				require.Equal(t, "deleted", sandbox.status)
			} else {
				require.ErrorContains(t, err, test.wantError)
			}
			require.Equal(t, test.wantCalls, cloud.calls)
		})
	}
}

func TestDeleteMachineReportsASecretThatStaysInUse(t *testing.T) {
	cloud := newFakeCloud(t)
	cloud.refusals["delete-secret"] = fakeRefusal{status: http.StatusConflict, code: "CONFLICT"}
	machineID := uuid.New()
	sandbox := cloud.add(testMachineName(t, machineID), "running")
	p := testProvider(t, cloud, `{}`)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	err := p.DeleteMachine(ctx, testInstallationID(), machineID, testProvisioning(t, nil), sandbox.id)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, daytona.ErrConflict)
	require.True(t, sandbox.released)
}

func TestCheckConnectionListsOneSandbox(t *testing.T) {
	cloud := newFakeCloud(t)
	p := testProvider(t, cloud, `{}`)
	require.NoError(t, p.CheckConnection(t.Context(), executionstore.MachineProvisioningConfig{}))
	require.Equal(t, "1", cloud.searchLimit)

	cloud.refusals["search"] = fakeRefusal{status: http.StatusUnauthorized, code: "UNAUTHORIZED"}
	err := p.CheckConnection(t.Context(), executionstore.MachineProvisioningConfig{})
	require.Error(t, err)
	status, ok := providers.HTTPStatus(err)
	require.True(t, ok)
	require.Equal(t, http.StatusUnauthorized, status)
}

func TestPrepareProvisioningUsesConfiguredResources(t *testing.T) {
	p := &provider{}
	facts, err := p.PrepareProvisioning(t.Context(), testProvisioning(t, nil))
	require.NoError(t, err)
	require.Equal(t, 3, *facts.CPU)
	require.Equal(t, 4096, *facts.MemoryMB)
	_, err = p.PrepareProvisioning(t.Context(), executionstore.MachineProvisioningConfig{
		ProviderOptions: map[string]json.RawMessage{},
	})
	require.ErrorContains(t, err, "cpu")
}
