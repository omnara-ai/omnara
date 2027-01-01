package providers

import (
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestProviderMachinePoolResourceContracts(t *testing.T) {
	for _, provider := range []string{
		"agent37", "arker", "blaxel", "boxd", "createos", "daytona", "docker", "e2b", "freestyle", "kubernetes",
		"modal", "novita", "revyl", "superserve", "tenki", "unikraft",
	} {
		t.Run(provider+" valid", func(t *testing.T) {
			policy := validProviderResourcePolicyForTest(provider)
			require.NoError(t, ValidateMachinePoolResourcePolicy(provider, policy, resourcePolicyForTest(provider)),
				"validate %s resource policy", provider)
		})
	}
	t.Run("daytona valid with optional defaults", func(t *testing.T) {
		policy := validProviderResourcePolicyForTest("daytona")
		policy.DefaultProvisioning.CPU = new(1)
		policy.DefaultProvisioning.MemoryMB = new(1024)
		require.NoError(t, ValidateMachinePoolResourcePolicy("daytona", policy,
			resourcePolicyForTest("daytona")), "validate daytona resource policy with defaults")
	})
	tests := []struct {
		name     string
		provider string
		mutate   func(*executionstore.MachinePoolProviderPolicy)
		want     string
	}{
		{
			name:     "unikraft requires default cpu",
			provider: "unikraft",
			mutate:   func(policy *executionstore.MachinePoolProviderPolicy) { policy.DefaultProvisioning.CPU = nil },
			want:     "require default_machine_cpu",
		},
		{
			name:     "unikraft requires default memory",
			provider: "unikraft",
			mutate:   func(policy *executionstore.MachinePoolProviderPolicy) { policy.DefaultProvisioning.MemoryMB = nil },
			want:     "require default_machine_memory_mb",
		},
		{
			name:     "unikraft requires total cpu limit",
			provider: "unikraft",
			mutate:   func(policy *executionstore.MachinePoolProviderPolicy) { policy.ResourceLimits.MaxTotalCPU = nil },
			want:     "require max_total_cpu",
		},
		{
			name:     "unikraft requires total memory limit",
			provider: "unikraft",
			mutate:   func(policy *executionstore.MachinePoolProviderPolicy) { policy.ResourceLimits.MaxTotalMemoryMB = nil },
			want:     "require max_total_memory_mb",
		},
		{
			name:     "unikraft requires per-machine cpu limit",
			provider: "unikraft",
			mutate:   func(policy *executionstore.MachinePoolProviderPolicy) { policy.ResourceLimits.MaxMachineCPU = nil },
			want:     "require max_machine_cpu",
		},
		{
			name:     "unikraft requires per-machine memory limit",
			provider: "unikraft",
			mutate:   func(policy *executionstore.MachinePoolProviderPolicy) { policy.ResourceLimits.MaxMachineMemoryMB = nil },
			want:     "require max_machine_memory_mb",
		},
		{
			name:     "daytona requires total cpu limit",
			provider: "daytona",
			mutate:   func(policy *executionstore.MachinePoolProviderPolicy) { policy.ResourceLimits.MaxTotalCPU = nil },
			want:     "require max_total_cpu",
		},
		{
			name:     "daytona requires total memory limit",
			provider: "daytona",
			mutate:   func(policy *executionstore.MachinePoolProviderPolicy) { policy.ResourceLimits.MaxTotalMemoryMB = nil },
			want:     "require max_total_memory_mb",
		},
		{
			name:     "daytona requires per-machine cpu limit",
			provider: "daytona",
			mutate:   func(policy *executionstore.MachinePoolProviderPolicy) { policy.ResourceLimits.MaxMachineCPU = nil },
			want:     "require max_machine_cpu",
		},
		{
			name:     "daytona requires per-machine memory limit",
			provider: "daytona",
			mutate:   func(policy *executionstore.MachinePoolProviderPolicy) { policy.ResourceLimits.MaxMachineMemoryMB = nil },
			want:     "require max_machine_memory_mb",
		},
		{
			name:     "blaxel forbids default cpu",
			provider: "blaxel",
			mutate: func(policy *executionstore.MachinePoolProviderPolicy) {
				policy.DefaultProvisioning.CPU = new(1)
			},
			want: "do not support default_machine_cpu",
		},
		{
			name:     "blaxel forbids total cpu limit",
			provider: "blaxel",
			mutate: func(policy *executionstore.MachinePoolProviderPolicy) {
				policy.ResourceLimits.MaxTotalCPU = new(4)
			},
			want: "do not support max_total_cpu",
		},
		{
			name:     "blaxel forbids per-machine cpu limit",
			provider: "blaxel",
			mutate: func(policy *executionstore.MachinePoolProviderPolicy) {
				policy.ResourceLimits.MaxMachineCPU = new(2)
			},
			want: "do not support max_machine_cpu",
		},
		{
			name:     "blaxel forbids per-machine cpu minimum",
			provider: "blaxel",
			mutate: func(policy *executionstore.MachinePoolProviderPolicy) {
				policy.ResourceLimits.MinMachineCPU = new(0)
			},
			want: "do not support min_machine_cpu",
		},
		{
			name:     "unikraft rejects minimum above maximum",
			provider: "unikraft",
			mutate: func(policy *executionstore.MachinePoolProviderPolicy) {
				policy.ResourceLimits.MinMachineCPU = new(9)
			},
			want: "min_machine_cpu cannot exceed max_machine_cpu",
		},
		{
			name:     "unikraft rejects negative minimum",
			provider: "unikraft",
			mutate: func(policy *executionstore.MachinePoolProviderPolicy) {
				policy.ResourceLimits.MinMachineCPU = new(-1)
			},
			want: "min_machine_cpu cannot be negative",
		},
		{
			name:     "unikraft rejects default below minimum",
			provider: "unikraft",
			mutate: func(policy *executionstore.MachinePoolProviderPolicy) {
				policy.ResourceLimits.MinMachineCPU = new(2)
			},
			want: "default_machine_cpu cannot be lower than min_machine_cpu",
		},
		{
			name:     "blaxel requires default memory",
			provider: "blaxel",
			mutate:   func(policy *executionstore.MachinePoolProviderPolicy) { policy.DefaultProvisioning.MemoryMB = nil },
			want:     "require default_machine_memory_mb",
		},
		{
			name:     "blaxel requires total memory limit",
			provider: "blaxel",
			mutate:   func(policy *executionstore.MachinePoolProviderPolicy) { policy.ResourceLimits.MaxTotalMemoryMB = nil },
			want:     "require max_total_memory_mb",
		},
		{
			name:     "blaxel requires per-machine memory limit",
			provider: "blaxel",
			mutate:   func(policy *executionstore.MachinePoolProviderPolicy) { policy.ResourceLimits.MaxMachineMemoryMB = nil },
			want:     "require max_machine_memory_mb",
		},
		{
			name:     "unikraft rejects negative total cpu limit",
			provider: "unikraft",
			mutate: func(policy *executionstore.MachinePoolProviderPolicy) {
				policy.ResourceLimits.MaxTotalCPU = new(-1)
			},
			want: "max_total_cpu cannot be negative",
		},
		{
			name:     "blaxel rejects negative total memory limit",
			provider: "blaxel",
			mutate: func(policy *executionstore.MachinePoolProviderPolicy) {
				policy.ResourceLimits.MaxTotalMemoryMB = new(-1)
			},
			want: "max_total_memory_mb cannot be negative",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			policy := validProviderResourcePolicyForTest(test.provider)
			test.mutate(&policy)
			err := ValidateMachinePoolResourcePolicy(test.provider, policy, resourcePolicyForTest(test.provider))
			require.Error(t, err, "validate resource policy error")
			require.Contains(t, err.Error(), test.want, "validate resource policy error")
		})
	}
}

