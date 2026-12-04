package executionstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/secretops"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

const (
	MaxResolvedEnvironmentBytes   = 1024 * 1024
	MaxResolvedEnvironmentEntries = 4096
	MaxEnvironmentEntryBytes      = 128*1024 - 1
)

type MachinePoolResources struct {
	CPU      int64
	MemoryMB int64
}

type MachineProvisioningConfig struct {
	CPU             *int
	MemoryMB        *int
	ProviderOptions map[string]json.RawMessage
}

type MachineResourceFacts struct {
	CPU      *int
	MemoryMB *int
}

type MachinePoolProviderPolicy struct {
	DefaultProvisioning      MachineProvisioningConfig
	ResourceLimits           MachineResourceLimits
	ProviderConfig           json.RawMessage
	RuntimeProtectionEnabled bool
}

type MachineProvisioningOverlay struct {
	CPU             *int
	MemoryMB        *int
	ProviderOptions map[string]json.RawMessage
}

type MachineEnvironment struct {
	Env       map[string]string
	SecretEnv map[string]uuid.UUID
}

type MachineEnvironmentOverlay struct {
	Env       map[string]*string
	SecretEnv map[string]*uuid.UUID
}

type MachineBindingConfig struct {
	Cwd                    string
	EnvironmentOverlay     MachineEnvironmentOverlay
	DeleteAfterIdleMinutes *int
}

type ResolvedPoolMachine struct {
	Provisioning       MachineProvisioningConfig
	MachineCwd         string
	MachineEnvironment MachineEnvironment
	BindingConfig      MachineBindingConfig
}

type machinePoolDefaults struct {
	Provisioning MachineProvisioningConfig
	Environment  MachineEnvironment
}

type ConfigurableMachineResources struct {
	CPU      bool
	MemoryMB bool
}

type MachinePoolProviders interface {
	ConfigurableMachineResources(provider string) (ConfigurableMachineResources, error)
	ValidatePool(
		provider string,
		policy MachinePoolProviderPolicy,
	) error
	ResolveMachineProviderOptions(
		provider string,
		defaultOptions map[string]json.RawMessage,
		projectOptions map[string]json.RawMessage,
		agentOptions map[string]json.RawMessage,
	) (map[string]json.RawMessage, error)
	BuildMachineProvisioningIntent(
		provider string,
		policy MachinePoolProviderPolicy,
		machineProvisioning MachineProvisioningConfig,
	) (MachineProvisioningConfig, error)
}

func (s *Store) ResolveMachineProvisioning(
	provider string,
	policy MachinePoolProviderPolicy,
	projectOverlay, agentOverlay MachineProvisioningOverlay,
) (MachineProvisioningConfig, error) {
	machineProvisioning := policy.DefaultProvisioning
	machineProvisioning.CPU = effectiveMachineResourceDefault(
		machineProvisioning.CPU, projectOverlay.CPU, agentOverlay.CPU,
	)
	machineProvisioning.MemoryMB = effectiveMachineResourceDefault(
		machineProvisioning.MemoryMB, projectOverlay.MemoryMB, agentOverlay.MemoryMB,
	)
	providerOptions, err := s.machinePoolProviders.ResolveMachineProviderOptions(
		provider,
		policy.DefaultProvisioning.ProviderOptions,
		projectOverlay.ProviderOptions,
		agentOverlay.ProviderOptions,
	)
	if err != nil {
		return MachineProvisioningConfig{}, storeerr.InvalidRequest(err)
	}
	machineProvisioning.ProviderOptions = providerOptions
	if err := validateMachineProvisioning(machineProvisioning); err != nil {
		return MachineProvisioningConfig{}, storeerr.InvalidRequest(err)
	}
	resolved, err := s.machinePoolProviders.BuildMachineProvisioningIntent(
		provider,
		policy,
		machineProvisioning,
	)
	if err != nil {
		return MachineProvisioningConfig{}, storeerr.InvalidRequest(err)
	}
	return resolved, nil
}

