package config

import (
	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/resourcemeta"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadDefaultMachinePoolTemplate(t *testing.T) {
	secretID := uuid.New()
	secretRef, err := publicid.Encode(publicid.KindSecret, secretID)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "default-pool.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
pools:
  - name: hosted-pool
    description: Cluster pool
    provider: unikraft
    provider_auth_env_var: HOSTED_POOL_TOKEN
    runtime_protection_enabled: true
    default_machine_cpu: 1
    default_machine_memory_mb: 1024
    default_machine_secret_env: {TOKEN: `+secretRef+`}
    default_machine_provider_options:
        image: registry.example.com/agent:latest
        metro: sfo
    default_cwd: /workspace
    max_total_machines: 5
    max_total_cpu: 5
    max_total_memory_mb: 5120
    min_machine_cpu: 1
    min_machine_memory_mb: 1024
    max_machine_cpu: 1
    max_machine_memory_mb: 1024
    default_machine_env: {MODE: test}
    metadata: {team: infra}
  - name: hosted-pool-large
    provider: unikraft
    provider_auth_env_var: HOSTED_POOL_LARGE_TOKEN
    default_machine_cpu: 2
    default_machine_memory_mb: 2048
    default_machine_provider_options:
        image: registry.example.com/agent:latest
        metro: iad
    max_total_machines: 2
    max_total_cpu: 4
    max_total_memory_mb: 4096
    max_machine_cpu: 2
    max_machine_memory_mb: 2048
`), 0o644), "write default pool template")
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_DEFAULT_MACHINE_POOL_TEMPLATES", path)
	t.Setenv("HOSTED_POOL_TOKEN", "kraft-token")
	t.Setenv("HOSTED_POOL_LARGE_TOKEN", "kraft-large-token")

	cfg, err := Load()
	require.NoError(t, err, "load config")
	if len(cfg.DefaultMachinePools) != 2 || cfg.DefaultMachinePools[0].Name != "hosted-pool" ||
		cfg.DefaultMachinePools[0].Provider != "unikraft" ||
		cfg.DefaultMachinePools[0].ProviderAuthEnvVar != "HOSTED_POOL_TOKEN" ||
		!cfg.DefaultMachinePools[0].RuntimeProtectionEnabled ||
		cfg.DefaultMachinePools[1].Name != "hosted-pool-large" ||
		cfg.DefaultMachinePools[1].ProviderAuthEnvVar != "HOSTED_POOL_LARGE_TOKEN" ||
		cfg.DefaultMachinePools[1].RuntimeProtectionEnabled {
		t.Fatalf("unexpected default pool templates: %+v", cfg.DefaultMachinePools)
	}
	if cfg.DefaultMachinePools[0].DefaultMachineCPU == nil ||
		*cfg.DefaultMachinePools[0].DefaultMachineCPU != 1 ||
		cfg.DefaultMachinePools[0].DefaultMachineMemoryMB == nil ||
		*cfg.DefaultMachinePools[0].DefaultMachineMemoryMB != 1024 {
		t.Fatalf("default machine resources = %+v", cfg.DefaultMachinePools[0])
	}
	if cfg.DefaultMachinePools[0].MinMachineCPU == nil ||
		*cfg.DefaultMachinePools[0].MinMachineCPU != 1 ||
		cfg.DefaultMachinePools[0].MinMachineMemoryMB == nil ||
		*cfg.DefaultMachinePools[0].MinMachineMemoryMB != 1024 {
		t.Fatalf("minimum machine resources = %+v", cfg.DefaultMachinePools[0])
	}
	require.JSONEq(t, `{"TOKEN":"`+secretID.String()+`"}`, string(cfg.DefaultMachinePools[0].DefaultMachineSecretEnv))
	require.JSONEq(t, `{"MODE":"test"}`, string(cfg.DefaultMachinePools[0].DefaultMachineEnv))
	require.JSONEq(t, `{}`, string(cfg.DefaultMachinePools[1].DefaultMachineEnv))
	require.Equal(t, resourcemeta.Metadata{"team": "infra"}, cfg.DefaultMachinePools[0].Metadata)
	wantProviderOptions := `{"image":"registry.example.com/agent:latest","metro":"sfo"}`
	require.Equal(t, wantProviderOptions, string(cfg.DefaultMachinePools[0].DefaultMachineProviderOptions),
		"default machine provider options")
	if string(cfg.DefaultMachinePools[0].ProviderConfig) != `{}` {
		t.Fatalf("provider config = %s", cfg.DefaultMachinePools[0].ProviderConfig)
	}
}

func TestLoadDefaultMachinePoolExample(t *testing.T) {
	path := filepath.Join("..", "..", "default-machine-pools-example.yaml")
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_DEFAULT_MACHINE_POOL_TEMPLATES", path)
	t.Setenv("OMNARA_UNIKRAFT_DEFAULT_POOL_TOKEN", "kraft-token")

	cfg, err := Load()
	require.NoError(t, err, "load example default pool template")
	require.Equal(t, 1, len(cfg.DefaultMachinePools), "default pool template count")
	require.Equal(t, "default-pool", cfg.DefaultMachinePools[0].Name, "example default pool name")
	require.Equal(t, "OMNARA_UNIKRAFT_DEFAULT_POOL_TOKEN", cfg.DefaultMachinePools[0].ProviderAuthEnvVar,
		"example default pool provider_auth_env_var")
	require.NotNil(t, cfg.DefaultMachinePools[0].MinMachineMemoryMB, "example minimum machine memory")
	require.Equal(t, 2048, *cfg.DefaultMachinePools[0].MinMachineMemoryMB, "example minimum machine memory")
	if string(cfg.DefaultMachinePools[0].ProviderConfig) != `{}` {
		t.Fatalf("provider config = %s", cfg.DefaultMachinePools[0].ProviderConfig)
	}
}

func TestDefaultMachinePoolTemplateRejectsBoundaryWhitespaceName(t *testing.T) {
	maxTotalMachines := int32(1)
	t.Setenv("TEST_DEFAULT_POOL_TOKEN", "kraft-token")
	_, err := defaultMachinePoolTemplateFromFile(defaultMachinePoolTemplateFile{
		Name:               " default-pool ",
		Provider:           "unikraft",
		ProviderAuthEnvVar: "TEST_DEFAULT_POOL_TOKEN",
		MaxTotalMachines:   &maxTotalMachines,
	}, "pools[0]")
	require.Error(t, err, "error")
	require.Contains(t, err.Error(), "must not start or end with whitespace", "error")
}

func TestLoadDefaultBlaxelMachinePoolTemplateWithoutCPU(t *testing.T) {
	path := filepath.Join(t.TempDir(), "default-pool.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
pools:
  - name: blaxel-pool
    provider: blaxel
    provider_auth_env_var: BLAXEL_POOL_TOKEN
    default_machine_memory_mb: 1024
    default_machine_provider_options:
      image: blaxel/base-image:latest
      region: us-pdx-1
    provider_config:
      workspace: omnara
    max_total_machines: 2
    max_total_memory_mb: 2048
    max_machine_memory_mb: 1024
`), 0o644), "write default pool template")
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_DEFAULT_MACHINE_POOL_TEMPLATES", path)
	t.Setenv("BLAXEL_POOL_TOKEN", "blaxel-token")

	cfg, err := Load()
	require.NoError(t, err, "load blaxel default pool template")
	loaded := cfg.DefaultMachinePools[0]
	require.Nil(t, loaded.DefaultMachineCPU, "blaxel default pool cpu fields = default")
	require.Nil(t, loaded.MaxTotalCPU, "blaxel default pool cpu fields = default")
	require.Nil(t, loaded.MinMachineCPU, "blaxel default pool cpu fields = default")
	require.Nil(t, loaded.MaxMachineCPU, "blaxel default pool cpu fields = default")
}

