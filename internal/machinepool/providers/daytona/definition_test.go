package daytona

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestDaytonaPrepareProvisioningResolvesSnapshotResources(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/snapshots/team-snapshot" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(snapshot{
			Name:      "team-snapshot",
			State:     "active",
			CPU:       2,
			Memory:    4,
			RegionIDs: []string{"us"},
		})
	}))
	defer server.Close()

	runtimeProvider := newTestProvider(newRESTClient(server.URL, "test-token", server.Client()))
	facts, err := runtimeProvider.PrepareProvisioning(context.Background(),
		executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "team-snapshot", "us", "echo ready")})
	require.NoError(t, err, "prepare daytona provisioning")
	if facts.CPU == nil || *facts.CPU != 2 || facts.MemoryMB == nil || *facts.MemoryMB != 4096 {
		t.Fatalf("resolved resources = cpu %v memory %v", facts.CPU, facts.MemoryMB)
	}
}

func TestDaytonaPrepareProvisioningRejectsInvalidSnapshot(t *testing.T) {
	tests := []struct {
		name     string
		snapshot snapshot
		want     string
	}{
		{
			name:     "inactive",
			snapshot: snapshot{Name: "team", State: "building", CPU: 1, Memory: 1},
			want:     "is not active",
		},
		{
			name:     "selector is not name",
			snapshot: snapshot{Name: "team-snapshot", State: "active", CPU: 1, Memory: 1},
			want:     "must be configured by name",
		},
		{
			name:     "wrong target",
			snapshot: snapshot{Name: "team", State: "active", CPU: 1, Memory: 1, RegionIDs: []string{"eu"}},
			want:     "not available",
		},
		{
			name:     "fractional cpu",
			snapshot: snapshot{Name: "team", State: "active", CPU: 1.5, Memory: 1},
			want:     "positive whole number",
		},
		{
			name:     "tiny positive cpu",
			snapshot: snapshot{Name: "team", State: "active", CPU: 0.000000001, Memory: 1},
			want:     "positive whole number",
		},
		{
			name:     "gpu",
			snapshot: snapshot{Name: "team", State: "active", CPU: 1, Memory: 1, GPU: 1},
			want:     "GPU snapshots are not supported",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(tt.snapshot)
			}))
			defer server.Close()
			runtimeProvider := newTestProvider(newRESTClient(server.URL, "token", server.Client()))
			_, err := runtimeProvider.PrepareProvisioning(context.Background(),
				executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "team", "us", "")})
			require.Error(t, err, "error")
			require.Contains(t, err.Error(), tt.want, "error")
		})
	}
}

func TestDaytonaPrepareProvisioningClassifiesProviderFailure(t *testing.T) {
	tests := []struct {
		statusCode  int
		unavailable bool
	}{
		{statusCode: http.StatusNotFound},
		{statusCode: http.StatusTooManyRequests, unavailable: true},
		{statusCode: http.StatusServiceUnavailable, unavailable: true},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.statusCode), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.statusCode)
			}))
			defer server.Close()
			runtimeProvider := newTestProvider(newRESTClient(server.URL, "token", server.Client()))
			_, err := runtimeProvider.PrepareProvisioning(context.Background(),
				executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "team", "us", "")})
			require.Error(t, err, "error")
			require.Equal(t, tt.unavailable, errors.Is(err, storeerr.ErrMachineProviderUnavailable), "error")
			require.Contains(t, err.Error(), `get daytona snapshot "team"`, "error")
		})
	}
}

func TestParseDaytonaProviderConfigDefaults(t *testing.T) {
	config, err := parseProviderConfig(nil)
	require.NoError(t, err, "parse empty daytona provider config")
	if config.APIBaseURL != apiBaseURL || config.AllowedSnapshots != nil || config.AllowedTargets != nil {
		t.Fatalf("default daytona provider config = %+v", config)
	}
}