func (s *Store) resolvePoolMachineProvisioningConfig(
	poolGrant dbsqlc.GetActiveProjectMachinePoolGrantForLaunchRow,
	agentMachine agentconfig.RuntimeMachine,
) (MachineProvisioningConfig, error) {
	poolDefault, err := MachineProvisioningFromDefaults(
		storeutil.IntPtr(poolGrant.DefaultMachineCpu),
		storeutil.IntPtr(poolGrant.DefaultMachineMemoryMb),
		poolGrant.DefaultMachineProviderOptions,
	)
	if err != nil {
		return MachineProvisioningConfig{}, fmt.Errorf("machine pool default_machine fields: %w", err)
	}
	projectOverlay, err := machineProvisioningOverlayFromColumns(
		storeutil.IntPtr(poolGrant.GrantDefaultMachineCpu),
		storeutil.IntPtr(poolGrant.GrantDefaultMachineMemoryMb),
		poolGrant.GrantDefaultMachineProviderOptionsOverlay,
	)
	if err != nil {
		return MachineProvisioningConfig{}, fmt.Errorf("project machine pool grant default_machine fields: %w", err)
	}
	policy := MachinePoolProviderPolicy{
		DefaultProvisioning: poolDefault,
		ResourceLimits: MachineResourceLimits{
			MaxTotalCPU:        storeutil.IntPtr(poolGrant.PoolMaxTotalCpu),
			MaxTotalMemoryMB:   storeutil.IntPtr(poolGrant.PoolMaxTotalMemoryMb),
			MinMachineCPU:      storeutil.IntPtr(poolGrant.PoolMinMachineCpu),
			MinMachineMemoryMB: storeutil.IntPtr(poolGrant.PoolMinMachineMemoryMb),
			MaxMachineCPU:      storeutil.IntPtr(poolGrant.PoolMaxMachineCpu),
			MaxMachineMemoryMB: storeutil.IntPtr(poolGrant.PoolMaxMachineMemoryMb),
		},
		ProviderConfig: poolGrant.ProviderConfig,
	}
	return s.ResolveMachineProvisioning(
		poolGrant.Provider,
		policy,
		projectOverlay,
		runtimeMachineProvisioningOverlay(agentMachine),
	)
}

func (s *Store) ResolvePoolMachine(
	poolGrant dbsqlc.GetActiveProjectMachinePoolGrantForLaunchRow,
	agentMachine agentconfig.RuntimeMachine,
) (ResolvedPoolMachine, error) {
	provisioning, err := s.resolvePoolMachineProvisioningConfig(poolGrant, agentMachine)
	if err != nil {
		return ResolvedPoolMachine{}, err
	}
	poolDefaultEnvironment, err := MachineEnvironmentFromColumns(
		poolGrant.DefaultMachineEnv,
		poolGrant.DefaultMachineSecretEnv,
	)
	if err != nil {
		return ResolvedPoolMachine{}, fmt.Errorf("machine pool default_machine fields: %w", err)
	}
	projectEnvironmentOverlay, err := machineEnvironmentOverlayFromColumns(
		poolGrant.GrantDefaultMachineEnvOverlay,
		poolGrant.GrantDefaultMachineSecretEnvOverlay,
	)
	if err != nil {
		return ResolvedPoolMachine{}, fmt.Errorf("project machine pool grant default_machine fields: %w", err)
	}
	machineEnv, err := resolveMachineEnvironment(
		poolDefaultEnvironment,
		projectEnvironmentOverlay,
	)
	if err != nil {
		return ResolvedPoolMachine{}, err
	}
	bindingEnvironmentOverlay := runtimeMachineEnvironmentOverlay(agentMachine)
	if _, err := resolveMachineEnvironment(
		machineEnv,
		bindingEnvironmentOverlay,
	); err != nil {
		return ResolvedPoolMachine{}, err
	}
	return ResolvedPoolMachine{
		Provisioning:       provisioning,
		MachineCwd:         resolveMachineCwd(poolGrant.DefaultCwd, poolGrant.GrantDefaultCwd),
		MachineEnvironment: machineEnv,
		BindingConfig: MachineBindingConfig{
			Cwd:                    agentMachine.Cwd,
			EnvironmentOverlay:     bindingEnvironmentOverlay,
			DeleteAfterIdleMinutes: agentMachine.DeleteAfterIdleMinutes,
		},
	}, nil
}