func TestLoadDefaultMachinePoolTemplateAllowsZeroTotalCaps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "default-pool.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
pools:
  - name: zero-cap-pool
    provider: blaxel
    provider_auth_env_var: BLAXEL_POOL_TOKEN
    default_machine_memory_mb: 128
    default_machine_provider_options:
      image: blaxel/base-image:latest
      region: us-pdx-1
    provider_config:
      workspace: omnara
    max_total_machines: 0
    max_total_memory_mb: 0
    max_machine_memory_mb: 128
`), 0o644), "write default pool template")
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_DEFAULT_MACHINE_POOL_TEMPLATES", path)
	t.Setenv("BLAXEL_POOL_TOKEN", "blaxel-token")

	cfg, err := Load()
	require.NoError(t, err, "load zero-cap default pool template")
	require.Len(t, cfg.DefaultMachinePools, 1, "unexpected zero-cap default pool templates")
	require.Equal(t, int32(0), cfg.DefaultMachinePools[0].MaxTotalMachines, "unexpected zero-cap default pool templates")
	require.NotNil(t, cfg.DefaultMachinePools[0].MaxTotalMemoryMB, "unexpected zero-cap default pool templates")
	require.Equal(t, 0, *cfg.DefaultMachinePools[0].MaxTotalMemoryMB, "unexpected zero-cap default pool templates")
}

func TestLoadDefaultMachinePoolTemplateRequiresMachineCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "default-pool.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
pools:
  - name: missing-cap-pool
    provider: blaxel
    provider_auth_env_var: BLAXEL_POOL_TOKEN
    default_machine_memory_mb: 128
    default_machine_provider_options:
      image: blaxel/base-image:latest
      region: us-pdx-1
    provider_config:
      workspace: omnara
    max_total_memory_mb: 128
    max_machine_memory_mb: 128
`), 0o644), "write default pool template")
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_DEFAULT_MACHINE_POOL_TEMPLATES", path)
	t.Setenv("BLAXEL_POOL_TOKEN", "blaxel-token")

	_, err := Load()
	require.Error(t, err, "error")
	require.Contains(t, err.Error(), "max_total_machines must be set", "error")
}

