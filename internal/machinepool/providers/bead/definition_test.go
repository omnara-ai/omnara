package bead

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestBeadProviderConfig(t *testing.T) {
	_, err := newProvider(nil, providers.RuntimeConfig{})
	require.ErrorContains(t, err, "auth token")
	for _, apiURL := range []string{"", "https://api.example.com/"} {
		p, err := newProvider(
			rawJSON(t, map[string]any{"api_url": apiURL}), providers.RuntimeConfig{ProviderAuthToken: "key"},
		)
		require.NoError(t, err)
		client, ok := p.api.(*restClient)
		require.True(t, ok)
		if apiURL == "" {
			require.Equal(t, defaultAPIBaseURL, client.apiBaseURL)
		} else {
			require.Equal(t, "https://api.example.com", client.apiBaseURL)
		}
	}
	for _, apiURL := range []string{
		"http://api.example.com", "https://", "https://key@api.example.com",
		"https://api.example.com/path", "https://api.example.com?key=x", "https://api.example.com#x",
		"https://api.e2b.app", "https://api.e2b.app./",
		"////", "https://api..example.com", "https://api_example.com", "https://-api.example.com",
		"https://[api.example.com]", "https://api.example.com:", "https://api.example.com:65536",
	} {
		_, err := parseProviderConfig(rawJSON(t, map[string]any{"api_url": apiURL}))
		require.Error(t, err, apiURL)
	}
	for _, apiURL := range []string{"https://api.example.com:8443", "https://192.0.2.1", "https://[2001:db8::1]:8443"} {
		_, err := parseProviderConfig(rawJSON(t, map[string]any{"api_url": apiURL}))
		require.NoError(t, err, apiURL)
	}
	_, err = parseProviderConfig(json.RawMessage(`{"unknown":true}`))
	require.Error(t, err)
}

func TestBeadDefinitionSizeOptions(t *testing.T) {
	definition := Definition{}
	policy := testPolicy(t, map[string]any{}, "small")
	require.NoError(t, definition.ValidatePool(policy))
	machine := executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "medium")}
	intent, err := definition.BuildMachineProvisioningIntent(policy, machine)
	require.NoError(t, err)
	require.Nil(t, intent.CPU)
	require.Nil(t, intent.MemoryMB)
	zero := 0
	paused := policy
	paused.ResourceLimits.MaxTotalCPU = &zero
	paused.ResourceLimits.MaxTotalMemoryMB = &zero
	require.NoError(t, definition.ValidatePool(paused))
	for _, options := range []map[string]json.RawMessage{
		testOptions(t, ""), testOptions(t, "other"), {"template": json.RawMessage(`"base"`)},
		{"startup_script": json.RawMessage(`123`)},
	} {
		_, err := parseProviderOptions(options)
		require.Error(t, err)
	}
	_, err = parseProviderConfig(json.RawMessage(`{"allowed_templates":["base"]}`))
	require.Error(t, err)
}

func TestBeadDefinitionRejectsSizesOutsidePoolLimits(t *testing.T) {
	definition := Definition{}
	policy := testPolicy(t, nil, "small")
	for _, test := range []struct {
		name  string
		size  string
		limit func(*executionstore.MachineResourceLimits) **int
		value int
	}{
		{"max_machine_cpu", "medium", func(l *executionstore.MachineResourceLimits) **int { return &l.MaxMachineCPU }, 2},
		{"max_machine_memory_mb", "medium", func(l *executionstore.MachineResourceLimits) **int { return &l.MaxMachineMemoryMB }, 4096},
		{"min_machine_cpu", "xs", func(l *executionstore.MachineResourceLimits) **int { return &l.MinMachineCPU }, 2},
		{"min_machine_memory_mb", "xs", func(l *executionstore.MachineResourceLimits) **int { return &l.MinMachineMemoryMB }, 4096},
		{"max_total_cpu", "medium", func(l *executionstore.MachineResourceLimits) **int { return &l.MaxTotalCPU }, 3},
		{"max_total_memory_mb", "medium", func(l *executionstore.MachineResourceLimits) **int { return &l.MaxTotalMemoryMB }, 8191},
	} {
		t.Run(test.name, func(t *testing.T) {
			withLimit := policy
			*test.limit(&withLimit.ResourceLimits) = &test.value
			machine := executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, test.size)}
			_, err := definition.BuildMachineProvisioningIntent(withLimit, machine)
			require.ErrorContains(t, err, test.name)
			withLimit.DefaultProvisioning = machine
			require.ErrorContains(t, definition.ValidatePool(withLimit), test.name)
		})
	}
}

func TestBeadPrepareProvisioningUsesDocumentedSizesOffline(t *testing.T) {
	for _, test := range []struct {
		size        string
		cpu, memory int
	}{
		{"", 2, 4096}, {"xs", 1, 2048}, {"small", 2, 4096}, {"medium", 4, 8192},
		{"large", 8, 16384}, {"xlarge", 16, 32768},
	} {
		var options map[string]json.RawMessage
		if test.size != "" {
			options = testOptions(t, test.size)
		}
		facts, err := testProvider(nil).PrepareProvisioning(context.Background(),
			executionstore.MachineProvisioningConfig{ProviderOptions: options})
		require.NoError(t, err)
		require.Equal(t, test.cpu, *facts.CPU)
		require.Equal(t, test.memory, *facts.MemoryMB)
	}
}
