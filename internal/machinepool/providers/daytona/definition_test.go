package daytona

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/publicid"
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

func TestParseDaytonaProviderConfigOutboundProxy(t *testing.T) {
	secretUUID := uuid.New()
	secretID, err := publicid.Encode(publicid.KindSecret, secretUUID)
	require.NoError(t, err)
	login := `"username":"omnara","password_secret_id":"` + secretID + `"`
	raw := json.RawMessage(`{"outbound_proxy":{"url":" https://proxy.example.com:3128 ",` + login + `}}`)
	config, err := parseProviderConfig(raw)
	require.NoError(t, err)
	require.Equal(t, &outboundProxyConfig{
		URL:              "https://proxy.example.com:3128",
		Username:         "omnara",
		PasswordSecretID: secretID,
		passwordSecret:   secretUUID,
	}, config.OutboundProxy)
	_, err = parseProviderConfig(json.RawMessage(`{"outbound_proxy":{"url":"http://100.64.0.1:3128/"}}`))
	require.NoError(t, err)

	for _, proxy := range []string{
		`{"url":"socks5://proxy.example.com:1080"}`,
		`{"url":"proxy.example.com:3128"}`,
		`{"url":"https://proxy.example.com:"}`,
		`{"url":"https://localhost:3128"}`,
		`{"url":"http://10.0.0.5:3128"}`,
		`{"url":"http://[::1]:3128"}`,
		`{"url":"http://169.254.169.254"}`,
		`{"url":"https://proxy.example.com:0"}`,
		`{"url":"https://proxy.example.com:65536"}`,
		`{"url":"https://proxy.example.com:3128/proxy"}`,
		`{"url":"https://proxy.example.com:3128?token=hunter2"}`,
		`{"url":"https://proxy.example.com:3128#hunter2"}`,
		`{"url":"https://omnara:hunter2@proxy.example.com"}`,
		`{"url":"https://proxy.example.com","username":"omnara"}`,
		`{"url":"https://proxy.example.com","password_secret_id":"` + secretID + `"}`,
		`{"url":"http://proxy.example.com",` + login + `}`,
		`{"url":"https://proxy.example.com","username":"omnara","password_secret_id":"hunter2"}`,
	} {
		_, err := parseProviderConfig(json.RawMessage(`{"outbound_proxy":` + proxy + `}`))
		require.ErrorContains(t, err, "outbound_proxy", proxy)
		require.NotContains(t, err.Error(), "hunter2")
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
