package executionstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/dbsafe"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/resourcename"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/resourceguard"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

func (s *Store) CreateAgentConfig(ctx context.Context, input CreateAgentConfigInput) (AgentConfigRecord, error) {
	if input.ProjectID == uuid.Nil {
		return AgentConfigRecord{}, errors.New("project id is required")
	}
	input, err := withDefaultAgentConfigCompilation(input)
	if err != nil {
		return AgentConfigRecord{}, storeerr.InvalidRequest(err)
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return AgentConfigRecord{}, fmt.Errorf("begin create agent config: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	qtx := s.q.WithTx(tx)
	project, err := loadProjectTx(ctx, qtx, input.ProjectID)
	if err != nil {
		return AgentConfigRecord{}, err
	}
	input.OrgID = project.OrgID
	if err := lifecyclelock.EnterActiveProject(ctx, tx, project.OrgID, input.ProjectID); err != nil {
		return AgentConfigRecord{}, err
	}
	var creations []resourceguard.Creation
	record, err := insertAgentConfigTx(ctx, qtx, input, func(creation resourceguard.Creation) {
		creations = append(creations, creation)
	})
	if err != nil {
		return AgentConfigRecord{}, err
	}
	if err := resourceguard.CheckCreations(ctx, tx, creations); err != nil {
		return AgentConfigRecord{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AgentConfigRecord{}, fmt.Errorf("commit create agent config: %w", err)
	}
	return record, nil
}

type CreateAgentConfigInput struct {
	OrgID                   uuid.UUID
	ProjectID               uuid.UUID
	Source                  string
	SourceFormat            string
	SourceHash              string
	ConfiguredModelID       uuid.UUID
	CompiledDefinition      json.RawMessage
	EffectiveDefinitionHash string
}

type AgentConfigRecord struct {
	ID                      uuid.UUID       `json:"id"`
	OrgID                   uuid.UUID       `json:"org_id"`
	ProjectID               uuid.UUID       `json:"project_id"`
	Source                  string          `json:"source,omitempty"`
	SourceFormat            string          `json:"source_format,omitempty"`
	SourceHash              string          `json:"source_hash,omitempty"`
	ConfiguredModelID       uuid.UUID       `json:"configured_model_id"`
	CompiledDefinition      json.RawMessage `json:"compiled_definition"`
	EffectiveDefinitionHash string          `json:"effective_definition_hash"`
	CreatedAt               time.Time       `json:"created_at"`
	Created                 bool            `json:"-"`
}

type AgentConfigSnapshotRecord struct {
	AgentConfig        AgentConfigRecord
	InputEventSequence int64
}

func (s *Store) CaptureAgentConfigForModelContext(
	ctx context.Context,
	projectID, agentID uuid.UUID,
) (AgentConfigSnapshotRecord, error) {
	if projectID == uuid.Nil || agentID == uuid.Nil {
		return AgentConfigSnapshotRecord{}, errors.New("project and agent are required")
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return AgentConfigSnapshotRecord{}, fmt.Errorf(
			"begin capture agent config for model context: %w",
			err,
		)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := s.q.WithTx(tx)

	if _, err := qtx.LockAgentInProject(
		ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: projectID, ID: agentID},
	); errors.Is(
		err,
		pgx.ErrNoRows,
	) {
		return AgentConfigSnapshotRecord{}, storeerr.ErrNotFound
	} else if err != nil {
		return AgentConfigSnapshotRecord{}, fmt.Errorf(
			"lock agent for model context config capture: %w",
			err,
		)
	}
	snapshot, err := captureAgentConfigForModelContextTx(ctx, qtx, projectID, agentID)
	if err != nil {
		return AgentConfigSnapshotRecord{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AgentConfigSnapshotRecord{}, fmt.Errorf("commit capture agent config for model context: %w", err)
	}
	return snapshot, nil
}

func captureAgentConfigForModelContextTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	projectID, agentID uuid.UUID,
) (AgentConfigSnapshotRecord, error) {
	// The lock and the capture are deliberately separate statements. Under
	// READ COMMITTED, the second statement gets a fresh snapshot after any
	// transaction that previously held the agent lock has committed, so the
	// config pointer and event watermark are captured from the same durable
	// boundary.
	row, err := qtx.CaptureAgentConfigForModelContext(
		ctx,
		dbsqlc.CaptureAgentConfigForModelContextParams{ProjectID: projectID, AgentID: agentID},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentConfigSnapshotRecord{}, storeerr.ErrNotFound
	}
	if err != nil {
		return AgentConfigSnapshotRecord{}, fmt.Errorf(
			"capture agent config for model context: %w",
			err,
		)
	}
	return agentConfigSnapshotFromSQLC(row), nil
}

func (s *Store) CaptureAgentConfigForEventWatermark(
	ctx context.Context,
	projectID, agentID uuid.UUID,
	watermark int64,
) (AgentConfigSnapshotRecord, error) {
	if projectID == uuid.Nil || agentID == uuid.Nil || watermark <= 0 {
		return AgentConfigSnapshotRecord{}, errors.New(
			"project, agent, and positive event watermark are required",
		)
	}
	row, err := s.q.CaptureAgentConfigForEventWatermark(
		ctx,
		dbsqlc.CaptureAgentConfigForEventWatermarkParams{
			ProjectID:          projectID,
			AgentID:            agentID,
			InputEventSequence: watermark,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentConfigSnapshotRecord{}, storeerr.ErrNotFound
	}
	if err != nil {
		return AgentConfigSnapshotRecord{}, fmt.Errorf(
			"capture agent config for event watermark: %w",
			err,
		)
	}
	return agentConfigSnapshotAtWatermarkFromSQLC(row), nil
}

func (s *Store) GetAgentConfig(
	ctx context.Context,
	projectID, configID uuid.UUID,
) (AgentConfigRecord, bool, error) {
	if projectID == uuid.Nil || configID == uuid.Nil {
		return AgentConfigRecord{}, false, errors.New("project and agent config are required")
	}
	row, err := s.q.GetAgentConfig(
		ctx,
		dbsqlc.GetAgentConfigParams{ProjectID: projectID, ID: configID},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentConfigRecord{}, false, nil
	}
	if err != nil {
		return AgentConfigRecord{}, false, fmt.Errorf("load agent config: %w", err)
	}
	return agentConfigRecordFromSQLC(row), true, nil
}

// ProgramTurnConfig is what a program tool call needs to rebuild its turn: the agent's
// organization and current config, and whether the call's model context exists.
type ProgramTurnConfig struct {
	OrgID                   uuid.UUID
	AgentConfigID           uuid.UUID
	ConfigFound             bool
	CompiledDefinition      json.RawMessage
	EffectiveDefinitionHash string
	ModelCallContextFound   bool
}

// GetProgramTurnConfig reads, in one statement, the agent's current config and whether
// the model call context exists. A missing agent reports no model call context.
func (s *Store) GetProgramTurnConfig(
	ctx context.Context,
	projectID, agentID, modelCallContextID uuid.UUID,
) (ProgramTurnConfig, error) {
	if projectID == uuid.Nil || agentID == uuid.Nil || modelCallContextID == uuid.Nil {
		return ProgramTurnConfig{}, errors.New("project, agent, and model context are required")
	}
	row, err := s.q.GetProgramTurnConfig(ctx, dbsqlc.GetProgramTurnConfigParams{
		ProjectID: projectID, AgentID: agentID, ModelCallContextID: modelCallContextID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ProgramTurnConfig{}, nil
	}
	if err != nil {
		return ProgramTurnConfig{}, fmt.Errorf("load program turn config: %w", err)
	}
	return ProgramTurnConfig{
		OrgID: row.OrgID, AgentConfigID: row.CurrentConfigID, ConfigFound: row.ConfigFound,
		CompiledDefinition: row.CompiledDefinition, EffectiveDefinitionHash: row.EffectiveDefinitionHash,
		ModelCallContextFound: row.ModelCallContextFound,
	}, nil
}

func insertAgentConfigTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	input CreateAgentConfigInput,
	track func(resourceguard.Creation),
) (AgentConfigRecord, error) {
	input, err := withDefaultAgentConfigCompilation(input)
	if err != nil {
		return AgentConfigRecord{}, storeerr.InvalidRequest(err)
	}
	if input.Source != "" {
		if _, err := agentconfig.ParseSource(agentconfig.SourceFormat(input.SourceFormat), []byte(input.Source)); err != nil {
			return AgentConfigRecord{}, storeerr.InvalidRequest(err)
		}
	} else if input.SourceFormat != "" || input.SourceHash != "" {
		return AgentConfigRecord{}, storeerr.InvalidRequest(errors.New("source metadata requires source"))
	}
	if err := dbsafe.Text(input.Source); err != nil {
		return AgentConfigRecord{}, storeerr.InvalidRequest(fmt.Errorf("agent config source %w", err))
	}
	if err := dbsafe.JSONStrings(input.CompiledDefinition); err != nil {
		return AgentConfigRecord{}, storeerr.InvalidRequest(fmt.Errorf("agent config definition %w", err))
	}
	if input.ConfiguredModelID == uuid.Nil {
		return AgentConfigRecord{}, errors.New("agent config configured model is required")
	}
	if err := validateMemoryStoresTx(ctx, qtx, input.ProjectID, input.CompiledDefinition); err != nil {
		return AgentConfigRecord{}, err
	}
	if err := lockAndValidateAgentConfigModelContractTx(ctx, qtx, input); err != nil {
		return AgentConfigRecord{}, err
	}
	definition, err := upsertAgentConfigDefinitionTx(ctx, qtx, input)
	if err != nil {
		return AgentConfigRecord{}, err
	}
	if !sameAgentConfigDefinition(definition, input) {
		return AgentConfigRecord{}, fmt.Errorf(
			"agent config hash collision or canonicalization mismatch: %w",
			storeerr.ErrIdempotencyConflict,
		)
	}
	version, created, err := findOrInsertAgentConfigVersionTx(ctx, qtx, input, definition.ID)
	if err != nil {
		return AgentConfigRecord{}, err
	}
	record := AgentConfigRecord{
		ID:                      version.ID,
		OrgID:                   input.OrgID,
		ProjectID:               input.ProjectID,
		Source:                  input.Source,
		SourceFormat:            input.SourceFormat,
		SourceHash:              input.SourceHash,
		ConfiguredModelID:       definition.ConfiguredModelID,
		CompiledDefinition:      definition.CompiledDefinition,
		EffectiveDefinitionHash: definition.EffectiveDefinitionHash,
		CreatedAt:               version.CreatedAt,
		Created:                 created,
	}
	if record.Created {
		track(resourceguard.Creation{Kind: resourceguard.AgentConfigs, OrgID: input.OrgID, ProjectID: input.ProjectID})
	}
	return record, nil
}

func lockAndValidateAgentConfigModelContractTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	input CreateAgentConfigInput,
) error {
	contract, err := agentconfig.RuntimeContractFromCompiled(
		input.CompiledDefinition,
		input.EffectiveDefinitionHash,
	)
	if err != nil {
		return fmt.Errorf("validate agent config runtime contract: %w", err)
	}
	if contract.Model.ConfiguredModelID == uuid.Nil {
		return errors.New("agent config compiled model must include configured_model_id")
	}
	if contract.Model.ConfiguredModelID != input.ConfiguredModelID {
		return fmt.Errorf("compiled configured model does not match agent config row: %w", storeerr.ErrIdempotencyConflict)
	}
	effectiveModel, err := modelstore.ResolveForAgentTx(
		ctx,
		qtx,
		input.OrgID,
		input.ProjectID,
		input.ConfiguredModelID,
		contract.Model.Overrides(),
	)
	if err != nil {
		return fmt.Errorf("resolve configured model for agent config: %w", err)
	}
	if contract.RequiresModelToolSupport() && !effectiveModel.SupportsTools {
		return fmt.Errorf(
			"agent config requires tools but configured model project grant does not support tools: %w",
			storeerr.ErrInvalidModelProviderConfig,
		)
	}
	return nil
}

func upsertAgentConfigDefinitionTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	input CreateAgentConfigInput,
) (dbsqlc.AgentConfigDefinition, error) {
	row, err := qtx.UpsertAgentConfigDefinition(
		ctx,
		dbsqlc.UpsertAgentConfigDefinitionParams{
			OrgID:                   input.OrgID,
			ProjectID:               input.ProjectID,
			ConfiguredModelID:       input.ConfiguredModelID,
			CompiledDefinition:      input.CompiledDefinition,
			EffectiveDefinitionHash: input.EffectiveDefinitionHash,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		// Insert-or-select race: a concurrent transaction inserted the same hash
		// and committed after our statement snapshot was taken, so ON CONFLICT
		// DO NOTHING skipped the insert while the select branch could not see
		// the committed row. Re-select on a fresh snapshot.
		existing, selectErr := qtx.GetAgentConfigDefinitionByHash(
			ctx,
			dbsqlc.GetAgentConfigDefinitionByHashParams{
				ProjectID:               input.ProjectID,
				EffectiveDefinitionHash: input.EffectiveDefinitionHash,
			},
		)
		if selectErr != nil {
			return dbsqlc.AgentConfigDefinition{}, fmt.Errorf(
				"reload agent config definition after upsert race: %w",
				selectErr,
			)
		}
		return existing, nil
	}
	if err != nil {
		return dbsqlc.AgentConfigDefinition{}, fmt.Errorf("upsert agent config definition: %w", err)
	}
	return dbsqlc.AgentConfigDefinition(row), nil
}

// Versions have no unique key, since migrations may repoint two versions at one
// definition; the advisory lock keeps concurrent identical creates from both inserting.
func findOrInsertAgentConfigVersionTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	input CreateAgentConfigInput,
	definitionID uuid.UUID,
) (dbsqlc.FindAgentConfigVersionRow, bool, error) {
	source := storeutil.TextFromEmpty(input.Source)
	sourceFormat := storeutil.TextFromEmpty(input.SourceFormat)
	sourceHash := storeutil.TextFromEmpty(input.SourceHash)
	find := dbsqlc.FindAgentConfigVersionParams{
		ProjectID:    input.ProjectID,
		DefinitionID: definitionID,
		SourceHash:   sourceHash,
		SourceFormat: sourceFormat,
		Source:       source,
	}
	existing, err := qtx.FindAgentConfigVersion(ctx, find)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := qtx.LockAgentConfigVersionKey(ctx, dbsqlc.LockAgentConfigVersionKeyParams{
			ProjectID:    input.ProjectID,
			DefinitionID: definitionID,
			SourceHash:   sourceHash,
		}); err != nil {
			return dbsqlc.FindAgentConfigVersionRow{}, false, fmt.Errorf("lock agent config version: %w", err)
		}
		existing, err = qtx.FindAgentConfigVersion(ctx, find)
	}
	if err == nil {
		return existing, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return dbsqlc.FindAgentConfigVersionRow{}, false, fmt.Errorf("find agent config version: %w", err)
	}
	inserted, err := qtx.InsertAgentConfigVersion(ctx, dbsqlc.InsertAgentConfigVersionParams{
		OrgID:        input.OrgID,
		ProjectID:    input.ProjectID,
		DefinitionID: definitionID,
		Source:       source,
		SourceFormat: sourceFormat,
		SourceHash:   sourceHash,
	})
	if err != nil {
		return dbsqlc.FindAgentConfigVersionRow{}, false, fmt.Errorf("insert agent config version: %w", err)
	}
	return dbsqlc.FindAgentConfigVersionRow(inserted), true, nil
}

func sameAgentConfigDefinition(definition dbsqlc.AgentConfigDefinition, input CreateAgentConfigInput) bool {
	if definition.ConfiguredModelID != input.ConfiguredModelID ||
		definition.EffectiveDefinitionHash != input.EffectiveDefinitionHash {
		return false
	}
	stored, err := agentconfig.VerifiedDefinition(definition.CompiledDefinition, definition.EffectiveDefinitionHash)
	if err != nil {
		return false
	}
	incoming, err := agentconfig.VerifiedDefinition(input.CompiledDefinition, input.EffectiveDefinitionHash)
	return err == nil && bytes.Equal(stored, incoming)
}

func loadAgentConfigTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	projectID, configID uuid.UUID,
) (AgentConfigRecord, error) {
	row, err := qtx.GetAgentConfig(
		ctx,
		dbsqlc.GetAgentConfigParams{ProjectID: projectID, ID: configID},
	)
	if err != nil {
		return AgentConfigRecord{}, fmt.Errorf("load agent config: %w", err)
	}
	return agentConfigRecordFromSQLC(row), nil
}

func validateSavedAgentConfigContractTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	config AgentConfigRecord,
) error {
	if err := validateMemoryStoresTx(ctx, qtx, config.ProjectID, config.CompiledDefinition); err != nil {
		return err
	}
	return lockAndValidateAgentConfigModelContractTx(ctx, qtx, CreateAgentConfigInput{
		OrgID:                   config.OrgID,
		ProjectID:               config.ProjectID,
		ConfiguredModelID:       config.ConfiguredModelID,
		CompiledDefinition:      config.CompiledDefinition,
		EffectiveDefinitionHash: config.EffectiveDefinitionHash,
	})
}

func lockAgentConfigForUseTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	config AgentConfigRecord,
) error {
	if err := validateMemoryStoresTx(ctx, qtx, config.ProjectID, config.CompiledDefinition); err != nil {
		return err
	}
	_, err := qtx.LockConfiguredModelForUse(ctx, dbsqlc.LockConfiguredModelForUseParams{
		OrgID: config.OrgID,
		ID:    config.ConfiguredModelID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("configured model for agent config is unavailable: %w", storeerr.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("lock configured model for agent config: %w", err)
	}
	return nil
}

func (s *Store) ValidateAgentConfigAccess(
	ctx context.Context, projectID uuid.UUID, access agentconfig.AgentAccess[uuid.UUID],
) error {
	if len(access.AgentIDs) > 0 {
		rows, err := s.q.GetAgentConfigRecipientStates(ctx, dbsqlc.GetAgentConfigRecipientStatesParams{
			ProjectID: projectID, AgentIds: access.AgentIDs,
		})
		if err != nil {
			return fmt.Errorf("load agent config recipients: %w", err)
		}
		states := make(map[uuid.UUID]AgentState, len(rows))
		for _, row := range rows {
			states[row.ID] = AgentState(row.State)
		}
		for i, id := range access.AgentIDs {
			state, found := states[id]
			if !found {
				return agentconfig.NewIssue(fmt.Sprintf("/agents/agent_ids/%d", i),
					errors.New("expected a top-level agent in this project"))
			}
			if state != AgentStateActive {
				return agentconfig.NewIssue(fmt.Sprintf("/agents/agent_ids/%d", i), errors.New("agent is archived"))
			}
		}
	}
	profiles, err := s.GetAgentProfileDisplayNames(ctx, projectID, access.AgentProfileIDs)
	if err != nil {
		return err
	}
	for i, id := range access.AgentProfileIDs {
		if _, found := profiles[id]; !found {
			return agentconfig.NewIssue(fmt.Sprintf("/agents/agent_profile_ids/%d", i),
				errors.New("agent profile not found in this project"))
		}
	}
	return nil
}

func (s *Store) ValidateAgentConfigMachineSources(
	ctx context.Context,
	projectID uuid.UUID,
	compiledDefinition json.RawMessage,
	definitionHash string,
) error {
	if projectID == uuid.Nil {
		return errors.New("project id is required")
	}
	project, err := loadProjectTx(ctx, s.q, projectID)
	if err != nil {
		return err
	}
	contract, err := agentconfig.RuntimeContractFromCompiled(compiledDefinition, definitionHash)
	if err != nil {
		return err
	}
	for index, source := range contract.MachineSources {
		if err := validateRuntimeMachineSource(index, source); err != nil {
			return err
		}
		if source.MachineID != uuid.Nil {
			grant, err := s.q.GetActiveProjectMachineGrantForMachine(
				ctx,
				dbsqlc.GetActiveProjectMachineGrantForMachineParams{ProjectID: projectID, MachineID: source.MachineID},
			)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf(
						"machine_sources[%d].machine_id does not have an active project machine grant: %w",
						index,
						storeerr.ErrNotFound,
					)
				}
				return fmt.Errorf("load machine_sources[%d] machine validation context: %w", index, err)
			}
			machineEnvironment, err := MachineEnvironmentFromColumns(grant.MachineEnv, grant.MachineSecretEnv)
			if err != nil {
				return fmt.Errorf("machine_sources[%d] machine environment: %w", index, err)
			}
			_, err = resolveMachineEnvironmentTx(
				ctx,
				s.q,
				project.OrgID,
				projectID,
				machineEnvironment,
				runtimeMachineEnvironmentOverlay(source),
			)
			if err != nil {
				return fmt.Errorf("machine_sources[%d] environment: %w", index, err)
			}
			continue
		}
		if source.MachinePoolID == uuid.Nil {
			continue
		}
		poolGrant, err := s.q.GetPoolGrantConfigValidationContext(
			ctx,
			dbsqlc.GetPoolGrantConfigValidationContextParams{
				ProjectID:     projectID,
				MachinePoolID: source.MachinePoolID,
			},
		)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf(
					"machine_sources[%d].machine_pool_id does not have an active project pool grant: %w",
					index,
					storeerr.ErrNotFound,
				)
			}
			return fmt.Errorf("load machine_sources[%d] machine pool validation context: %w", index, err)
		}
		poolDefaultProvisioning, err := MachineProvisioningFromDefaults(
			storeutil.IntPtr(poolGrant.DefaultMachineCpu),
			storeutil.IntPtr(poolGrant.DefaultMachineMemoryMb),
			poolGrant.DefaultMachineProviderOptions,
		)
		if err != nil {
			return fmt.Errorf("machine pool default_machine fields: %w", err)
		}
		poolDefaultEnvironment, err := MachineEnvironmentFromColumns(
			poolGrant.DefaultMachineEnv,
			poolGrant.DefaultMachineSecretEnv,
		)
		if err != nil {
			return fmt.Errorf("machine pool default_machine fields: %w", err)
		}
		projectProvisioningOverlay, err := machineProvisioningOverlayFromColumns(
			storeutil.IntPtr(poolGrant.GrantDefaultMachineCpu),
			storeutil.IntPtr(poolGrant.GrantDefaultMachineMemoryMb),
			poolGrant.GrantDefaultMachineProviderOptionsOverlay,
		)
		if err != nil {
			return fmt.Errorf("project machine pool grant default_machine fields: %w", err)
		}
		projectEnvironmentOverlay, err := machineEnvironmentOverlayFromColumns(
			poolGrant.GrantDefaultMachineEnvOverlay,
			poolGrant.GrantDefaultMachineSecretEnvOverlay,
		)
		if err != nil {
			return fmt.Errorf("project machine pool grant default_machine fields: %w", err)
		}
		machineProvisioning, err := s.ResolveMachineProvisioning(
			poolGrant.Provider,
			MachinePoolProviderPolicy{
				DefaultProvisioning: poolDefaultProvisioning,
				ResourceLimits: MachineResourceLimits{
					MaxTotalCPU:        storeutil.IntPtr(poolGrant.PoolMaxTotalCpu),
					MaxTotalMemoryMB:   storeutil.IntPtr(poolGrant.PoolMaxTotalMemoryMb),
					MinMachineCPU:      storeutil.IntPtr(poolGrant.PoolMinMachineCpu),
					MinMachineMemoryMB: storeutil.IntPtr(poolGrant.PoolMinMachineMemoryMb),
					MaxMachineCPU:      storeutil.IntPtr(poolGrant.PoolMaxMachineCpu),
					MaxMachineMemoryMB: storeutil.IntPtr(poolGrant.PoolMaxMachineMemoryMb),
				},
				ProviderConfig: poolGrant.ProviderConfig,
			},
			projectProvisioningOverlay,
			runtimeMachineProvisioningOverlay(source),
		)
		if err != nil {
			return fmt.Errorf("machine_sources[%d] configuration: %w", index, err)
		}
		machineEnv, err := resolveMachineEnvironmentTx(
			ctx,
			s.q,
			project.OrgID,
			projectID,
			poolDefaultEnvironment,
			projectEnvironmentOverlay,
		)
		if err != nil {
			return fmt.Errorf("machine_sources[%d] environment: %w", index, err)
		}
		_, err = resolveMachineEnvironmentTx(
			ctx,
			s.q,
			project.OrgID,
			projectID,
			machineEnv,
			runtimeMachineEnvironmentOverlay(source),
		)
		if err != nil {
			return fmt.Errorf("machine_sources[%d] environment: %w", index, err)
		}
		machineResources, err := resourcesFromMachineProvisioning(machineProvisioning)
		if err != nil {
			return fmt.Errorf("machine_sources[%d] machine provisioning fields: %w", index, err)
		}
		maxMachineCPU := effectiveOptionalPoolGrantCap(poolGrant.PoolMaxMachineCpu, poolGrant.GrantMaxMachineCpu)
		maxMachineMemoryMB := effectiveOptionalPoolGrantCap(
			poolGrant.PoolMaxMachineMemoryMb,
			poolGrant.GrantMaxMachineMemoryMb,
		)
		perMachineLimits := MachineResourceLimits{
			MinMachineCPU: effectivePoolGrantMinimum(
				storeutil.IntPtr(poolGrant.PoolMinMachineCpu),
				storeutil.IntPtr(poolGrant.GrantMinMachineCpu),
			),
			MinMachineMemoryMB: effectivePoolGrantMinimum(
				storeutil.IntPtr(poolGrant.PoolMinMachineMemoryMb),
				storeutil.IntPtr(poolGrant.GrantMinMachineMemoryMb),
			),
			MaxMachineCPU:      maxMachineCPU,
			MaxMachineMemoryMB: maxMachineMemoryMB,
		}
		if err := validateMachineResourcesWithinPerMachineLimits(
			machineResources,
			perMachineLimits,
		); err != nil {
			return storeerr.InvalidRequest(fmt.Errorf("machine_sources[%d] machine provisioning fields %w", index, err))
		}
	}
	return nil
}

