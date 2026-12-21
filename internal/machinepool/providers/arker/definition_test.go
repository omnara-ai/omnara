package arker

import (
	"encoding/json"
	"testing"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/require"
)

func TestArkerValidatePoolAcceptsAWellFormedPool(t *testing.T) {
	err := Definition{}.ValidatePool(testPolicy(
		json.RawMessage(`{"allowed_sources":["ubuntu-base"],"allowed_regions":["aws-us-west-2"]}`),
		testOptions(),
	))
	require.NoError(t, err, "validate pool")
}

func TestArkerValidatePoolRejectsADisallowedSource(t *testing.T) {
	err := Definition{}.ValidatePool(testPolicy(json.RawMessage(`{"allowed_sources":["something-else"]}`),
		testOptions()))
	require.Error(t, err, "disallowed source error")
	require.Contains(t, err.Error(), "allowed_sources", "disallowed source error")
}

func TestArkerValidateMachineProvisioningRejectsADisallowedRegion(t *testing.T) {
	options := testOptions()
	options["region"] = json.RawMessage(`"gcp-us-central1"`)
	err := Definition{}.ValidateMachineProvisioning(testPolicy(json.RawMessage(`{}`), testOptions()),
		testProvisioning(options))
	require.Error(t, err, "disallowed region error")
	require.Contains(t, err.Error(), "allowed_regions", "disallowed region error")
}

func TestArkerRequiresARegionThatIsADNSLabel(t *testing.T) {
	for _, region := range []string{"", "attacker.example.com/", "attacker.example.com#", "UPPER", "has_underscore"} {
		options := testOptions()
		options["region"] = json.RawMessage(`"` + region + `"`)
		_, err := parseProviderOptions(options)
		require.Error(t, err, "region %q was accepted", region)
	}
	options := testOptions()
	delete(options, "region")
	_, err := parseProviderOptions(options)
	require.Error(t, err, "a missing region was accepted")
}

func TestArkerRejectsUnknownProviderOptionsAndConfig(t *testing.T) {
	options := testOptions()
	options["provider"] = json.RawMessage(`"aws"`)
	_, err := parseProviderOptions(options)
	require.Error(t, err, "an unknown provider option must be rejected")
	_, err = parseProviderConfig(json.RawMessage(`{"base_url":"https://arker.example/api"}`))
	require.Error(t, err, "an unknown provider config key must be rejected")
}

func TestArkerProviderConfigRejectsPlainHTTP(t *testing.T) {
	_, err := parseProviderConfig(json.RawMessage(`{"api_base_url":"http://arker.example/api"}`))
	require.Error(t, err, "plain http api_base_url error")
	require.Contains(t, err.Error(), "https", "plain http api_base_url error")
}

func TestArkerBuildIntentKeepsTheRequestedSize(t *testing.T) {
	intent, err := Definition{}.BuildMachineProvisioningIntent(testPolicy(json.RawMessage(`{}`), testOptions()),
		testProvisioning(testOptions()))
	require.NoError(t, err, "build intent")
	if intent.CPU == nil || *intent.CPU != 2 || intent.MemoryMB == nil || *intent.MemoryMB != 4096 {
		t.Fatalf("intent dropped the requested size: %+v", intent)
	}
}

func TestArkerNewProviderRequiresAnAuthToken(t *testing.T) {
	_, err := Definition{}.NewProvider(json.RawMessage(`{}`), providers.RuntimeConfig{
		OmnaraAPIURL: "https://omnara.example",
	})
	require.Error(t, err, "missing auth token error")
	require.Contains(t, err.Error(), "auth token", "missing auth token error")
}