func validProviderResourcePolicyForTest(
	provider string,
) executionstore.MachinePoolProviderPolicy {
	maxCPU := 8
	maxMemoryMB := 8192
	policy := executionstore.MachinePoolProviderPolicy{
		ResourceLimits: executionstore.MachineResourceLimits{
			MaxTotalCPU:        &maxCPU,
			MaxTotalMemoryMB:   &maxMemoryMB,
			MaxMachineCPU:      &maxCPU,
			MaxMachineMemoryMB: &maxMemoryMB,
		},
	}
	switch provider {
	case "agent37", "arker", "docker", "freestyle", "kubernetes", "modal", "tenki", "unikraft":
		policy.DefaultProvisioning.CPU = new(1)
		policy.DefaultProvisioning.MemoryMB = new(1024)
	case "boxd", "createos", "daytona", "e2b", "novita", "superserve":
	case "blaxel":
		policy.DefaultProvisioning.MemoryMB = new(1024)
		policy.ResourceLimits.MaxTotalCPU = nil
		policy.ResourceLimits.MaxMachineCPU = nil
	case "revyl":
		policy.ResourceLimits = executionstore.MachineResourceLimits{}
	}
	return policy
}

func resourcePolicyForTest(provider string) MachineResourcePolicy {
	switch provider {
	case "agent37", "arker", "docker", "freestyle", "kubernetes", "modal", "tenki", "unikraft":
		return MachineResourcePolicy{
			CPU: MachineResourceContract{
				PoolDefault:  MachineResourceRequired,
				Limits:       MachineResourceRequired,
				Provisioning: MachineResourceConfigured,
			},
			MemoryMB: MachineResourceContract{
				PoolDefault:  MachineResourceRequired,
				Limits:       MachineResourceRequired,
				Provisioning: MachineResourceConfigured,
			},
		}
	case "boxd", "createos", "daytona", "e2b", "novita", "superserve":
		return MachineResourcePolicy{
			CPU: MachineResourceContract{
				PoolDefault:  MachineResourceOptional,
				Limits:       MachineResourceRequired,
				Provisioning: MachineResourceProviderResolved,
			},
			MemoryMB: MachineResourceContract{
				PoolDefault:  MachineResourceOptional,
				Limits:       MachineResourceRequired,
				Provisioning: MachineResourceProviderResolved,
			},
		}
	case "blaxel":
		return MachineResourcePolicy{
			CPU: MachineResourceContract{
				PoolDefault:  MachineResourceUnsupported,
				Limits:       MachineResourceUnsupported,
				Provisioning: MachineResourceUnmodeled,
			},
			MemoryMB: MachineResourceContract{
				PoolDefault:  MachineResourceRequired,
				Limits:       MachineResourceRequired,
				Provisioning: MachineResourceConfigured,
			},
		}
	case "revyl":
		return MachineResourcePolicy{
			CPU: MachineResourceContract{
				PoolDefault:  MachineResourceUnsupported,
				Limits:       MachineResourceUnsupported,
				Provisioning: MachineResourceUnmodeled,
			},
			MemoryMB: MachineResourceContract{
				PoolDefault:  MachineResourceUnsupported,
				Limits:       MachineResourceUnsupported,
				Provisioning: MachineResourceUnmodeled,
			},
		}
	default:
		panic("unsupported test provider " + provider)
	}
}