func (s *Store) ResolveAgentConfigMachineName(
	ctx context.Context,
	projectID uuid.UUID,
	machineName string,
) (uuid.UUID, error) {
	if projectID == uuid.Nil || machineName == "" {
		return uuid.Nil, errors.New("project and machine name are required")
	}
	normalizedName, err := resourcename.CanonicalizeRequired("machine name", machineName)
	if err != nil {
		return uuid.Nil, storeerr.InvalidRequest(err)
	}
	row, err := s.q.GetActiveProjectMachineGrantForMachineName(
		ctx,
		dbsqlc.GetActiveProjectMachineGrantForMachineNameParams{ProjectID: projectID, MachineName: normalizedName},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, storeerr.ErrNotFound
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("resolve machine name: %w", err)
	}
	return row.MachineID, nil
}

func (s *Store) ResolveAgentConfigMachinePoolName(
	ctx context.Context,
	orgID, projectID uuid.UUID,
	machinePoolName string,
) (uuid.UUID, error) {
	if orgID == uuid.Nil || projectID == uuid.Nil || machinePoolName == "" {
		return uuid.Nil, errors.New("org, project, and machine pool name are required")
	}
	machinePoolID, ok, err := resolveMachinePoolName(ctx, s.q, orgID, machinePoolName)
	if err != nil {
		return uuid.Nil, err
	}
	if !ok {
		return uuid.Nil, storeerr.ErrNotFound
	}
	if _, err := s.GetActiveProjectMachinePoolGrantForMachinePool(ctx, projectID, machinePoolID); err != nil {
		return uuid.Nil, err
	}
	return machinePoolID, nil
}