func (s *Store) ResolveMachineProviderAuthToken(
	ctx context.Context,
	orgID uuid.UUID,
	managementKind management.Kind,
	providerAuthSecretID uuid.UUID,
	providerAuthEnvVar string,
) (string, error) {
	credential, err := s.ResolveMachineProviderCredential(
		ctx,
		orgID,
		managementKind,
		providerAuthSecretID,
		providerAuthEnvVar,
	)
	return credential.Token, err
}

func (s *Store) ResolveMachineProviderConfigSecret(ctx context.Context, orgID, secretID uuid.UUID) (string, error) {
	secret, err := s.secrets.ReadOrgOwnedSecretPayload(ctx, secretstore.ReadOrgOwnedSecretPayloadInput{
		OrgID:          orgID,
		SecretID:       secretID,
		ManagementKind: management.Tenant,
		Kind:           secretstore.SecretKindGeneric,
	})
	if errors.Is(err, storeerr.ErrNotFound) {
		return "", errors.New("secret is unavailable")
	}
	if err != nil {
		return "", err
	}
	return secret.Payload[secrets.KeyValue], nil
}

type MachineProviderCredential struct {
	Token     string
	VersionID uuid.UUID
}

func (s *Store) ResolveMachineProviderCredential(
	ctx context.Context,
	orgID uuid.UUID,
	managementKind management.Kind,
	providerAuthSecretID uuid.UUID,
	providerAuthEnvVar string,
) (MachineProviderCredential, error) {
	switch managementKind {
	case management.Tenant:
		if providerAuthSecretID == uuid.Nil {
			return MachineProviderCredential{}, errors.New("provider_auth_secret_id is required")
		}
		credential, err := s.secrets.ReadOrgOwnedSecretPayload(ctx, secretstore.ReadOrgOwnedSecretPayloadInput{
			OrgID:          orgID,
			SecretID:       providerAuthSecretID,
			ManagementKind: management.Tenant,
			Kind:           secretstore.SecretKindGeneric,
		})
		if err != nil {
			if errors.Is(err, storeerr.ErrNotFound) {
				return MachineProviderCredential{}, errors.New("machine pool provider auth secret is unavailable")
			}
			return MachineProviderCredential{}, err
		}
		token := strings.TrimSpace(credential.Payload[secrets.KeyValue])
		if token == "" {
			return MachineProviderCredential{}, errors.New("machine pool provider auth secret value is required")
		}
		return MachineProviderCredential{Token: token, VersionID: credential.CurrentVersionID}, nil
	case management.Cluster:
		token := strings.TrimSpace(os.Getenv(providerAuthEnvVar))
		if token == "" {
			return MachineProviderCredential{}, fmt.Errorf("provider auth env var %s is required", providerAuthEnvVar)
		}
		return MachineProviderCredential{Token: token}, nil
	default:
		return MachineProviderCredential{}, fmt.Errorf(
			"machine pool management kind %q is invalid",
			managementKind,
		)
	}
}

func (s *Store) validatePoolDefaultsTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	input CreateMachinePoolInput,
	defaults machinePoolDefaults,
) error {
	if _, err := resolveMachineEnvironmentTx(ctx, qtx, input.OrgID, uuid.Nil, defaults.Environment); err != nil {
		return fmt.Errorf("machine pool default_machine fields %w", err)
	}
	return storeerr.InvalidRequest(s.machinePoolProviders.ValidatePool(
		input.Provider,
		MachinePoolProviderPolicy{
			DefaultProvisioning:      defaults.Provisioning,
			RuntimeProtectionEnabled: input.RuntimeProtectionEnabled,
			ResourceLimits: MachineResourceLimits{
				MaxTotalCPU:        input.MaxTotalCPU,
				MaxTotalMemoryMB:   input.MaxTotalMemoryMB,
				MinMachineCPU:      input.MinMachineCPU,
				MinMachineMemoryMB: input.MinMachineMemoryMB,
				MaxMachineCPU:      input.MaxMachineCPU,
				MaxMachineMemoryMB: input.MaxMachineMemoryMB,
			},
			ProviderConfig: input.ProviderConfig,
		},
	))

}

