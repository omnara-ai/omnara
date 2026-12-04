package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/resourcemeta"
	"github.com/omnara-ai/omnara/internal/resourcename"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/resourceguard"
	"github.com/omnara-ai/omnara/internal/storage/internal/secretops"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/patch"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type MachineSourceKind string

const (
	MachineSourceKindBYO  MachineSourceKind = "byo"
	MachineSourceKindPool MachineSourceKind = "pool"
)

type MachineLifecycleState string

const (
	MachineLifecycleStateProvisioning    MachineLifecycleState = "provisioning"
	MachineLifecycleStateProvisionFailed MachineLifecycleState = "provision_failed"
	MachineLifecycleStateActive          MachineLifecycleState = "active"
	MachineLifecycleStateDeleting        MachineLifecycleState = "deleting"
	MachineLifecycleStateDeleteFailed    MachineLifecycleState = "delete_failed"
	MachineLifecycleStateDeleted         MachineLifecycleState = "deleted"
)

type MachineConnectionState string

const (
	MachineConnectionStateOnline  MachineConnectionState = "online"
	MachineConnectionStateAsleep  MachineConnectionState = "asleep"
	MachineConnectionStateOffline MachineConnectionState = "offline"
)

type MachineRecord struct {
	ID                           uuid.UUID              `json:"id"`
	OrgID                        uuid.UUID              `json:"org_id"`
	MachinePoolID                uuid.UUID              `json:"machine_pool_id,omitempty"`
	SourceKind                   MachineSourceKind      `json:"source_kind"`
	DisplayName                  string                 `json:"display_name,omitempty"`
	Description                  string                 `json:"description,omitempty"`
	Provider                     string                 `json:"provider"`
	LifecycleState               MachineLifecycleState  `json:"lifecycle_state"`
	ProviderResourceID           string                 `json:"provider_resource_id,omitempty"`
	ProviderProvisionAttemptedAt *time.Time             `json:"-"`
	ConnectionState              MachineConnectionState `json:"connection_state"`
	ConnectionStateReason        string                 `json:"connection_state_reason,omitempty"`
	FailureReport                json.RawMessage        `json:"failure_report,omitempty"`
	SandboxURL                   string                 `json:"-"`
	LastObservedAt               *time.Time             `json:"last_observed_at,omitempty"`
	CPU                          *int                   `json:"cpu,omitempty"`
	MemoryMB                     *int                   `json:"memory_mb,omitempty"`
	Cwd                          string                 `json:"cwd"`
	Env                          json.RawMessage        `json:"env,omitempty"`
	SecretEnv                    json.RawMessage        `json:"secret_env,omitempty"`
	ProviderOptions              json.RawMessage        `json:"provider_options,omitempty"`
	IdempotencyKey               string                 `json:"idempotency_key,omitempty"`
	LifecycleReasonCode          string                 `json:"lifecycle_reason_code,omitempty"`
	LifecycleReasonMessage       string                 `json:"lifecycle_reason_message,omitempty"`
	NextReconcileAfter           *time.Time             `json:"next_reconcile_after,omitempty"`
	ProvisionAttempts            int32                  `json:"provision_attempts"`
	DeleteAttempts               int32                  `json:"delete_attempts"`
	Metadata                     json.RawMessage        `json:"metadata"`
	DeletedAt                    *time.Time             `json:"deleted_at,omitempty"`
	CreatedAt                    time.Time              `json:"created_at"`
	UpdatedAt                    time.Time              `json:"updated_at"`
	LifecycleChangedAt           time.Time              `json:"-"`
	LifecycleVersion             int64                  `json:"-"`
	Created                      bool                   `json:"-"`
}

type MachineSummaryRecord struct {
	ID              uuid.UUID              `json:"id"`
	OrgID           uuid.UUID              `json:"org_id"`
	SourceKind      MachineSourceKind      `json:"source_kind"`
	DisplayName     string                 `json:"display_name,omitempty"`
	Description     string                 `json:"description,omitempty"`
	Provider        string                 `json:"provider"`
	LifecycleState  MachineLifecycleState  `json:"lifecycle_state"`
	ConnectionState MachineConnectionState `json:"connection_state"`
	LastObservedAt  *time.Time             `json:"last_observed_at,omitempty"`
	DeletedAt       *time.Time             `json:"deleted_at,omitempty"`
	CreatedAt       time.Time              `json:"created_at"`
	UpdatedAt       time.Time              `json:"updated_at"`
}

type MachinePoolRecord struct {
	ID                            uuid.UUID       `json:"id"`
	OrgID                         uuid.UUID       `json:"org_id"`
	Name                          string          `json:"name"`
	ManagementKind                management.Kind `json:"-"`
	Description                   string          `json:"description"`
	Provider                      string          `json:"provider"`
	DefaultMachineCPU             *int            `json:"default_machine_cpu"`
	DefaultMachineMemoryMB        *int            `json:"default_machine_memory_mb"`
	DefaultMachineEnv             json.RawMessage `json:"default_machine_env"`
	DefaultMachineSecretEnv       json.RawMessage `json:"default_machine_secret_env"`
	DefaultMachineProviderOptions json.RawMessage `json:"default_machine_provider_options"`
	DefaultCwd                    string          `json:"default_cwd"`
	ProviderConfig                json.RawMessage `json:"-"`
	ProviderAuthSecretID          uuid.UUID       `json:"provider_auth_secret_id,omitempty"`
	ProviderAuthEnvVar            string          `json:"-"`
	RuntimeProtectionEnabled      bool            `json:"runtime_protection_enabled"`
	MaxTotalMachines              int32           `json:"max_total_machines"`
	MaxTotalCPU                   *int            `json:"max_total_cpu"`
	MaxTotalMemoryMB              *int            `json:"max_total_memory_mb"`
	MinMachineCPU                 *int            `json:"min_machine_cpu"`
	MinMachineMemoryMB            *int            `json:"min_machine_memory_mb"`
	MaxMachineCPU                 *int            `json:"max_machine_cpu"`
	MaxMachineMemoryMB            *int            `json:"max_machine_memory_mb"`
	DeleteAfterIdleMinutes        *int            `json:"delete_after_idle_minutes"`
	Metadata                      json.RawMessage `json:"metadata"`
	DeletedAt                     *time.Time      `json:"deleted_at,omitempty"`
	CreatedAt                     time.Time       `json:"created_at"`
	UpdatedAt                     time.Time       `json:"updated_at"`
	Created                       bool            `json:"-"`
}

func (record MachinePoolRecord) ProviderPolicy() (MachinePoolProviderPolicy, error) {
	defaults, err := MachineProvisioningFromDefaults(
		record.DefaultMachineCPU,
		record.DefaultMachineMemoryMB,
		record.DefaultMachineProviderOptions,
	)
	if err != nil {
		return MachinePoolProviderPolicy{}, err
	}
	return MachinePoolProviderPolicy{
		DefaultProvisioning: defaults,
		ResourceLimits: MachineResourceLimits{
			MaxTotalCPU:        record.MaxTotalCPU,
			MaxTotalMemoryMB:   record.MaxTotalMemoryMB,
			MinMachineCPU:      record.MinMachineCPU,
			MinMachineMemoryMB: record.MinMachineMemoryMB,
			MaxMachineCPU:      record.MaxMachineCPU,
			MaxMachineMemoryMB: record.MaxMachineMemoryMB,
		},
		ProviderConfig:           record.ProviderConfig,
		RuntimeProtectionEnabled: record.RuntimeProtectionEnabled,
	}, nil
}

