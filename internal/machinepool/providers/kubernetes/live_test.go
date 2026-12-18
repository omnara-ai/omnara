package kubernetes

import (
	"context"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/omnara-ai/omnara/internal/testutil/providercontract"
	"github.com/stretchr/testify/require"
)

func TestKubernetesProviderLiveSmoke(t *testing.T) {
	apiBaseURL := strings.TrimSpace(os.Getenv("OMNARA_KUBERNETES_TEST_API_URL"))
	credential := strings.TrimSpace(os.Getenv("OMNARA_KUBERNETES_TEST_CREDENTIAL"))
	namespace := strings.TrimSpace(os.Getenv("OMNARA_KUBERNETES_TEST_NAMESPACE"))
	if apiBaseURL == "" || credential == "" || namespace == "" {
		t.Skip("OMNARA_KUBERNETES_TEST_API_URL, OMNARA_KUBERNETES_TEST_CREDENTIAL, " +
			"and OMNARA_KUBERNETES_TEST_NAMESPACE are required")
	}
	image := strings.TrimSpace(os.Getenv("OMNARA_KUBERNETES_TEST_IMAGE"))
	if image == "" {
		image = testImage
	}
	config, err := json.Marshal(providerConfig{APIBaseURL: apiBaseURL, Namespace: namespace})
	require.NoError(t, err)
	machineProvider, err := newProvider(config, providers.RuntimeConfig{
		OmnaraAPIURL:      "https://api.omnara.test/v1",
		ProviderAuthToken: credential,
		EndpointAllowlist: liveAllowlist(t, apiBaseURL),
	})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	provisioning := testMachineProvisioning(t, image, 1, 1024)
	provisioning.ProviderOptions["startup_script"] = json.RawMessage(`"sleep 300"`)
	require.NoError(t, machineProvider.CheckConnection(ctx, provisioning))
	installationID, machineID := uuid.New(), uuid.New()
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		id, found, err := machineProvider.InspectMachine(cleanupCtx, installationID, machineID, provisioning, "")
		if err != nil {
			t.Errorf("find live kubernetes machine for cleanup: %v", err)
			return
		}
		if !found {
			return
		}
		if err := machineProvider.DeleteMachine(cleanupCtx, installationID, machineID, provisioning, id); err != nil {
			t.Errorf("delete live kubernetes machine: %v", err)
		}
	})
	provision := func(token string, firstAttempt bool) string {
		provisionCtx, provisionCancel := context.WithTimeout(ctx, provisioningTimeout)
		defer provisionCancel()
		result, err := machineProvider.ProvisionMachine(
			provisionCtx, installationID, machineID, provisioning, token, nil, firstAttempt,
		)
		require.NoError(t, err, "first attempt %t", firstAttempt)
		return result.ProviderResourceID
	}
	created := provision("live-smoke-token-a", true)
	require.NotEmpty(t, created)
	require.Equal(t, created, provision("live-smoke-token-b", false))
	secret, secretFound, err := machineProvider.api.InspectSecret(ctx, created+secretNameSuffix)
	require.NoError(t, err)
	require.True(t, secretFound)
	require.Equal(t, "live-smoke-token-a", decodeSecretValue(t, secret.Data["OMNARA_MACHINE_TOKEN"]))
	inspected, found, err := machineProvider.InspectMachine(ctx, installationID, machineID, provisioning, "")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, created, inspected)

	runtimeTarget := providers.RuntimeTarget{
		InstallationID:      installationID,
		MachineID:           machineID,
		ProviderResourceID:  created,
		MachineProvisioning: provisioning,
	}
	providercontract.WaitForPresentRuntimeObservation(t, ctx, runtimeTarget, func() (providers.RuntimeObservation, error) {
		return machineProvider.ObserveRuntimeState(ctx, runtimeTarget)
	})
	observations, err := machineProvider.ObserveRuntimeStates(ctx, []providers.RuntimeTarget{runtimeTarget})
	require.NoError(t, err)
	require.Len(t, observations, 1)
	providercontract.AssertRuntimeObservation(t, runtimeTarget, observations[0], providers.RuntimeStateRunning)
	missingTarget := runtimeTarget
	missingTarget.MachineID = uuid.New()
	missingTarget.ProviderResourceID, _, err = machineIdentity(installationID, missingTarget.MachineID)
	require.NoError(t, err)
	missing, err := machineProvider.ObserveRuntimeState(ctx, missingTarget)
	require.NoError(t, err)
	providercontract.AssertRuntimeObservation(t, missingTarget, missing, providers.RuntimeStateTerminated)

	require.Error(t, machineProvider.DeleteMachine(ctx, uuid.New(), machineID, provisioning, created))
	require.NoError(t, machineProvider.DeleteMachine(ctx, installationID, machineID, provisioning, created))
	observation, err := machineProvider.ObserveRuntimeState(ctx, runtimeTarget)
	require.NoError(t, err)
	require.Equal(t, providers.RuntimeStateTerminated, observation.State)
	_, found, err = machineProvider.InspectMachine(ctx, installationID, machineID, provisioning, "")
	require.NoError(t, err)
	require.False(t, found)
	require.NoError(t, machineProvider.DeleteMachine(ctx, installationID, machineID, provisioning, created))
}

func liveAllowlist(t *testing.T, apiBaseURL string) *ssrf.Allowlist {
	t.Helper()
	parsed, err := url.Parse(apiBaseURL)
	require.NoError(t, err)
	port := parsed.Port()
	if port == "" {
		port = "443"
	}
	addresses, err := net.DefaultResolver.LookupHost(t.Context(), parsed.Hostname())
	require.NoError(t, err)
	entries := make([]string, 0, len(addresses))
	for _, address := range addresses {
		entries = append(entries, net.JoinHostPort(address, port))
	}
	allowlist, err := ssrf.ParseAllowlist(entries)
	require.NoError(t, err)
	return allowlist
}