func resolveMachineEnvironment(
	base MachineEnvironment,
	overlays ...MachineEnvironmentOverlay,
) (MachineEnvironment, error) {
	if err := validateMachineEnvironment(base); err != nil {
		return MachineEnvironment{}, err
	}
	resolved := MachineEnvironment{Env: maps.Clone(base.Env), SecretEnv: maps.Clone(base.SecretEnv)}
	for _, overlay := range overlays {
		if err := validateMachineEnvironmentOverlay(overlay); err != nil {
			return MachineEnvironment{}, err
		}
		if overlay.Env != nil {
			resolved.Env = applyMapOverlay(resolved.Env, overlay.Env)
		}
		if overlay.SecretEnv != nil {
			resolved.SecretEnv = applyMapOverlay(resolved.SecretEnv, overlay.SecretEnv)
		}
	}
	if err := validateMachineEnvironment(resolved); err != nil {
		return MachineEnvironment{}, err
	}
	return resolved, nil
}

func resolveMachineEnvironmentTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	orgID, projectID uuid.UUID,
	base MachineEnvironment,
	overlays ...MachineEnvironmentOverlay,
) (MachineEnvironment, error) {
	environment, err := resolveMachineEnvironment(base, overlays...)
	if err != nil {
		return MachineEnvironment{}, err
	}
	if err := validateMachineEnvironmentSecretsTx(ctx, qtx, orgID, projectID, environment); err != nil {
		return MachineEnvironment{}, err
	}
	return environment, nil
}

func applyMapOverlay[T any](base map[string]T, overlay map[string]*T) map[string]T {
	if base == nil {
		base = map[string]T{}
	}
	for key, value := range overlay {
		if value == nil {
			delete(base, key)
			continue
		}
		base[key] = *value
	}
	return base
}

func validateMachineProvisioning(machineProvisioning MachineProvisioningConfig) error {
	if _, err := resourcesFromMachineProvisioning(machineProvisioning); err != nil {
		return err
	}
	if machineProvisioning.ProviderOptions == nil {
		return errors.New("requires provider_options")
	}
	return nil
}

func validateMachineEnvironment(environment MachineEnvironment) error {
	if err := validateEnvironmentEntryCount(len(environment.Env), len(environment.SecretEnv)); err != nil {
		return err
	}
	if err := validateEnvNames("env", environment.Env); err != nil {
		return err
	}
	for key, value := range environment.Env {
		if strings.ContainsRune(value, 0) {
			return fmt.Errorf("env.%s cannot contain NUL", key)
		}
		if err := validateEnvironmentEntrySize("env", key, value); err != nil {
			return err
		}
	}
	if err := validateEnvNames("secret_env", environment.SecretEnv); err != nil {
		return err
	}
	for key, secretID := range environment.SecretEnv {
		if _, ok := environment.Env[key]; ok {
			return fmt.Errorf("env and secret_env cannot both set key %s", key)
		}
		if secretID == uuid.Nil {
			return fmt.Errorf("secret_env.%s is required", key)
		}
	}
	return nil
}

func validateMachineEnvironmentOverlay(overlay MachineEnvironmentOverlay) error {
	if err := validateEnvironmentEntryCount(len(overlay.Env), len(overlay.SecretEnv)); err != nil {
		return err
	}
	if err := validateEnvNames("env", overlay.Env); err != nil {
		return err
	}
	return validateEnvNames("secret_env", overlay.SecretEnv)
}

func validateEnvironmentEntrySize(field, key, value string) error {
	if len(key)+len("=")+len(value) > MaxEnvironmentEntryBytes {
		return fmt.Errorf("%s.%s must be at most %d bytes including its key", field, key, MaxEnvironmentEntryBytes)
	}
	return nil
}

func validateEnvironmentEntryCount(envEntries, secretEnvEntries int) error {
	if envEntries+secretEnvEntries > MaxResolvedEnvironmentEntries {
		return fmt.Errorf(
			"env and secret_env may contain at most %d entries combined",
			MaxResolvedEnvironmentEntries,
		)
	}
	return nil
}