type CreateMachinePoolInput struct {
	OrgID                         uuid.UUID
	Name                          string
	ManagementKind                management.Kind
	Description                   string
	Provider                      string
	DefaultMachineCPU             *int
	DefaultMachineMemoryMB        *int
	DefaultMachineEnv             json.RawMessage
	DefaultMachineSecretEnv       json.RawMessage
	DefaultMachineProviderOptions json.RawMessage
	DefaultCwd                    string
	ProviderConfig                json.RawMessage
	ProviderAuthSecretID          uuid.UUID
	ProviderAuthEnvVar            string
	RuntimeProtectionEnabled      bool
	MaxTotalMachines              int32
	MaxTotalCPU                   *int
	MaxTotalMemoryMB              *int
	MinMachineCPU                 *int
	MinMachineMemoryMB            *int
	MaxMachineCPU                 *int
	MaxMachineMemoryMB            *int
	DeleteAfterIdleMinutes        *int
	Metadata                      resourcemeta.Metadata
}

type UpdateMachinePoolInput struct {
	OrgID                         uuid.UUID
	ID                            uuid.UUID
	Name                          *string
	Description                   *string
	DefaultMachineCPU             patch.NullableInt
	DefaultMachineMemoryMB        patch.NullableInt
	DefaultMachineEnv             json.RawMessage
	DefaultMachineSecretEnv       json.RawMessage
	DefaultMachineProviderOptions json.RawMessage
	DefaultCwd                    *string
	ProviderConfig                json.RawMessage
	ProviderAuthSecretID          *uuid.UUID
	RuntimeProtectionEnabled      *bool
	MaxTotalMachines              *int32
	MaxTotalCPU                   patch.NullableInt
	MaxTotalMemoryMB              patch.NullableInt
	MinMachineCPU                 patch.NullableInt
	MinMachineMemoryMB            patch.NullableInt
	MaxMachineCPU                 patch.NullableInt
	MaxMachineMemoryMB            patch.NullableInt
	DeleteAfterIdleMinutes        patch.NullableInt
	Metadata                      resourcemeta.Metadata
}

type DefaultMachinePoolTemplate struct {
	Name                          string                `json:"name"`
	Description                   string                `json:"description"`
	Provider                      string                `json:"provider"`
	DefaultMachineCPU             *int                  `json:"default_machine_cpu"`
	DefaultMachineMemoryMB        *int                  `json:"default_machine_memory_mb"`
	DefaultMachineEnv             json.RawMessage       `json:"default_machine_env"`
	DefaultMachineSecretEnv       json.RawMessage       `json:"default_machine_secret_env"`
	DefaultMachineProviderOptions json.RawMessage       `json:"default_machine_provider_options"`
	DefaultCwd                    string                `json:"default_cwd"`
	ProviderConfig                json.RawMessage       `json:"provider_config"`
	ProviderAuthEnvVar            string                `json:"provider_auth_env_var"`
	RuntimeProtectionEnabled      bool                  `json:"runtime_protection_enabled"`
	MaxTotalMachines              int32                 `json:"max_total_machines"`
	MaxTotalCPU                   *int                  `json:"max_total_cpu"`
	MaxTotalMemoryMB              *int                  `json:"max_total_memory_mb"`
	MinMachineCPU                 *int                  `json:"min_machine_cpu"`
	MinMachineMemoryMB            *int                  `json:"min_machine_memory_mb"`
	MaxMachineCPU                 *int                  `json:"max_machine_cpu"`
	MaxMachineMemoryMB            *int                  `json:"max_machine_memory_mb"`
	DeleteAfterIdleMinutes        *int                  `json:"delete_after_idle_minutes"`
	Metadata                      resourcemeta.Metadata `json:"metadata"`
}

const poolMachineDisplayNamePrefix = "Instance of "

func poolMachineDisplayName(poolName string) string {
	maxPoolNameCodePoints := resourcename.MaxCodePoints - len([]rune(poolMachineDisplayNamePrefix))
	poolNameCodePoints := []rune(poolName)
	if len(poolNameCodePoints) > maxPoolNameCodePoints {
		poolNameCodePoints = poolNameCodePoints[:maxPoolNameCodePoints]
		poolNameCodePoints = []rune(strings.TrimRight(string(poolNameCodePoints), " "))
	}
	return poolMachineDisplayNamePrefix + string(poolNameCodePoints)
}

func (defaultPoolTemplate DefaultMachinePoolTemplate) createInput(orgID uuid.UUID) CreateMachinePoolInput {
	return CreateMachinePoolInput{
		OrgID:                         orgID,
		Name:                          defaultPoolTemplate.Name,
		ManagementKind:                management.Cluster,
		Description:                   defaultPoolTemplate.Description,
		Provider:                      defaultPoolTemplate.Provider,
		DefaultMachineCPU:             defaultPoolTemplate.DefaultMachineCPU,
		DefaultMachineMemoryMB:        defaultPoolTemplate.DefaultMachineMemoryMB,
		DefaultMachineEnv:             defaultPoolTemplate.DefaultMachineEnv,
		DefaultMachineSecretEnv:       defaultPoolTemplate.DefaultMachineSecretEnv,
		DefaultMachineProviderOptions: defaultPoolTemplate.DefaultMachineProviderOptions,
		DefaultCwd:                    defaultPoolTemplate.DefaultCwd,
		ProviderConfig:                defaultPoolTemplate.ProviderConfig,
		ProviderAuthEnvVar:            defaultPoolTemplate.ProviderAuthEnvVar,
		RuntimeProtectionEnabled:      defaultPoolTemplate.RuntimeProtectionEnabled,
		MaxTotalMachines:              defaultPoolTemplate.MaxTotalMachines,
		MaxTotalCPU:                   defaultPoolTemplate.MaxTotalCPU,
		MaxTotalMemoryMB:              defaultPoolTemplate.MaxTotalMemoryMB,
		MinMachineCPU:                 defaultPoolTemplate.MinMachineCPU,
		MinMachineMemoryMB:            defaultPoolTemplate.MinMachineMemoryMB,
		MaxMachineCPU:                 defaultPoolTemplate.MaxMachineCPU,
		MaxMachineMemoryMB:            defaultPoolTemplate.MaxMachineMemoryMB,
		DeleteAfterIdleMinutes:        defaultPoolTemplate.DeleteAfterIdleMinutes,
		Metadata:                      defaultPoolTemplate.Metadata,
	}
}