func TestDefaultMachinePoolTemplateResourceLimits(t *testing.T) {
	zero, negative := 0, -1
	t.Setenv("TEST_DEFAULT_POOL_TOKEN", "kraft-token")
	for _, test := range []struct {
		name string
		set  func(*defaultMachinePoolTemplateFile)
		want string
	}{
		{"negative min cpu", func(f *defaultMachinePoolTemplateFile) { f.MinMachineCPU = &negative },
			"min_machine_cpu cannot be negative"},
		{"negative min memory", func(f *defaultMachinePoolTemplateFile) { f.MinMachineMemoryMB = &negative },
			"min_machine_memory_mb cannot be negative"},
		{"zero min memory", func(f *defaultMachinePoolTemplateFile) { f.MinMachineMemoryMB = &zero }, ""},
		{"zero max total cpu", func(f *defaultMachinePoolTemplateFile) { f.MaxTotalCPU = &zero }, ""},
		{"zero max machine cpu", func(f *defaultMachinePoolTemplateFile) { f.MaxMachineCPU = &zero },
			"max_machine_cpu must be positive"},
		{"zero max machine memory", func(f *defaultMachinePoolTemplateFile) { f.MaxMachineMemoryMB = &zero },
			"max_machine_memory_mb must be positive"},
	} {
		t.Run(test.name, func(t *testing.T) {
			maxTotalMachines := int32(1)
			file := defaultMachinePoolTemplateFile{
				Name:               "default-pool",
				Provider:           "unikraft",
				ProviderAuthEnvVar: "TEST_DEFAULT_POOL_TOKEN",
				MaxTotalMachines:   &maxTotalMachines,
			}
			test.set(&file)
			_, err := defaultMachinePoolTemplateFromFile(file, "pools[0]")
			require.True(t, errorMatches(err, test.want), "error = %v, want %q", err, test.want)
		})
	}
}

func TestLoadDefaultMachinePoolTemplateRejectsInvalidPools(t *testing.T) {
	pool := func(fields string) string {
		return fields + `
    provider: unikraft
    default_machine_cpu: 1
    default_machine_memory_mb: 1024
    default_machine_provider_options:
        image: registry.example.com/agent:latest
        metro: sfo
    max_total_machines: 1
    max_total_cpu: 1
    max_total_memory_mb: 1024
    max_machine_cpu: 1
    max_machine_memory_mb: 1024`
	}
	named := "\n  - name: token-pool\n    provider_auth_env_var: TEST_DEFAULT_POOL_TOKEN"
	for _, test := range []struct {
		name, pools, token, want string
	}{
		{"missing auth env var", pool("\n  - name: token-pool"), "kraft-token", "provider_auth_env_var is required"},
		{"empty auth env value", pool(named), "", "TEST_DEFAULT_POOL_TOKEN is not set"},
		{"NUL default cwd", pool(named + "\n    default_cwd: \"/workspace\\u0000bad\""), "kraft-token",
			"default_cwd cannot contain NUL"},
		{"missing name", pool("\n  - provider_auth_env_var: TEST_DEFAULT_POOL_TOKEN"), "kraft-token", "name is required"},
		{"duplicate names", pool(named) + pool(named), "kraft-token", "duplicates an earlier pool name"},
		{"unknown default machine field", pool(named + "\n    default_machine_image: registry.example.com/agent:latest"),
			"kraft-token", "default_machine_image"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "default-pool.yaml")
			require.NoError(t, os.WriteFile(path, []byte("pools:"+test.pools+"\n"), 0o644))
			t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
			t.Setenv("OMNARA_DEFAULT_MACHINE_POOL_TEMPLATES", path)
			t.Setenv("TEST_DEFAULT_POOL_TOKEN", test.token)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}