func validateEnvNames[T any](field string, values map[string]T) error {
	for key := range values {
		if err := validateEnvName(field, key); err != nil {
			return err
		}
	}
	return nil
}

func validateEnvName(field, key string) error {
	if key == "" {
		return fmt.Errorf("%s key is required", field)
	}
	if strings.Contains(key, "=") || strings.ContainsRune(key, 0) {
		return fmt.Errorf("%s key %q is invalid", field, key)
	}
	if strings.HasPrefix(strings.ToUpper(key), "OMNARA_") {
		return fmt.Errorf("%s cannot set reserved OMNARA_ key %s", field, key)
	}
	return nil
}

type MachineProvisioningColumns struct {
	CPU             *int32
	MemoryMB        *int32
	ProviderOptions json.RawMessage
}

func machineProvisioningToColumns(
	machineProvisioning MachineProvisioningConfig,
) (MachineProvisioningColumns, error) {
	if err := validateMachineProvisioning(machineProvisioning); err != nil {
		return MachineProvisioningColumns{}, err
	}
	if machineProvisioning.CPU != nil && *machineProvisioning.CPU > math.MaxInt32 {
		return MachineProvisioningColumns{}, fmt.Errorf("cpu must be between 1 and %d", math.MaxInt32)
	}
	if machineProvisioning.MemoryMB != nil && *machineProvisioning.MemoryMB > math.MaxInt32 {
		return MachineProvisioningColumns{}, fmt.Errorf("memory_mb must be between 1 and %d", math.MaxInt32)
	}
	providerOptions, err := marshalJSON(machineProvisioning.ProviderOptions)
	if err != nil {
		return MachineProvisioningColumns{}, err
	}
	return MachineProvisioningColumns{
		CPU:             storeutil.Int32Ptr(machineProvisioning.CPU),
		MemoryMB:        storeutil.Int32Ptr(machineProvisioning.MemoryMB),
		ProviderOptions: providerOptions,
	}, nil
}

func machineEnvironmentToColumns(environment MachineEnvironment) (json.RawMessage, json.RawMessage, error) {
	if err := validateMachineEnvironment(environment); err != nil {
		return nil, nil, err
	}
	if environment.Env == nil {
		environment.Env = map[string]string{}
	}
	env, err := marshalJSON(environment.Env)
	if err != nil {
		return nil, nil, err
	}
	if environment.SecretEnv == nil {
		environment.SecretEnv = map[string]uuid.UUID{}
	}
	secretEnv, err := marshalJSON(environment.SecretEnv)
	if err != nil {
		return nil, nil, err
	}
	return env, secretEnv, nil
}

func MachineEnvironmentOverlayToColumns(
	overlay MachineEnvironmentOverlay,
) (json.RawMessage, json.RawMessage, error) {
	if err := validateMachineEnvironmentOverlay(overlay); err != nil {
		return nil, nil, err
	}
	if overlay.Env == nil {
		overlay.Env = map[string]*string{}
	}
	envOverlay, err := marshalJSON(overlay.Env)
	if err != nil {
		return nil, nil, err
	}
	if overlay.SecretEnv == nil {
		overlay.SecretEnv = map[string]*uuid.UUID{}
	}
	secretEnvOverlay, err := marshalJSON(overlay.SecretEnv)
	if err != nil {
		return nil, nil, err
	}
	return envOverlay, secretEnvOverlay, nil
}

func MachineProvisioningFromDefaults(
	cpu, memoryMB *int,
	providerOptions json.RawMessage,
) (MachineProvisioningConfig, error) {
	return machineProvisioningFromColumns(cpu, memoryMB, providerOptions)
}

func MachineProvisioningFromRecord(machine MachineRecord) (MachineProvisioningConfig, error) {
	return machineProvisioningFromColumns(
		machine.CPU,
		machine.MemoryMB,
		machine.ProviderOptions,
	)
}