func ValidateDefaultMachinePoolTemplate(
	defaultPoolTemplate DefaultMachinePoolTemplate,
	machinePoolProviders MachinePoolProviders,
) error {
	input := defaultPoolTemplate.createInput(uuid.Nil)
	canonicalName, err := resourcename.CanonicalizeRequired("machine pool name", input.Name)
	if err != nil {
		return err
	}
	input.Name = canonicalName
	defaults, err := prepareMachinePoolConfigInput(&input)
	if err != nil {
		return err
	}
	secretIDs, err := providerConfigProxySecretIDs(input.ProviderConfig)
	if err != nil {
		return err
	}
	if len(secretIDs) > 0 {
		return errors.New("default machine pool templates cannot use password_secret_id in provider_config")
	}
	return machinePoolProviders.ValidatePool(input.Provider, MachinePoolProviderPolicy{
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
	})
}

func (s *Store) ValidateDefaultMachinePoolTemplate(template DefaultMachinePoolTemplate) error {
	return ValidateDefaultMachinePoolTemplate(template, s.machinePoolProviders)
}

func (s *Store) CreateMachinePool(
	ctx context.Context,
	input CreateMachinePoolInput,
) (MachinePoolRecord, error) {
	if input.ManagementKind == management.Cluster {
		return MachinePoolRecord{}, storeerr.InvalidRequest(errors.New("cluster-managed machine pools are reserved"))
	}
	poolDefaults, err := prepareMachinePoolCreateInput(&input)
	if err != nil {
		return MachinePoolRecord{}, storeerr.InvalidRequest(err)
	}
	if err := s.validatePoolDefaultsTx(ctx, s.q, input, poolDefaults); err != nil {
		return MachinePoolRecord{}, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return MachinePoolRecord{}, fmt.Errorf("begin create machine pool: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := dbsqlc.New(tx)
	if err := lifecyclelock.EnterActiveOrganization(ctx, tx, input.OrgID); err != nil {
		return MachinePoolRecord{}, err
	}
	if err := validateMachinePoolSecret(
		ctx, tx, input.OrgID, input.ProviderAuthSecretID, "provider auth secret",
	); err != nil {
		return MachinePoolRecord{}, err
	}
	if err := validateMachinePoolProxySecrets(ctx, tx, input.OrgID, input.ProviderConfig); err != nil {
		return MachinePoolRecord{}, err
	}
	record, err := insertMachinePool(ctx, qtx, input)
	if err == nil {
		if err := lockResourceCreation(ctx, qtx, resourceMachinePools, input.OrgID.String()); err != nil {
			return MachinePoolRecord{}, err
		}
		limits, err := resolveResourceLimits(ctx, qtx, input.OrgID)
		if err != nil {
			return MachinePoolRecord{}, err
		}
		poolCount, err := qtx.CountActiveTenantMachinePoolsForOrg(
			ctx,
			dbsqlc.CountActiveTenantMachinePoolsForOrgParams{OrgID: input.OrgID},
		)
		if err != nil {
			return MachinePoolRecord{}, fmt.Errorf("count active tenant machine pools: %w", err)
		}
		if poolCount > limits.MaxActiveTenantMachinePoolsPerOrg {
			return MachinePoolRecord{}, resourceguard.LimitExceeded(
				"active machine pools",
				limits.MaxActiveTenantMachinePoolsPerOrg,
			)
		}
		if err := tx.Commit(ctx); err != nil {
			return MachinePoolRecord{}, fmt.Errorf("commit create machine pool: %w", err)
		}
		return record, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		if storeutil.IsUniqueViolation(err) {
			return MachinePoolRecord{}, storeerr.ErrIdempotencyConflict
		}
		return MachinePoolRecord{}, fmt.Errorf("insert machine pool: %w", err)
	}
	row, err := qtx.GetMachinePoolByName(
		ctx,
		dbsqlc.GetMachinePoolByNameParams{OrgID: input.OrgID, Name: input.Name},
	)
	if err != nil {
		return MachinePoolRecord{}, fmt.Errorf("get machine pool by name: %w", err)
	}
	record = machinePoolRecordFromSQLC(row)
	if record.DeletedAt != nil {
		return MachinePoolRecord{}, storeerr.ErrIdempotencyConflict
	}
	if !sameMachinePoolIntent(record, input) {
		return MachinePoolRecord{}, storeerr.ErrIdempotencyConflict
	}
	if err := tx.Commit(ctx); err != nil {
		return MachinePoolRecord{}, fmt.Errorf("commit replay create machine pool: %w", err)
	}
	return record, nil
}

func sameMachinePoolIntent(record MachinePoolRecord, input CreateMachinePoolInput) bool {
	return record.Name == input.Name &&
		record.ManagementKind == input.ManagementKind &&
		record.Description == input.Description &&
		record.Provider == input.Provider &&
		storeutil.SameIntPtr(record.DefaultMachineCPU, input.DefaultMachineCPU) &&
		storeutil.SameIntPtr(record.DefaultMachineMemoryMB, input.DefaultMachineMemoryMB) &&
		sameJSON(record.DefaultMachineEnv, input.DefaultMachineEnv) &&
		sameJSON(record.DefaultMachineSecretEnv, input.DefaultMachineSecretEnv) &&
		sameJSON(record.DefaultMachineProviderOptions, input.DefaultMachineProviderOptions) &&
		record.DefaultCwd == input.DefaultCwd &&
		sameJSON(record.ProviderConfig, input.ProviderConfig) &&
		record.ProviderAuthSecretID == input.ProviderAuthSecretID &&
		record.ProviderAuthEnvVar == input.ProviderAuthEnvVar &&
		record.RuntimeProtectionEnabled == input.RuntimeProtectionEnabled &&
		record.MaxTotalMachines == input.MaxTotalMachines &&
		storeutil.SameIntPtr(record.MaxTotalCPU, input.MaxTotalCPU) &&
		storeutil.SameIntPtr(record.MaxTotalMemoryMB, input.MaxTotalMemoryMB) &&
		storeutil.SameIntPtr(record.MinMachineCPU, input.MinMachineCPU) &&
		storeutil.SameIntPtr(record.MinMachineMemoryMB, input.MinMachineMemoryMB) &&
		storeutil.SameIntPtr(record.MaxMachineCPU, input.MaxMachineCPU) &&
		storeutil.SameIntPtr(record.MaxMachineMemoryMB, input.MaxMachineMemoryMB) &&
		storeutil.SameIntPtr(record.DeleteAfterIdleMinutes, input.DeleteAfterIdleMinutes) &&
		sameMetadata(record.Metadata, input.Metadata)
}

func prepareMachinePoolCreateInput(
	input *CreateMachinePoolInput,
) (machinePoolDefaults, error) {
	if input.ManagementKind == "" {
		input.ManagementKind = management.Tenant
	}
	if input.OrgID == uuid.Nil || input.Name == "" || input.Provider == "" {
		return machinePoolDefaults{}, errors.New("org, name, and provider are required")
	}
	normalizedName, err := resourcename.CanonicalizeRequired("machine pool name", input.Name)
	if err != nil {
		return machinePoolDefaults{}, err
	}
	input.Name = normalizedName
	switch input.ManagementKind {
	case management.Tenant:
	case management.Cluster:
	default:
		return machinePoolDefaults{}, errors.New("machine pool management kind is invalid")
	}
	return prepareMachinePoolConfigInput(input)
}

func prepareMachinePoolConfigInput(
	input *CreateMachinePoolInput,
) (machinePoolDefaults, error) {
	if input.MaxTotalMachines < 0 {
		return machinePoolDefaults{}, errors.New("max_total_machines cannot be negative")
	}
	if input.MaxTotalCPU != nil && (*input.MaxTotalCPU < 0 || *input.MaxTotalCPU > math.MaxInt32) {
		return machinePoolDefaults{}, fmt.Errorf(
			"max_total_cpu must be between 0 and %d",
			math.MaxInt32,
		)
	}
	if input.MaxTotalMemoryMB != nil && (*input.MaxTotalMemoryMB < 0 || *input.MaxTotalMemoryMB > math.MaxInt32) {
		return machinePoolDefaults{}, fmt.Errorf(
			"max_total_memory_mb must be between 0 and %d when set",
			math.MaxInt32,
		)
	}
	if input.MinMachineCPU != nil && (*input.MinMachineCPU < 0 || *input.MinMachineCPU > math.MaxInt32) {
		return machinePoolDefaults{}, fmt.Errorf(
			"min_machine_cpu must be between 0 and %d",
			math.MaxInt32,
		)
	}
	if input.MinMachineMemoryMB != nil &&
		(*input.MinMachineMemoryMB < 0 || *input.MinMachineMemoryMB > math.MaxInt32) {
		return machinePoolDefaults{}, fmt.Errorf(
			"min_machine_memory_mb must be between 0 and %d",
			math.MaxInt32,
		)
	}
	if input.MaxMachineCPU != nil && (*input.MaxMachineCPU <= 0 || *input.MaxMachineCPU > math.MaxInt32) {
		return machinePoolDefaults{}, fmt.Errorf(
			"max_machine_cpu must be between 1 and %d",
			math.MaxInt32,
		)
	}
	if input.MaxMachineMemoryMB != nil && (*input.MaxMachineMemoryMB <= 0 || *input.MaxMachineMemoryMB > math.MaxInt32) {
		return machinePoolDefaults{}, fmt.Errorf(
			"max_machine_memory_mb must be between 1 and %d when set",
			math.MaxInt32,
		)
	}
	if input.DeleteAfterIdleMinutes != nil &&
		(*input.DeleteAfterIdleMinutes < 5 || *input.DeleteAfterIdleMinutes > math.MaxInt32) {
		return machinePoolDefaults{}, fmt.Errorf(
			"delete_after_idle_minutes must be between 5 and %d when set",
			math.MaxInt32,
		)
	}
	if input.MinMachineCPU != nil && input.MaxMachineCPU != nil && *input.MinMachineCPU > *input.MaxMachineCPU {
		return machinePoolDefaults{}, errors.New("min_machine_cpu cannot exceed max_machine_cpu")
	}
	if input.MinMachineMemoryMB != nil && input.MaxMachineMemoryMB != nil &&
		*input.MinMachineMemoryMB > *input.MaxMachineMemoryMB {
		return machinePoolDefaults{}, errors.New("min_machine_memory_mb cannot exceed max_machine_memory_mb")
	}
	if err := validateMachineCwdLength("default_cwd", input.DefaultCwd); err != nil {
		return machinePoolDefaults{}, err
	}
	if strings.ContainsRune(input.DefaultCwd, 0) {
		return machinePoolDefaults{}, errors.New("default_cwd cannot contain NUL")
	}
	input.ProviderAuthEnvVar = strings.TrimSpace(input.ProviderAuthEnvVar)
	switch input.ManagementKind {
	case management.Tenant:
		if input.ProviderAuthSecretID == uuid.Nil {
			return machinePoolDefaults{}, errors.New("provider_auth_secret_id is required")
		}
		if input.ProviderAuthEnvVar != "" {
			return machinePoolDefaults{}, errors.New(
				"provider_auth_env_var is only valid for cluster-managed machine pools",
			)
		}
	case management.Cluster:
		if input.ProviderAuthSecretID != uuid.Nil {
			return machinePoolDefaults{}, errors.New(
				"provider_auth_secret_id is only valid for tenant-managed machine pools",
			)
		}
		if input.ProviderAuthEnvVar == "" {
			return machinePoolDefaults{}, errors.New("provider_auth_env_var is required")
		}
	}
	if len(input.DefaultMachineProviderOptions) == 0 || string(input.DefaultMachineProviderOptions) == "null" {
		return machinePoolDefaults{}, errors.New(
			"machine pool default_machine fields requires provider_options",
		)
	}
	poolProvisioning, err := MachineProvisioningFromDefaults(
		input.DefaultMachineCPU,
		input.DefaultMachineMemoryMB,
		input.DefaultMachineProviderOptions,
	)
	if err != nil {
		return machinePoolDefaults{}, fmt.Errorf("machine pool default_machine fields %w", err)
	}
	poolEnvironment, err := MachineEnvironmentFromColumns(
		input.DefaultMachineEnv,
		input.DefaultMachineSecretEnv,
	)
	if err != nil {
		return machinePoolDefaults{}, fmt.Errorf("machine pool default_machine fields %w", err)
	}
	provisioningColumns, err := machineProvisioningToColumns(poolProvisioning)
	if err != nil {
		return machinePoolDefaults{}, fmt.Errorf("machine pool default_machine fields: %w", err)
	}
	env, secretEnv, err := machineEnvironmentToColumns(poolEnvironment)
	if err != nil {
		return machinePoolDefaults{}, fmt.Errorf("machine pool default_machine fields: %w", err)
	}
	input.DefaultMachineCPU = storeutil.IntPtr(provisioningColumns.CPU)
	input.DefaultMachineMemoryMB = storeutil.IntPtr(provisioningColumns.MemoryMB)
	input.DefaultMachineEnv = env
	input.DefaultMachineSecretEnv = secretEnv
	input.DefaultMachineProviderOptions = provisioningColumns.ProviderOptions
	poolMachineResources, err := resourcesFromMachineProvisioning(poolProvisioning)
	if err != nil {
		return machinePoolDefaults{}, fmt.Errorf("machine pool default_machine fields: %w", err)
	}
	if err := validateMachineResourcesWithinPerMachineLimits(poolMachineResources, MachineResourceLimits{
		MinMachineCPU:      input.MinMachineCPU,
		MinMachineMemoryMB: input.MinMachineMemoryMB,
		MaxMachineCPU:      input.MaxMachineCPU,
		MaxMachineMemoryMB: input.MaxMachineMemoryMB,
	}); err != nil {
		return machinePoolDefaults{}, fmt.Errorf("machine pool default_machine fields %w", err)
	}
	input.ProviderConfig = normalizedJSON(input.ProviderConfig)
	return machinePoolDefaults{Provisioning: poolProvisioning, Environment: poolEnvironment}, nil
}

func validateMachinePoolSecret(
	ctx context.Context,
	tx dbsqlc.DBTX,
	orgID, secretID uuid.UUID,
	label string,
) error {
	credential, err := secretops.LockReference(ctx, tx, orgID, secretID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("machine pool %s does not exist: %w", label, storeerr.ErrNotFound)
	}
	if err != nil {
		return err
	}
	if credential.OwnerKind != secretstore.SecretOwnerOrg {
		return fmt.Errorf("machine pool %s must be org-owned: %w", label, storeerr.ErrNotFound)
	}
	if credential.ManagementKind != management.Tenant {
		return fmt.Errorf("machine pool %s must be tenant-managed: %w", label, storeerr.ErrNotFound)
	}
	if credential.Kind != secretstore.SecretKindGeneric {
		return fmt.Errorf(
			"machine pool %s kind %q does not match required kind %q: %w",
			label,
			credential.Kind,
			secretstore.SecretKindGeneric,
			storeerr.ErrInvalidSecretRequest,
		)
	}
	return nil
}

func validateMachinePoolProxySecrets(
	ctx context.Context,
	tx dbsqlc.DBTX,
	orgID uuid.UUID,
	providerConfig json.RawMessage,
) error {
	secretIDs, err := providerConfigProxySecretIDs(providerConfig)
	if err != nil {
		return err
	}
	for _, secretID := range secretIDs {
		if err := validateMachinePoolSecret(ctx, tx, orgID, secretID, "proxy password secret"); err != nil {
			return err
		}
	}
	return nil
}

func providerConfigProxySecretIDs(providerConfig json.RawMessage) ([]uuid.UUID, error) {
	var sections map[string]json.RawMessage
	if err := json.Unmarshal(providerConfig, &sections); err != nil {
		return nil, storeerr.InvalidRequest(fmt.Errorf("provider_config must be a JSON object: %w", err))
	}
	invalid := storeerr.InvalidRequest(errors.New("provider_config password_secret_id must be a secret ID"))
	var secretIDs []uuid.UUID
	for _, section := range sections {
		var fields map[string]json.RawMessage
		if json.Unmarshal(section, &fields) != nil {
			continue
		}
		for key, value := range fields {
			if !strings.EqualFold(key, "password_secret_id") {
				continue
			}
			if key != "password_secret_id" {
				return nil, storeerr.InvalidRequest(errors.New("provider_config must spell password_secret_id in lowercase"))
			}
			var publicSecretID string
			if json.Unmarshal(value, &publicSecretID) != nil {
				return nil, invalid
			}
			if publicSecretID == "" {
				continue
			}
			secretID, err := publicid.Decode(publicid.KindSecret, publicSecretID)
			if err != nil {
				return nil, invalid
			}
			secretIDs = append(secretIDs, secretID)
		}
	}
	return secretIDs, nil
}

func insertMachinePool(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	input CreateMachinePoolInput,
) (MachinePoolRecord, error) {
	if err := input.Metadata.ValidateWithReservedKey(machineObservedPlatformKey); err != nil {
		return MachinePoolRecord{}, fmt.Errorf("machine pool metadata: %w", err)
	}
	metadata, err := input.Metadata.JSON()
	if err != nil {
		return MachinePoolRecord{}, err
	}
	row, err := qtx.InsertMachinePool(ctx, dbsqlc.InsertMachinePoolParams{
		OrgID:                         input.OrgID,
		Name:                          input.Name,
		ManagementKind:                string(input.ManagementKind),
		Description:                   input.Description,
		Provider:                      input.Provider,
		DefaultMachineCpu:             storeutil.Int32Ptr(input.DefaultMachineCPU),
		DefaultMachineMemoryMb:        storeutil.Int32Ptr(input.DefaultMachineMemoryMB),
		DefaultMachineEnv:             input.DefaultMachineEnv,
		DefaultMachineSecretEnv:       input.DefaultMachineSecretEnv,
		DefaultMachineProviderOptions: input.DefaultMachineProviderOptions,
		DefaultCwd:                    input.DefaultCwd,
		ProviderConfig:                input.ProviderConfig,
		ProviderAuthSecretID:          storeutil.IDFromNil(input.ProviderAuthSecretID),
		ProviderAuthEnvVar:            input.ProviderAuthEnvVar,
		RuntimeProtectionEnabled:      input.RuntimeProtectionEnabled,
		MaxTotalMachines:              input.MaxTotalMachines,
		MaxTotalCpu:                   storeutil.Int32Ptr(input.MaxTotalCPU),
		MaxTotalMemoryMb:              storeutil.Int32Ptr(input.MaxTotalMemoryMB),
		MinMachineCpu:                 storeutil.Int32Ptr(input.MinMachineCPU),
		MinMachineMemoryMb:            storeutil.Int32Ptr(input.MinMachineMemoryMB),
		MaxMachineCpu:                 storeutil.Int32Ptr(input.MaxMachineCPU),
		MaxMachineMemoryMb:            storeutil.Int32Ptr(input.MaxMachineMemoryMB),
		DeleteAfterIdleMinutes:        storeutil.Int32Ptr(input.DeleteAfterIdleMinutes),
		Metadata:                      metadata,
	})
	if err != nil {
		return MachinePoolRecord{}, err
	}
	record := machinePoolRecordFromSQLC(row)
	record.Created = true
	return record, nil
}

func (s *Store) UpdateMachinePool(
	ctx context.Context,
	input UpdateMachinePoolInput,
) (MachinePoolRecord, error) {
	if input.OrgID == uuid.Nil || input.ID == uuid.Nil {
		return MachinePoolRecord{}, errors.New("org and machine pool are required")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return MachinePoolRecord{}, fmt.Errorf("begin update machine pool: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := dbsqlc.New(tx)
	if err := lifecyclelock.EnterActiveOrganization(ctx, tx, input.OrgID); err != nil {
		return MachinePoolRecord{}, err
	}
	if err := lifecyclelock.Pools(
		ctx,
		tx,
		[]lifecyclelock.PoolRef{{OrgID: input.OrgID, PoolID: input.ID}},
	); err != nil {
		return MachinePoolRecord{}, err
	}
	locked, err := qtx.GetMachinePool(
		ctx,
		dbsqlc.GetMachinePoolParams{OrgID: input.OrgID, ID: input.ID},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return MachinePoolRecord{}, storeerr.ErrNotFound
	}
	if err != nil {
		return MachinePoolRecord{}, fmt.Errorf("load machine pool for update: %w", err)
	}
	if management.Kind(locked.ManagementKind) == management.Cluster {
		if err := validateClusterMachinePoolUpdate(input); err != nil {
			return MachinePoolRecord{}, err
		}
	}
	lockedMetadata, err := resourcemeta.FromJSON(locked.Metadata)
	if err != nil {
		return MachinePoolRecord{}, fmt.Errorf("decode machine pool metadata: %w", err)
	}
	merged := CreateMachinePoolInput{
		OrgID:                         input.OrgID,
		Name:                          locked.Name,
		ManagementKind:                management.Kind(locked.ManagementKind),
		Description:                   locked.Description,
		Provider:                      locked.Provider,
		DefaultMachineCPU:             storeutil.IntPtr(locked.DefaultMachineCpu),
		DefaultMachineMemoryMB:        storeutil.IntPtr(locked.DefaultMachineMemoryMb),
		DefaultMachineEnv:             locked.DefaultMachineEnv,
		DefaultMachineSecretEnv:       locked.DefaultMachineSecretEnv,
		DefaultMachineProviderOptions: locked.DefaultMachineProviderOptions,
		DefaultCwd:                    locked.DefaultCwd,
		ProviderConfig:                locked.ProviderConfig,
		ProviderAuthSecretID:          storeutil.IDFromPtr(locked.ProviderAuthSecretID),
		ProviderAuthEnvVar:            locked.ProviderAuthEnvVar,
		RuntimeProtectionEnabled:      locked.RuntimeProtectionEnabled,
		MaxTotalMachines:              locked.MaxTotalMachines,
		MaxTotalCPU:                   storeutil.IntPtr(locked.MaxTotalCpu),
		MaxTotalMemoryMB:              storeutil.IntPtr(locked.MaxTotalMemoryMb),
		MinMachineCPU:                 storeutil.IntPtr(locked.MinMachineCpu),
		MinMachineMemoryMB:            storeutil.IntPtr(locked.MinMachineMemoryMb),
		MaxMachineCPU:                 storeutil.IntPtr(locked.MaxMachineCpu),
		MaxMachineMemoryMB:            storeutil.IntPtr(locked.MaxMachineMemoryMb),
		DeleteAfterIdleMinutes:        storeutil.IntPtr(locked.DeleteAfterIdleMinutes),
		Metadata:                      lockedMetadata,
	}
	if input.Name != nil {
		merged.Name = *input.Name
	}
	if input.Description != nil {
		merged.Description = *input.Description
	}
	if input.DefaultMachineCPU.Set {
		merged.DefaultMachineCPU = input.DefaultMachineCPU.Value
	}
	if input.DefaultMachineMemoryMB.Set {
		merged.DefaultMachineMemoryMB = input.DefaultMachineMemoryMB.Value
	}
	if len(input.DefaultMachineEnv) > 0 {
		merged.DefaultMachineEnv = input.DefaultMachineEnv
	}
	if len(input.DefaultMachineSecretEnv) > 0 {
		merged.DefaultMachineSecretEnv = input.DefaultMachineSecretEnv
	}
	if len(input.DefaultMachineProviderOptions) > 0 {
		merged.DefaultMachineProviderOptions = input.DefaultMachineProviderOptions
	}
	if input.DefaultCwd != nil {
		merged.DefaultCwd = *input.DefaultCwd
	}
	if len(input.ProviderConfig) > 0 {
		merged.ProviderConfig = input.ProviderConfig
	}
	if input.ProviderAuthSecretID != nil {
		merged.ProviderAuthSecretID = *input.ProviderAuthSecretID
	}
	if input.RuntimeProtectionEnabled != nil {
		merged.RuntimeProtectionEnabled = *input.RuntimeProtectionEnabled
	}
	if input.MaxTotalMachines != nil {
		merged.MaxTotalMachines = *input.MaxTotalMachines
	}
	if input.MaxTotalCPU.Set {
		merged.MaxTotalCPU = input.MaxTotalCPU.Value
	}
	if input.MaxTotalMemoryMB.Set {
		merged.MaxTotalMemoryMB = input.MaxTotalMemoryMB.Value
	}
	if input.MinMachineCPU.Set {
		merged.MinMachineCPU = input.MinMachineCPU.Value
	}
	if input.MinMachineMemoryMB.Set {
		merged.MinMachineMemoryMB = input.MinMachineMemoryMB.Value
	}
	if input.MaxMachineCPU.Set {
		merged.MaxMachineCPU = input.MaxMachineCPU.Value
	}
	if input.MaxMachineMemoryMB.Set {
		merged.MaxMachineMemoryMB = input.MaxMachineMemoryMB.Value
	}
	if input.DeleteAfterIdleMinutes.Set {
		merged.DeleteAfterIdleMinutes = input.DeleteAfterIdleMinutes.Value
	}
	if input.Metadata != nil {
		merged.Metadata = input.Metadata
	}
	normalizedName, err := resourcename.CanonicalizeRequired("machine pool name", merged.Name)
	if err != nil {
		return MachinePoolRecord{}, storeerr.InvalidRequest(err)
	}
	merged.Name = normalizedName
	poolDefaults, err := prepareMachinePoolConfigInput(&merged)
	if err != nil {
		return MachinePoolRecord{}, storeerr.InvalidRequest(err)
	}
	if merged.ManagementKind == management.Tenant {
		if err := validateMachinePoolSecret(
			ctx, tx, merged.OrgID, merged.ProviderAuthSecretID, "provider auth secret",
		); err != nil {
			return MachinePoolRecord{}, err
		}
		if err := validateMachinePoolProxySecrets(ctx, tx, merged.OrgID, merged.ProviderConfig); err != nil {
			return MachinePoolRecord{}, err
		}
	}
	if err := s.validatePoolDefaultsTx(ctx, qtx, merged, poolDefaults); err != nil {
		return MachinePoolRecord{}, err
	}
	if locked.RuntimeProtectionEnabled != merged.RuntimeProtectionEnabled {
		machineIDs, err := qtx.ListMachinePoolMachineIDsForLifecycle(
			ctx,
			dbsqlc.ListMachinePoolMachineIDsForLifecycleParams{
				OrgID:         input.OrgID,
				MachinePoolID: input.ID,
			},
		)
		if err != nil {
			return MachinePoolRecord{}, fmt.Errorf("list machine pool machines for runtime protection update: %w", err)
		}
		machineRefs := make([]lifecyclelock.MachineRef, 0, len(machineIDs))
		for _, machineID := range machineIDs {
			machineRefs = append(machineRefs, lifecyclelock.MachineRef{
				OrgID:     input.OrgID,
				MachineID: machineID,
			})
		}
		if err := lifecyclelock.Machines(ctx, tx, machineRefs); err != nil {
			return MachinePoolRecord{}, err
		}
	}
	row, err := updateMachinePoolRow(ctx, qtx, input.ID, merged)
	if err != nil {
		if storeutil.IsUniqueViolation(err) {
			return MachinePoolRecord{}, storeerr.ErrConflict
		}
		return MachinePoolRecord{}, fmt.Errorf("update machine pool: %w", err)
	}
	record := machinePoolRecordFromSQLC(row)
	if locked.RuntimeProtectionEnabled != record.RuntimeProtectionEnabled {
		if err := qtx.ClearMachinePoolRuntimeMismatch(ctx, dbsqlc.ClearMachinePoolRuntimeMismatchParams{
			OrgID:         input.OrgID,
			MachinePoolID: input.ID,
		}); err != nil {
			return MachinePoolRecord{}, fmt.Errorf("clear machine pool runtime mismatch: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return MachinePoolRecord{}, fmt.Errorf("commit update machine pool: %w", err)
	}
	return record, nil
}

func validateClusterMachinePoolUpdate(input UpdateMachinePoolInput) error {
	protectedUpdate := input.Name != nil ||
		input.Description != nil ||
		len(input.DefaultMachineProviderOptions) > 0 ||
		input.DefaultCwd != nil ||
		len(input.ProviderConfig) > 0 ||
		input.ProviderAuthSecretID != nil ||
		input.RuntimeProtectionEnabled != nil ||
		input.MaxTotalMachines != nil ||
		input.MaxTotalCPU.Set ||
		input.MaxTotalMemoryMB.Set ||
		input.Metadata != nil
	if protectedUpdate {
		return fmt.Errorf(
			"cluster-managed machine pool contains protected updates: %w",
			storeerr.ErrStateTransitionConflict,
		)
	}
	return nil
}

func updateMachinePoolRow(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	id uuid.UUID,
	input CreateMachinePoolInput,
) (dbsqlc.MachinePool, error) {
	if err := input.Metadata.ValidateWithReservedKey(machineObservedPlatformKey); err != nil {
		return dbsqlc.MachinePool{}, fmt.Errorf("machine pool metadata: %w", err)
	}
	metadata, err := input.Metadata.JSON()
	if err != nil {
		return dbsqlc.MachinePool{}, err
	}
	return qtx.UpdateMachinePool(ctx, dbsqlc.UpdateMachinePoolParams{
		OrgID:                         input.OrgID,
		ID:                            id,
		ManagementKind:                string(input.ManagementKind),
		Name:                          input.Name,
		Description:                   input.Description,
		DefaultMachineCpu:             storeutil.Int32Ptr(input.DefaultMachineCPU),
		DefaultMachineMemoryMb:        storeutil.Int32Ptr(input.DefaultMachineMemoryMB),
		DefaultMachineEnv:             input.DefaultMachineEnv,
		DefaultMachineSecretEnv:       input.DefaultMachineSecretEnv,
		DefaultMachineProviderOptions: input.DefaultMachineProviderOptions,
		DefaultCwd:                    input.DefaultCwd,
		ProviderConfig:                input.ProviderConfig,
		ProviderAuthSecretID:          storeutil.IDFromNil(input.ProviderAuthSecretID),
		RuntimeProtectionEnabled:      input.RuntimeProtectionEnabled,
		MaxTotalMachines:              input.MaxTotalMachines,
		MaxTotalCpu:                   storeutil.Int32Ptr(input.MaxTotalCPU),
		MaxTotalMemoryMb:              storeutil.Int32Ptr(input.MaxTotalMemoryMB),
		MinMachineCpu:                 storeutil.Int32Ptr(input.MinMachineCPU),
		MinMachineMemoryMb:            storeutil.Int32Ptr(input.MinMachineMemoryMB),
		MaxMachineCpu:                 storeutil.Int32Ptr(input.MaxMachineCPU),
		MaxMachineMemoryMb:            storeutil.Int32Ptr(input.MaxMachineMemoryMB),
		DeleteAfterIdleMinutes:        storeutil.Int32Ptr(input.DeleteAfterIdleMinutes),
		Metadata:                      metadata,
	})
}

func (s *Store) GetMachinePool(ctx context.Context, orgID, id uuid.UUID) (MachinePoolRecord, error) {
	row, err := s.q.GetMachinePool(ctx, dbsqlc.GetMachinePoolParams{OrgID: orgID, ID: id})
	if err != nil {
		return MachinePoolRecord{}, fmt.Errorf("get machine pool: %w", err)
	}
	return machinePoolRecordFromSQLC(row), nil
}

// GetMachinePoolUsage reports the quota-consuming machines a pool has provisioned.
func (s *Store) GetMachinePoolUsage(ctx context.Context, orgID, id uuid.UUID) (MachinePoolUsageRecord, error) {
	row, err := s.q.GetMachinePoolUsage(ctx, dbsqlc.GetMachinePoolUsageParams{OrgID: orgID, MachinePoolID: id})
	if err != nil {
		return MachinePoolUsageRecord{}, fmt.Errorf("get machine pool usage: %w", err)
	}
	return MachinePoolUsageRecord{Machines: row.ActiveMachines, CPU: row.ActiveCpu, MemoryMB: row.ActiveMemoryMb}, nil
}

func (s *Store) GetMachinePoolForLifecycle(
	ctx context.Context,
	orgID, id uuid.UUID,
) (MachinePoolRecord, error) {
	row, err := s.q.GetMachinePoolForLifecycle(
		ctx,
		dbsqlc.GetMachinePoolForLifecycleParams{OrgID: orgID, ID: id},
	)
	if err != nil {
		return MachinePoolRecord{}, fmt.Errorf("get machine pool for lifecycle: %w", err)
	}
	return machinePoolRecordFromSQLC(row), nil
}

type ListMachinePoolsInput struct {
	OrgID uuid.UUID
	Limit int
	List  listing.Options
}

type MachinePoolUsageRecord struct {
	Machines int32
	CPU      int64
	MemoryMB int64
}

type MachinePoolListRecord struct {
	MachinePoolRecord
	Usage MachinePoolUsageRecord
}

type ListMachinePoolsResult struct {
	Pools   []MachinePoolListRecord
	HasMore bool
	Next    listing.Cursor
}

func (s *Store) ListMachinePools(ctx context.Context, input ListMachinePoolsInput) (ListMachinePoolsResult, error) {
	if input.OrgID == uuid.Nil {
		return ListMachinePoolsResult{}, errors.New("org id is required")
	}
	if input.Limit <= 0 {
		return ListMachinePoolsResult{}, errors.New("limit must be positive")
	}
	input.List = listing.Normalize(input.List)
	if !listing.SortAllowed(input.List.SortField, "name", "created_at", "updated_at") {
		return ListMachinePoolsResult{}, errors.New("unsupported sort")
	}
	params := dbsqlc.ListMachinePoolsParams{
		OrgID:       input.OrgID,
		RowLimit:    int64(input.Limit) + 1,
		SortField:   input.List.SortField,
		SortDesc:    input.List.SortDesc,
		NamePattern: input.List.NamePattern,
	}
	if input.List.After.Set {
		params.CursorSet, params.CursorKey, params.CursorID = true, input.List.After.Key, input.List.After.ID
	}
	rows, err := s.q.ListMachinePools(ctx, params)
	if err != nil {
		return ListMachinePoolsResult{}, fmt.Errorf("list machine pools: %w", err)
	}
	result := ListMachinePoolsResult{}
	if len(rows) > input.Limit {
		result.HasMore = true
		rows = rows[:input.Limit]
	}
	result.Pools = make([]MachinePoolListRecord, 0, len(rows))
	for _, row := range rows {
		result.Pools = append(result.Pools, machinePoolRecordFromListSQLC(row))
		result.Next = listing.Cursor{Set: true, IsNull: row.SortIsNull, Key: row.SortKey, ID: row.ID}
	}
	return result, nil
}

func (s *Store) DeleteMachinePool(ctx context.Context, orgID, id uuid.UUID) ([]MachineRecord, error) {
	if orgID == uuid.Nil || id == uuid.Nil {
		return nil, errors.New("org and machine pool are required")
	}
	// The cluster guard is API policy, not part of the shared teardown:
	// organization deletion removes cluster-managed pools through the same
	// helper. management_kind is immutable, so this pre-check cannot race.
	pool, err := s.GetMachinePool(ctx, orgID, id)
	if err != nil {
		return nil, err
	}
	if pool.ManagementKind == management.Cluster {
		return nil, fmt.Errorf("cluster-managed machine pools cannot be deleted: %w", storeerr.ErrStateTransitionConflict)
	}
	return agentexecution.Retry(ctx,
		"delete_machine_pool",
		func(ctx context.Context) ([]MachineRecord, error) {
			return s.deleteMachinePoolOnce(ctx, orgID, id)
		})
}

func (s *Store) deleteMachinePoolOnce(ctx context.Context, orgID, id uuid.UUID) ([]MachineRecord, error) {
	unit, err := s.cell.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unit.Rollback(ctx) }()
	tx := unit.DB()

	if err := lifecyclelock.EnterActiveOrganization(ctx, tx, orgID); err != nil {
		return nil, err
	}
	machines, err := s.DeleteMachinePoolInUnit(ctx, unit, orgID, id)
	if err != nil {
		return nil, err
	}
	if err := unit.Commit(ctx, "delete machine pool"); err != nil {
		return nil, err
	}
	return machines, nil
}

func (s *Store) DeleteMachinePoolInUnit(
	ctx context.Context,
	unit *agentexecution.Unit,
	orgID, id uuid.UUID,
) ([]MachineRecord, error) {
	txNotifications := unit.Notifications()
	tx := unit.DB()
	qtx := dbsqlc.New(tx)
	if _, err := qtx.LockMachinePoolForUpdate(
		ctx,
		dbsqlc.LockMachinePoolForUpdateParams{OrgID: orgID, ID: id},
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, storeerr.ErrNotFound
		}
		return nil, fmt.Errorf("lock machine pool for delete: %w", err)
	}
	poolGrantRefs, err := qtx.ListProjectMachinePoolGrantRefsForMachinePool(
		ctx,
		dbsqlc.ListProjectMachinePoolGrantRefsForMachinePoolParams{
			OrgID:         orgID,
			MachinePoolID: id,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("list project machine pool grants for machine pool: %w", err)
	}
	grantIDs := make([]uuid.UUID, 0, len(poolGrantRefs))
	for _, grantRef := range poolGrantRefs {
		grantIDs = append(grantIDs, grantRef.ID)
	}
	if err := lifecyclelock.PoolGrants(ctx, tx, grantIDs); err != nil {
		return nil, err
	}
	machineIDs, err := qtx.ListMachinePoolMachineIDsForLifecycle(
		ctx,
		dbsqlc.ListMachinePoolMachineIDsForLifecycleParams{OrgID: orgID, MachinePoolID: id},
	)
	if err != nil {
		return nil, fmt.Errorf("list machine pool machines for lifecycle: %w", err)
	}
	machineRefs := make([]lifecyclelock.MachineRef, 0, len(machineIDs))
	for _, machineID := range machineIDs {
		machineRefs = append(machineRefs, lifecyclelock.MachineRef{OrgID: orgID, MachineID: machineID})
	}
	if err := lifecyclelock.Machines(ctx, tx, machineRefs); err != nil {
		return nil, err
	}
	agentRows, err := qtx.ListMachinePoolAgentRefsForLifecycle(
		ctx,
		dbsqlc.ListMachinePoolAgentRefsForLifecycleParams{OrgID: orgID, MachinePoolID: id},
	)
	if err != nil {
		return nil, fmt.Errorf("list machine pool agents for lifecycle: %w", err)
	}
	agentRefs := make([]lifecyclelock.AgentRef, 0, len(agentRows))
	for _, agentRow := range agentRows {
		agentRefs = append(agentRefs, lifecyclelock.AgentRef{
			ProjectID: agentRow.ProjectID,
			AgentID:   agentRow.AgentID,
		})
	}
	for _, machineID := range machineIDs {
		rows,
			err := qtx.ListMachineLifecycleTerminalAgentRefs(ctx,
			dbsqlc.ListMachineLifecycleTerminalAgentRefsParams{OrgID: orgID,
				MachineID: machineID})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			agentRefs = append(agentRefs, lifecyclelock.AgentRef{ProjectID: row.ProjectID, AgentID: row.AgentID})
		}
	}
	if err := unit.LockAgentRefs(ctx, agentRefs, nil); err != nil {
		return nil, err
	}
	if _, err := qtx.DeleteMachinePool(
		ctx,
		dbsqlc.DeleteMachinePoolParams{OrgID: orgID, ID: id},
	); err != nil {
		return nil, fmt.Errorf("delete machine pool: %w", err)
	}
	machineRows, err := qtx.MarkMachinePoolMachinesDeleting(ctx, dbsqlc.MarkMachinePoolMachinesDeletingParams{
		OrgID:                  orgID,
		MachinePoolID:          id,
		LifecycleReasonCode:    storeutil.TextFromEmpty("machine_pool_deleted"),
		LifecycleReasonMessage: "machine pool deleted",
	})
	if err != nil {
		return nil, fmt.Errorf("mark machine pool machines deleting: %w", err)
	}
	// Process completion joins the grant rows, so it runs before the deletes.
	for _, poolGrantRef := range poolGrantRefs {
		if err := completeExecutionRevokedProcessesTx(
			ctx,
			txNotifications,
			unit,
			qtx,
			executionRevokedProcessScope{
				projectID:                 poolGrantRef.ProjectID,
				projectMachinePoolGrantID: poolGrantRef.ID,
			},
			"project_machine_grant_revoked",
		); err != nil {
			return nil, fmt.Errorf("complete processes for deleted project machine pool grant: %w", err)
		}
	}
	if err := qtx.DeletePoolProjectMachineGrantsForMachinePool(
		ctx,
		dbsqlc.DeletePoolProjectMachineGrantsForMachinePoolParams{
			OrgID:         orgID,
			MachinePoolID: id,
		},
	); err != nil {
		return nil, fmt.Errorf("delete pool project machine grants for machine pool: %w", err)
	}
	if _, err := qtx.DeleteProjectMachinePoolGrantsForMachinePool(
		ctx,
		dbsqlc.DeleteProjectMachinePoolGrantsForMachinePoolParams{
			OrgID:         orgID,
			MachinePoolID: id,
		},
	); err != nil {
		return nil, fmt.Errorf("delete project machine pool grants for machine pool: %w", err)
	}
	// When no machines need provider teardown the credential is released
	// immediately; otherwise DeletePoolMachine releases it once the last
	// machine finishes.
	if err := qtx.ReleaseMachinePoolCredentialIfIdle(
		ctx,
		dbsqlc.ReleaseMachinePoolCredentialIfIdleParams{OrgID: orgID, MachinePoolID: id},
	); err != nil {
		return nil, fmt.Errorf("release machine pool credential: %w", err)
	}
	machines := make([]MachineRecord, 0, len(machineRows))
	for _, machineRow := range machineRows {
		machines = append(machines, machineRecordFromMarkMachinePoolMachinesDeletingSQLC(machineRow))
	}
	return machines, nil
}

func (s *Store) GetMachine(ctx context.Context, orgID, id uuid.UUID) (MachineRecord, error) {
	row, err := s.q.GetMachine(ctx, dbsqlc.GetMachineParams{OrgID: orgID, ID: id})
	if err != nil {
		return MachineRecord{}, fmt.Errorf("get machine: %w", err)
	}
	record := machineRecordFromGetSQLC(row)
	record.SandboxURL = row.SandboxUrl
	return record, nil
}
