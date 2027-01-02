package kubernetes

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestKubernetesProviderConfigRequiresHTTPSAPIServer(t *testing.T) {
	config, err := parseProviderConfig(json.RawMessage(`{"api_base_url":"https://10.0.5.21:6443/"}`))
	require.NoError(t, err)
	require.Equal(t, providerConfig{APIBaseURL: "https://10.0.5.21:6443", Namespace: "omnara-machines"}, config)
	config, err = parseProviderConfig(json.RawMessage(
		`{"api_base_url":"https://10.0.5.21:6443","namespace":"team-a","runtime_class_name":"gvisor"}`,
	))
	require.NoError(t, err)
	require.Equal(t, "team-a", config.Namespace)
	require.Equal(t, "gvisor", config.RuntimeClassName)

	for _, raw := range []string{
		`{}`,
		`{"api_base_url":"http://10.0.5.21:6443"}`,
		`{"api_base_url":"https://10.0.5.21:6443/api"}`,
		`{"api_base_url":"https://10.0.5.21:6443","namespace":"../kube-system"}`,
		`{"api_base_url":"https://10.0.5.21:6443","runtime_class_name":"g visor"}`,
		`{"api_base_url":"https://10.0.5.21:6443","kubeconfig":"x"}`,
	} {
		_, err := parseProviderConfig(json.RawMessage(raw))
		require.Error(t, err, raw)
	}
}

func TestKubernetesCredentialNeedsCAAndToken(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	_, token, err := parseProviderCredential(credentialJSON(t, serverCA(server), " token\n"))
	require.NoError(t, err)
	require.Equal(t, "token", token)

	for name, raw := range map[string]string{
		"empty":         "",
		"not json":      "apiVersion: v1",
		"unknown field": `{"ca":"x","token":"x","extra":"x"}`,
		"bad ca":        credentialJSON(t, "not pem", "token"),
		"no token":      credentialJSON(t, serverCA(server), " "),
	} {
		_, _, err := parseProviderCredential(raw)
		require.Error(t, err, name)
	}
}

func TestKubernetesMachinesOnlyUsePoolImageUnlessAllowlisted(t *testing.T) {
	policy := func(providerConfig string) executionstore.MachinePoolProviderPolicy {
		cpu, memory := 2, 4096
		return executionstore.MachinePoolProviderPolicy{
			DefaultProvisioning: testMachineProvisioning(t, testImage, cpu, memory),
			ResourceLimits: executionstore.MachineResourceLimits{
				MaxTotalCPU: &cpu, MaxTotalMemoryMB: &memory, MaxMachineCPU: &cpu, MaxMachineMemoryMB: &memory,
			},
			ProviderConfig: json.RawMessage(providerConfig),
		}
	}
	override := testMachineProvisioning(t, "debian:trixie", 2, 4096)

	require.NoError(t, Definition{}.ValidateMachineProvisioning(policy(`{"api_base_url":"https://k8s:6443"}`),
		testMachineProvisioning(t, testImage, 2, 4096)))
	require.Error(t, Definition{}.ValidateMachineProvisioning(policy(`{"api_base_url":"https://k8s:6443"}`), override))
	require.NoError(t, Definition{}.ValidateMachineProvisioning(
		policy(`{"api_base_url":"https://k8s:6443","allowed_images":["`+testImage+`","debian:trixie"]}`),
		override,
	))
}

func TestKubernetesProviderOptionsValidate(t *testing.T) {
	parse := func(raw string) (providerOptions, error) {
		var options map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(raw), &options))
		return parseProviderOptions(options)
	}
	options, err := parse(`{"image":"debian:trixie","disk_size_gb":50}`)
	require.NoError(t, err)
	require.Equal(t, providerOptions{Image: "debian:trixie", DiskSizeGB: 50}, options)

	for raw, want := range map[string]string{
		`{"image":"debian:trixie","disk_size_gb":-1}`: "disk_size_gb must be positive",
		`{"image":"debian:trixie","shape":"large"}`:   `unknown field "shape"`,
	} {
		_, err := parse(raw)
		require.ErrorContains(t, err, want, raw)
	}
}