func machineProvisioningFromColumns(
	cpu, memoryMB *int,
	providerOptions json.RawMessage,
) (MachineProvisioningConfig, error) {
	machineProvisioning := MachineProvisioningConfig{CPU: cpu, MemoryMB: memoryMB}
	if err := decodeMachineJSONField(
		providerOptions,
		"provider_options",
		&machineProvisioning.ProviderOptions,
	); err != nil {
		return MachineProvisioningConfig{}, err
	}
	if err := validateMachineProvisioning(machineProvisioning); err != nil {
		return MachineProvisioningConfig{}, err
	}
	return machineProvisioning, nil
}

func effectiveMachineEnvironment(
	machineEnv, machineSecretEnv json.RawMessage,
	bindingOverlay MachineEnvironmentOverlay,
) (MachineEnvironment, error) {
	environment, err := MachineEnvironmentFromColumns(machineEnv, machineSecretEnv)
	if err != nil {
		return MachineEnvironment{}, err
	}
	return resolveMachineEnvironment(environment, bindingOverlay)
}

func MachineEnvironmentFromColumns(env, secretEnv json.RawMessage) (MachineEnvironment, error) {
	var environment MachineEnvironment
	if err := decodeMachineJSONField(env, "env", &environment.Env); err != nil {
		return MachineEnvironment{}, err
	}
	if err := decodeMachineJSONField(secretEnv, "secret_env", &environment.SecretEnv); err != nil {
		return MachineEnvironment{}, err
	}
	if err := validateMachineEnvironment(environment); err != nil {
		return MachineEnvironment{}, err
	}
	return environment, nil
}

func decodeMachineJSONField(raw json.RawMessage, fieldName string, dest any) error {
	raw = normalizedJSON(raw)
	if err := decodeStrictObject(raw, dest); err != nil {
		return fmt.Errorf("%s: %w", fieldName, err)
	}
	return nil
}

func machineProvisioningOverlayFromColumns(
	cpu, memoryMB *int,
	providerOptionsOverlay json.RawMessage,
) (MachineProvisioningOverlay, error) {
	overlay := MachineProvisioningOverlay{CPU: cpu, MemoryMB: memoryMB}
	providerOptionsOverlay = normalizedJSON(providerOptionsOverlay)
	if err := json.Unmarshal(providerOptionsOverlay, &overlay.ProviderOptions); err != nil {
		return MachineProvisioningOverlay{}, err
	}
	if len(overlay.ProviderOptions) == 0 {
		overlay.ProviderOptions = nil
	}
	return overlay, nil
}

func machineEnvironmentOverlayFromColumns(
	envOverlay, secretEnvOverlay json.RawMessage,
) (MachineEnvironmentOverlay, error) {
	var overlay MachineEnvironmentOverlay
	envOverlay = normalizedJSON(envOverlay)
	if err := json.Unmarshal(envOverlay, &overlay.Env); err != nil {
		return MachineEnvironmentOverlay{}, err
	}
	if len(overlay.Env) == 0 {
		overlay.Env = nil
	}
	secretEnvOverlay = normalizedJSON(secretEnvOverlay)
	if err := json.Unmarshal(secretEnvOverlay, &overlay.SecretEnv); err != nil {
		return MachineEnvironmentOverlay{}, err
	}
	if len(overlay.SecretEnv) == 0 {
		overlay.SecretEnv = nil
	}
	return overlay, nil
}

func runtimeMachineProvisioningOverlay(machine agentconfig.RuntimeMachine) MachineProvisioningOverlay {
	return MachineProvisioningOverlay{
		CPU:             machine.MachineCPU,
		MemoryMB:        machine.MachineMemoryMB,
		ProviderOptions: machine.MachineProviderOptionsOverlay,
	}
}

func runtimeMachineEnvironmentOverlay(machine agentconfig.RuntimeMachine) MachineEnvironmentOverlay {
	return MachineEnvironmentOverlay{Env: machine.EnvOverlay, SecretEnv: machine.SecretEnvOverlay}
}

func hasMachineProvisioningOverlay(machine agentconfig.RuntimeMachine) bool {
	return machine.MachineCPU != nil ||
		machine.MachineMemoryMB != nil ||
		machine.MachineProviderOptionsOverlay != nil
}

func validateMachineEnvironmentSecretsTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	orgID, projectID uuid.UUID,
	environment MachineEnvironment,
) error {
	validatedSecretIDs := make(map[uuid.UUID]struct{}, len(environment.SecretEnv))
	for envName, secretID := range environment.SecretEnv {
		if _, ok := validatedSecretIDs[secretID]; ok {
			continue
		}
		var secret secretops.Facts
		if projectID == uuid.Nil {
			record, err := qtx.GetSecret(ctx, dbsqlc.GetSecretParams{OrgID: orgID, ID: secretID})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("secret_env.%s secret is not found or not org-owned: %w", envName, storeerr.ErrNotFound)
				}
				return fmt.Errorf("secret_env.%s: %w", envName, err)
			}
			secret = secretops.FactsFromGet(record)
			if secret.OwnerKind != secretstore.SecretOwnerOrg {
				return fmt.Errorf("secret_env.%s secret is not found or not org-owned: %w", envName, storeerr.ErrNotFound)
			}
		} else {
			record, err := qtx.GetProjectAvailableSecret(
				ctx,
				dbsqlc.GetProjectAvailableSecretParams{
					OrgID:     orgID,
					ProjectID: projectID,
					SecretID:  secretID,
				},
			)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("secret_env.%s secret is not available to the project: %w", envName, storeerr.ErrNotFound)
				}
				return fmt.Errorf("secret_env.%s: %w", envName, err)
			}
			secret = secretops.FactsFromProjectAvailable(record)
		}
		if secret.ManagementKind != management.Tenant {
			return fmt.Errorf(
				"secret_env.%s secret is not available for tenant-managed resources: %w",
				envName,
				storeerr.ErrNotFound,
			)
		}
		if secret.Kind != secretstore.SecretKindGeneric {
			return fmt.Errorf(
				"secret_env.%s secret kind %q does not match expected kind %q: %w",
				envName,
				secret.Kind,
				secretstore.SecretKindGeneric,
				storeerr.ErrInvalidSecretRequest,
			)
		}
		validatedSecretIDs[secretID] = struct{}{}
	}
	return nil
}

func environmentByteSize(env map[string]string) int {
	size := 0
	for name, value := range env {
		size += len(name) + len(value)
	}
	return size
}

func (s *Store) ResolveEnvironmentSecrets(
	ctx context.Context,
	orgID, projectID uuid.UUID,
	envJSON, secretEnvJSON json.RawMessage,
) (map[string]string, error) {
	environment, err := MachineEnvironmentFromColumns(envJSON, secretEnvJSON)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", storeerr.ErrPermanentEnvironment, err)
	}
	return s.resolveEnvironmentSecrets(ctx, orgID, projectID, environment)
}

func (s *Store) resolveEnvironmentSecrets(
	ctx context.Context,
	orgID, projectID uuid.UUID,
	environment MachineEnvironment,
) (map[string]string, error) {
	env := maps.Clone(environment.Env)
	secretEnv := environment.SecretEnv
	if env == nil {
		env = map[string]string{}
	}
	resolvedBytes := environmentByteSize(env)
	if resolvedBytes > MaxResolvedEnvironmentBytes {
		return nil, fmt.Errorf("%w: resolved environment exceeds size limit", storeerr.ErrPermanentEnvironment)
	}
	resolvedSecrets := make(map[uuid.UUID]string, len(secretEnv))
	for envName, secretID := range secretEnv {
		value, ok := resolvedSecrets[secretID]
		if !ok {
			payload, err := s.readEnvironmentSecretPayload(ctx, orgID, projectID, secretID)
			if err != nil {
				if errors.Is(err, storeerr.ErrNotFound) {
					continue
				}
				if errors.Is(err, storeerr.ErrInvalidSecretRequest) {
					return nil, fmt.Errorf("%w: secret_env.%s: %w", storeerr.ErrPermanentEnvironment, envName, err)
				}
				return nil, fmt.Errorf("secret_env.%s: %w", envName, err)
			}
			value = payload.Payload[secrets.KeyValue]
			if strings.ContainsRune(value, 0) {
				return nil, fmt.Errorf(
					"%w: secret_env.%s value cannot contain NUL",
					storeerr.ErrPermanentEnvironment,
					envName,
				)
			}
			resolvedSecrets[secretID] = value
		}
		if err := validateEnvironmentEntrySize("secret_env", envName, value); err != nil {
			return nil, fmt.Errorf("%w: %w", storeerr.ErrPermanentEnvironment, err)
		}
		resolvedBytes += len(envName) + len(value)
		if resolvedBytes > MaxResolvedEnvironmentBytes {
			return nil, fmt.Errorf("%w: resolved environment exceeds size limit", storeerr.ErrPermanentEnvironment)
		}
		env[envName] = value
	}
	return env, nil
}