func TestDaytonaOutboundProxyURL(t *testing.T) {
	require.NoError(t, validateOutboundProxyURL("http://proxy.example.com"))
	require.NoError(t, validateOutboundProxyURL("https://proxy.example.com:3128/"))
	require.NoError(t, validateOutboundProxyURL("https://PROXY.example.com.:3128"))
	require.NoError(t, validateOutboundProxyURL("http://proxy:3128"))
	require.NoError(t, validateOutboundProxyURL("http://8.8.8.8:3128"))
	require.NoError(t, validateOutboundProxyURL("http://1.2.3.4.example.com:3128"))
	for _, raw := range []string{
		"http://127.000.0.1:3128", "http://0x7f000001:3128", "http://0x7f.0.0.0x1:3128", "http://168.63.129.16",
		"http://100.64.0.1:3128", "http://[64:ff9b::a00:1]:3128",
		"https://proxy.example.com:0", "https://proxy.example.com:", "https://proxy.example.com?",
		"http://169.254.169.254", "https://proxy..example.com:3128", "https://proxy_x.example.com",
		"https://-proxy.example.com", "http://[fe80::1%25eth0]:3128", "https://" + strings.Repeat("a", 2048) + ".example.com",
		"proxy.example.com", "socks5://proxy.example.com", "https://user:pass@proxy.example.com",
		"https://proxy.example.com/path", "https://proxy.example.com?token=x", "https://proxy.example.com#fragment",
		"https://localhost", "http://10.0.0.1", "https://[::1]", "http://proxy.example.com:65536",
	} {
		config, err := json.Marshal(providerConfig{OutboundProxyURL: raw})
		require.NoError(t, err)
		_, err = parseProviderConfig(config)
		require.ErrorContains(t, err, "outbound_proxy_url", raw)
	}
}

func TestDaytonaBuildIntentLeavesSnapshotResourcesUnresolved(t *testing.T) {
	policy := daytonaPolicyForTest(t, "snap-default",
		json.RawMessage(`{"allowed_snapshots":["snap-default","snap-large"],"allowed_targets":["us"]}`))
	defaultCPU := 2
	defaultMemoryMB := 4096
	configuredCPU := 4
	configuredMemoryMB := 8192
	policy.DefaultProvisioning.CPU = &defaultCPU
	policy.DefaultProvisioning.MemoryMB = &defaultMemoryMB
	intent, err := (Definition{}).BuildMachineProvisioningIntent(policy, executionstore.MachineProvisioningConfig{
		CPU:             &configuredCPU,
		MemoryMB:        &configuredMemoryMB,
		ProviderOptions: testOptions(t, "snap-large", "us", ""),
	})
	require.NoError(t, err, "build snapshot-derived intent")
	require.Nil(t, intent.CPU, "snapshot intent resources")
	require.Nil(t, intent.MemoryMB, "snapshot intent resources")
}

func TestDaytonaValidatePoolRejectsDisallowedSnapshot(t *testing.T) {
	policy := daytonaPolicyForTest(t, "snap-default", json.RawMessage(`{"allowed_targets":["us"]}`))
	err := (Definition{}).ValidateMachineProvisioning(policy,
		executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "snap-large", "us", "")})
	require.Error(t, err, "disallowed snapshot error")
	require.Contains(t, err.Error(), "allowed_snapshots", "disallowed snapshot error")
}

func daytonaPolicyForTest(
	t *testing.T,
	defaultSnapshot string,
	providerConfig json.RawMessage,
) executionstore.MachinePoolProviderPolicy {
	t.Helper()
	maxCPU := 8
	maxMemoryMB := 8192
	return executionstore.MachinePoolProviderPolicy{
		DefaultProvisioning: executionstore.MachineProvisioningConfig{
			ProviderOptions: testOptions(t, defaultSnapshot, "us", ""),
		},
		ResourceLimits: executionstore.MachineResourceLimits{
			MaxTotalCPU:        &maxCPU,
			MaxTotalMemoryMB:   &maxMemoryMB,
			MaxMachineCPU:      &maxCPU,
			MaxMachineMemoryMB: &maxMemoryMB,
		},
		ProviderConfig: providerConfig,
	}
}