func withDefaultAgentConfigCompilation(input CreateAgentConfigInput) (CreateAgentConfigInput, error) {
	if input.Source != "" && input.SourceFormat == "" {
		input.SourceFormat = string(agentconfig.SourceFormatYAML)
	}
	if input.Source != "" && input.SourceHash == "" {
		input.SourceHash = agentConfigSourceHash(input.Source)
	}
	input.CompiledDefinition = normalizedJSON(input.CompiledDefinition)
	if input.EffectiveDefinitionHash == "" {
		canonical, err := jsoncanonical.Canonical(input.CompiledDefinition)
		if err != nil {
			return input, err
		}
		input.EffectiveDefinitionHash = agentconfig.DefinitionHash(canonical)
	}
	return input, nil
}

func agentConfigSourceHash(source string) string {
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:])
}

func (s *Store) ResolveAgentConfigProfileName(
	ctx context.Context,
	projectID uuid.UUID,
	profileName string,
) (uuid.UUID, error) {
	if projectID == uuid.Nil || profileName == "" {
		return uuid.Nil, errors.New("project and profile name are required")
	}
	normalizedName, err := resourcename.CanonicalizeRequired("agent profile name", profileName)
	if err != nil {
		return uuid.Nil, storeerr.InvalidRequest(err)
	}
	id, err := s.q.GetAgentProfileIDByName(
		ctx,
		dbsqlc.GetAgentProfileIDByNameParams{ProjectID: projectID, Name: normalizedName},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, storeerr.ErrNotFound
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("resolve agent profile name: %w", err)
	}
	return id, nil
}

func validateMemoryStoresTx(
	ctx context.Context,
	q *dbsqlc.Queries,
	projectID uuid.UUID,
	raw json.RawMessage,
) error {
	var config struct {
		Stores []agentconfig.MemoryStoreCompiled `json:"memory_stores"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return fmt.Errorf("validate memory stores: %w", err)
	}
	sort.Slice(config.Stores, func(i, j int) bool {
		return bytes.Compare(config.Stores[i].ID[:], config.Stores[j].ID[:]) < 0
	})
	for i, store := range config.Stores {
		if !store.Access.Valid() {
			return storeerr.InvalidRequest(errors.New("invalid memory store access"))
		}
		if store.ID == uuid.Nil {
			return storeerr.InvalidRequest(errors.New("invalid memory store id"))
		}
		if i > 0 && store.ID == config.Stores[i-1].ID {
			return storeerr.InvalidRequest(errors.New("duplicate memory store id"))
		}
		_, err := q.LockMemoryStoreShared(ctx, dbsqlc.LockMemoryStoreSharedParams{
			ProjectID: projectID,
			ID:        store.ID,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("memory store is unavailable: %w", storeerr.ErrNotFound)
			}
			return fmt.Errorf("validate memory stores: %w", err)
		}
	}
	return nil
}