func (s *Store) readEnvironmentSecretPayload(
	ctx context.Context,
	orgID, projectID, secretID uuid.UUID,
) (secretstore.SecretPayloadRecord, error) {
	if projectID == uuid.Nil {
		return s.secrets.ReadOrgOwnedSecretPayload(ctx, secretstore.ReadOrgOwnedSecretPayloadInput{
			OrgID:          orgID,
			SecretID:       secretID,
			ManagementKind: management.Tenant,
			Kind:           secretstore.SecretKindGeneric,
		})
	}
	return s.secrets.ReadProjectAvailableSecretPayload(ctx, secretstore.ReadProjectAvailableSecretPayloadInput{
		OrgID:     orgID,
		ProjectID: projectID,
		SecretID:  secretID,
		Kind:      secretstore.SecretKindGeneric,
	})
}

func (s *Store) ResolvePoolMachineProvisioningEnv(
	ctx context.Context,
	claim PoolMachineProvisioningClaim,
) (map[string]string, error) {
	environment, err := effectiveMachineEnvironment(
		claim.Machine.Env,
		claim.Machine.SecretEnv,
		claim.BindingEnvironmentOverlay,
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", storeerr.ErrPermanentEnvironment, err)
	}
	return s.resolveEnvironmentSecrets(ctx, claim.Machine.OrgID, claim.GrantProjectID, environment)
}

func resourcesFromMachineProvisioning(
	machineProvisioning MachineProvisioningConfig,
) (MachinePoolResources, error) {
	if machineProvisioning.CPU != nil && *machineProvisioning.CPU <= 0 {
		return MachinePoolResources{}, errors.New("cpu must be a positive integer")
	}
	if machineProvisioning.MemoryMB != nil && *machineProvisioning.MemoryMB <= 0 {
		return MachinePoolResources{}, errors.New("memory_mb must be a positive integer")
	}
	resources := MachinePoolResources{}
	if machineProvisioning.CPU != nil {
		resources.CPU = int64(*machineProvisioning.CPU)
	}
	if machineProvisioning.MemoryMB != nil {
		resources.MemoryMB = int64(*machineProvisioning.MemoryMB)
	}
	return resources, nil
}

func decodeStrictObject(raw json.RawMessage, dest any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("trailing JSON value")
		}
		return err
	}
	return nil
}

func validateMachineCwdLength(field, cwd string) error {
	if utf8.RuneCountInString(cwd) > agentconfig.MaxMachineCwdLength {
		return fmt.Errorf("%s cannot exceed %d characters", field, agentconfig.MaxMachineCwdLength)
	}
	return nil
}

func resolveMachineCwd(poolCwd, grantCwd string) string {
	if grantCwd != "" {
		return grantCwd
	}
	return poolCwd
}

func resolveProcessCwd(machineCwd, bindingCwd, requestedCwd string) string {
	base := machineCwd
	if bindingCwd != "" {
		base = bindingCwd
	}
	if requestedCwd == "" {
		return base
	}
	if processcmd.IsHomeRelativePath(requestedCwd) {
		return requestedCwd
	}
	if path.IsAbs(requestedCwd) || base == "" {
		return path.Clean(requestedCwd)
	}
	if processcmd.IsHomeRelativePath(base) {
		return strings.TrimSuffix(base, "/") + "/" + requestedCwd
	}
	return path.Join(base, requestedCwd)
}

func effectiveMachineResourceDefault(pool, project, agent *int) *int {
	if agent != nil {
		return agent
	}
	if project != nil {
		return project
	}
	return pool
}
