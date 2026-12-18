package modelstore

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/modelprice"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/resourcename"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/resourceguard"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/patch"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

func (s *Store) CreateConfiguredModel(
	ctx context.Context,
	input CreateConfiguredModelInput,
) (ConfiguredModelRecord, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("begin create configured model: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := s.q.WithTx(tx)
	record, err := s.createConfiguredModelTx(ctx, tx, qtx, input, management.Tenant)
	if err != nil {
		return ConfiguredModelRecord{}, err
	}
	if err := resourceguard.Lock(
		ctx,
		qtx,
		resourceConfiguredModels,
		input.OrgID.String()+":"+input.ModelProviderConfigID.String(),
	); err != nil {
		return ConfiguredModelRecord{}, err
	}
	limits, err := resourceguard.ResolveLimits(ctx, qtx, input.OrgID)
	if err != nil {
		return ConfiguredModelRecord{}, err
	}
	modelCount, err := qtx.CountActiveConfiguredModelsForProvider(
		ctx,
		dbsqlc.CountActiveConfiguredModelsForProviderParams{
			OrgID:                 input.OrgID,
			ModelProviderConfigID: input.ModelProviderConfigID,
		},
	)
	if err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("count active configured models: %w", err)
	}
	if modelCount > limits.MaxActiveConfiguredModelsPerProvider {
		return ConfiguredModelRecord{}, resourceguard.LimitExceeded(
			"active configured models",
			limits.MaxActiveConfiguredModelsPerProvider,
		)
	}
	if err := tx.Commit(ctx); err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("commit create configured model: %w", err)
	}
	return record, nil
}

func (s *Store) createConfiguredModelTx(
	ctx context.Context,
	tx pgx.Tx,
	qtx *dbsqlc.Queries,
	input CreateConfiguredModelInput,
	managementKind management.Kind,
) (ConfiguredModelRecord, error) {
	input = normalizeCreateConfiguredModelInput(input)
	if input.OrgID == uuid.Nil ||
		input.ModelProviderConfigID == uuid.Nil ||
		input.Name == "" ||
		input.ProviderModelSlug == "" {
		return ConfiguredModelRecord{}, errors.New(
			"org, provider config, configured model name, and provider model slug are required",
		)
	}
	normalizedName, err := resourcename.CanonicalizeRequired("configured model name", input.Name)
	if err != nil {
		return ConfiguredModelRecord{}, storeerr.InvalidRequest(err)
	}
	input.Name = normalizedName
	if err := normalizePricing(&input.Pricing); err != nil {
		return ConfiguredModelRecord{}, err
	}
	if err := management.Validate(managementKind); err != nil {
		return ConfiguredModelRecord{}, err
	}
	if err := lifecyclelock.EnterActiveOrganization(ctx, tx, input.OrgID); err != nil {
		return ConfiguredModelRecord{}, err
	}
	provider, err := qtx.LockModelProviderConfigForModelWrite(
		ctx,
		dbsqlc.LockModelProviderConfigForModelWriteParams{
			OrgID: input.OrgID,
			ID:    input.ModelProviderConfigID,
		},
	)
	if err != nil {
		return ConfiguredModelRecord{}, err
	}
	if managementKind == management.Cluster && management.Kind(provider.ManagementKind) != management.Cluster {
		return ConfiguredModelRecord{}, fmt.Errorf(
			"cluster-managed configured models require a cluster-managed provider: %w",
			storeerr.ErrStateTransitionConflict,
		)
	}
	if err := parseBedrockEndpoint(provider.BaseUrl, provider.EndpointPath).ValidateModel(
		modelprotocol.APIFormat(provider.ApiFormat), input.ProviderModelSlug); err != nil {
		return ConfiguredModelRecord{}, err
	}
	if _, err := ValidateAPIVariantOptions(input.APIVariantOptions); err != nil {
		return ConfiguredModelRecord{}, err
	}
	if err := validateTenantModelOnClusterProvider(
		managementKind,
		management.Kind(provider.ManagementKind),
		modelprotocol.APIVariant(provider.ApiVariant),
		input.ProviderModelSlug,
		input.APIVariantOptions,
	); err != nil {
		return ConfiguredModelRecord{}, err
	}
	if err := validateConfiguredModelOptions(
		modelprotocol.APIFormat(provider.ApiFormat), configuredModelOptionsFromCreate(input),
	); err != nil {
		return ConfiguredModelRecord{}, err
	}
	row, err := qtx.InsertConfiguredModel(
		ctx,
		dbsqlc.InsertConfiguredModelParams{
			OrgID:                     input.OrgID,
			ModelProviderConfigID:     input.ModelProviderConfigID,
			ManagementKind:            string(managementKind),
			Name:                      input.Name,
			ProviderModelSlug:         input.ProviderModelSlug,
			ContextWindowTokens:       int32(input.ContextWindowTokens),
			MaxOutputTokens:           storeutil.Int32Ptr(input.MaxOutputTokens),
			DefaultMaxOutputTokens:    storeutil.Int32Ptr(input.DefaultMaxOutputTokens),
			DefaultCacheRetention:     storeutil.TextFromEmpty(input.DefaultCacheRetention),
			SupportsTools:             boolPtrDefault(input.SupportsTools, true),
			SupportsReasoning:         input.SupportsReasoning,
			DefaultReasoningEffort:    input.DefaultReasoningEffort,
			SupportedReasoningEfforts: input.SupportedReasoningEfforts,
			InputModalities:           input.InputModalities,
			OutputModalities:          input.OutputModalities,
			ApiVariantOptions:         input.APIVariantOptions,
			Pricing:                   input.Pricing,
		},
	)
	if err != nil {
		if storeutil.IsUniqueViolationOnConstraint(err, "configured_models_active_name_idx") {
			return ConfiguredModelRecord{}, storeerr.Tag(storeerr.ErrConflict, fmt.Errorf(
				"a configured model named %q already exists under this provider config", input.Name,
			))
		}
		return ConfiguredModelRecord{}, fmt.Errorf("insert configured model: %w", err)
	}
	record := configuredModelRecordFromInsertSQLC(row)
	record.Pricing = input.Pricing
	return record, nil
}

func (s *Store) PatchConfiguredModel(
	ctx context.Context,
	input PatchConfiguredModelInput,
) (ConfiguredModelRecord, error) {
	if input.OrgID == uuid.Nil || input.ModelProviderConfigID == uuid.Nil || input.ID == uuid.Nil {
		return ConfiguredModelRecord{}, errors.New("org, provider config, and configured model are required")
	}
	if err := normalizePricing(&input.Pricing.Value); err != nil {
		return ConfiguredModelRecord{}, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ConfiguredModelRecord{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := s.q.WithTx(tx)
	if err := lifecyclelock.EnterActiveOrganization(ctx, tx, input.OrgID); err != nil {
		return ConfiguredModelRecord{}, err
	}
	provider, err := qtx.LockModelProviderConfigForModelWrite(ctx, dbsqlc.LockModelProviderConfigForModelWriteParams{
		OrgID: input.OrgID, ID: input.ModelProviderConfigID,
	})
	if err != nil {
		return ConfiguredModelRecord{}, err
	}
	current, err := lockConfiguredModelCurrentRevisionForMutationTx(ctx, qtx, input.OrgID, input.ID)
	if err != nil {
		return ConfiguredModelRecord{}, err
	}
	if current.ModelProviderConfigID != input.ModelProviderConfigID {
		return ConfiguredModelRecord{}, fmt.Errorf(
			"configured model not found under provider config: %w",
			storeerr.ErrNotFound,
		)
	}
	if err := management.RequireTenant(current.ManagementKind, "configured models"); err != nil {
		return ConfiguredModelRecord{}, err
	}
	update := updateConfiguredModelInputFromCurrent(current)
	applyConfiguredModelPatch(&update, input)
	update = normalizeConfiguredModelUpdate(update)
	behaviorChanged := configuredModelBehaviorChanged(current, update)
	if !behaviorChanged {
		if update.Name == "" {
			return ConfiguredModelRecord{}, errors.New("configured model name is required")
		}
		normalizedName, err := resourcename.CanonicalizeRequired("configured model name", update.Name)
		if err != nil {
			return ConfiguredModelRecord{}, storeerr.InvalidRequest(err)
		}
		update.Name = normalizedName
		record := current
		if input.Name != nil && update.Name != current.Name {
			renamed, err := renameConfiguredModelTx(ctx, qtx, update)
			if err != nil {
				return ConfiguredModelRecord{}, err
			}
			record = renamed
		}
		if err := tx.Commit(ctx); err != nil {
			return ConfiguredModelRecord{}, err
		}
		return record, nil
	}
	format := modelprotocol.APIFormat(provider.ApiFormat)
	if update.ProviderModelSlug != current.ProviderModelSlug {
		endpoint := parseBedrockEndpoint(provider.BaseUrl, provider.EndpointPath)
		if err := endpoint.ValidateModel(format, update.ProviderModelSlug); err != nil {
			return ConfiguredModelRecord{}, err
		}
	}
	if err := validateTenantModelOnClusterProvider(
		management.Tenant, management.Kind(provider.ManagementKind), modelprotocol.APIVariant(provider.ApiVariant),
		update.ProviderModelSlug, update.APIVariantOptions,
	); err != nil {
		return ConfiguredModelRecord{}, err
	}
	record, err := updateConfiguredModelTx(ctx, qtx, update, management.Tenant, format)
	if err != nil {
		return ConfiguredModelRecord{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ConfiguredModelRecord{}, err
	}
	return record, nil
}

func lockConfiguredModelCurrentRevisionForMutationTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	orgID, configuredModelID uuid.UUID,
) (ConfiguredModelRecord, error) {
	configuredModel, err := qtx.LockConfiguredModelForMutation(
		ctx,
		dbsqlc.LockConfiguredModelForMutationParams{OrgID: orgID, ID: configuredModelID},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConfiguredModelRecord{}, fmt.Errorf("configured model not found for mutation: %w", storeerr.ErrNotFound)
	}
	if err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("lock configured model for mutation: %w", err)
	}
	revisionRow, err := qtx.GetConfiguredModelRevisionForUse(
		ctx,
		dbsqlc.GetConfiguredModelRevisionForUseParams{OrgID: orgID, ID: configuredModel.CurrentRevisionID},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConfiguredModelRecord{}, fmt.Errorf(
			"configured model current revision not found for mutation: %w",
			storeerr.ErrNotFound,
		)
	}
	if err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("load configured model current revision for mutation: %w", err)
	}
	return configuredModelRecordFromLockedConfiguredModelAndRevisionSQLC(
		configuredModel,
		configuredModelRevisionRecordFromSQLC(revisionRow),
	), nil
}

func lockConfiguredModelCurrentRevisionForDeleteTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	orgID, configuredModelID uuid.UUID,
) (ConfiguredModelRecord, error) {
	configuredModel, err := qtx.LockConfiguredModelForDelete(
		ctx,
		dbsqlc.LockConfiguredModelForDeleteParams{OrgID: orgID, ID: configuredModelID},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConfiguredModelRecord{}, fmt.Errorf("configured model not found for delete: %w", storeerr.ErrNotFound)
	}
	if err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("lock configured model for delete: %w", err)
	}
	revisionRow, err := qtx.GetConfiguredModelRevisionDisplay(
		ctx,
		dbsqlc.GetConfiguredModelRevisionDisplayParams{OrgID: orgID, ID: configuredModel.CurrentRevisionID},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConfiguredModelRecord{}, fmt.Errorf(
			"configured model current revision not found for delete: %w",
			storeerr.ErrNotFound,
		)
	}
	if err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("load configured model current revision for delete: %w", err)
	}
	revision := configuredModelRevisionDisplayRecordFromSQLC(revisionRow).ConfiguredModelRevisionRecord
	return configuredModelRecordFromLockedConfiguredModelAndRevisionSQLC(configuredModel, revision), nil
}

func updateConfiguredModelTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	input configuredModelUpdate,
	managementKind management.Kind,
	format modelprotocol.APIFormat,
) (ConfiguredModelRecord, error) {
	input = normalizeConfiguredModelUpdate(input)
	if input.Name == "" {
		return ConfiguredModelRecord{}, errors.New("configured model name is required")
	}
	normalizedName, err := resourcename.CanonicalizeRequired("configured model name", input.Name)
	if err != nil {
		return ConfiguredModelRecord{}, storeerr.InvalidRequest(err)
	}
	input.Name = normalizedName
	if input.ProviderModelSlug == "" {
		return ConfiguredModelRecord{}, errors.New("provider model slug is required")
	}
	if _, err := ValidateAPIVariantOptions(input.APIVariantOptions); err != nil {
		return ConfiguredModelRecord{}, err
	}
	if err := validateConfiguredModelOptions(format, configuredModelOptionsFromUpdate(input)); err != nil {
		return ConfiguredModelRecord{}, err
	}
	row, err := qtx.UpdateConfiguredModel(
		ctx,
		dbsqlc.UpdateConfiguredModelParams{
			ManagementKind:            string(managementKind),
			OrgID:                     input.OrgID,
			ModelProviderConfigID:     input.ModelProviderConfigID,
			ID:                        input.ID,
			Name:                      input.Name,
			ProviderModelSlug:         input.ProviderModelSlug,
			ContextWindowTokens:       int32(input.ContextWindowTokens),
			MaxOutputTokens:           storeutil.Int32Ptr(input.MaxOutputTokens),
			DefaultMaxOutputTokens:    storeutil.Int32Ptr(input.DefaultMaxOutputTokens),
			DefaultCacheRetention:     storeutil.TextFromEmpty(input.DefaultCacheRetention),
			SupportsTools:             boolPtrDefault(input.SupportsTools, true),
			SupportsReasoning:         input.SupportsReasoning,
			DefaultReasoningEffort:    input.DefaultReasoningEffort,
			SupportedReasoningEfforts: input.SupportedReasoningEfforts,
			InputModalities:           input.InputModalities,
			OutputModalities:          input.OutputModalities,
			ApiVariantOptions:         input.APIVariantOptions,
			Pricing:                   input.Pricing,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConfiguredModelRecord{}, fmt.Errorf("configured model update target not found: %w", storeerr.ErrNotFound)
	}
	if storeutil.IsUniqueViolation(err) {
		return ConfiguredModelRecord{}, fmt.Errorf("configured model name already exists: %w", storeerr.ErrConflict)
	}
	if err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("update configured model: %w", err)
	}
	record := configuredModelRecordFromUpdateSQLC(row)
	record.Pricing = input.Pricing
	return record, nil
}

func renameConfiguredModelTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	input configuredModelUpdate,
) (ConfiguredModelRecord, error) {
	if input.Name == "" {
		return ConfiguredModelRecord{}, errors.New("configured model name is required")
	}
	normalizedName, err := resourcename.CanonicalizeRequired("configured model name", input.Name)
	if err != nil {
		return ConfiguredModelRecord{}, storeerr.InvalidRequest(err)
	}
	input.Name = normalizedName
	row, err := qtx.RenameConfiguredModel(
		ctx,
		dbsqlc.RenameConfiguredModelParams{
			OrgID:                 input.OrgID,
			ModelProviderConfigID: input.ModelProviderConfigID,
			ID:                    input.ID,
			Name:                  input.Name,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConfiguredModelRecord{}, fmt.Errorf("configured model rename target not found: %w", storeerr.ErrNotFound)
	}
	if storeutil.IsUniqueViolation(err) {
		return ConfiguredModelRecord{}, fmt.Errorf("configured model name already exists: %w", storeerr.ErrConflict)
	}
	if err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("rename configured model: %w", err)
	}
	return configuredModelRecordFromRenameSQLC(row), nil
}

func updateConfiguredModelInputFromCurrent(current ConfiguredModelRecord) configuredModelUpdate {
	supportsTools := current.SupportsTools
	return configuredModelUpdate{
		OrgID:                     current.OrgID,
		ModelProviderConfigID:     current.ModelProviderConfigID,
		ID:                        current.ID,
		Name:                      current.Name,
		ProviderModelSlug:         current.ProviderModelSlug,
		ContextWindowTokens:       current.ContextWindowTokens,
		MaxOutputTokens:           storeutil.ClonePtr(current.MaxOutputTokens),
		DefaultMaxOutputTokens:    storeutil.ClonePtr(current.DefaultMaxOutputTokens),
		DefaultCacheRetention:     current.DefaultCacheRetention,
		SupportsTools:             &supportsTools,
		SupportsReasoning:         current.SupportsReasoning,
		DefaultReasoningEffort:    current.DefaultReasoningEffort,
		SupportedReasoningEfforts: append([]string(nil), current.SupportedReasoningEfforts...),
		InputModalities:           append([]string(nil), current.InputModalities...),
		OutputModalities:          append([]string(nil), current.OutputModalities...),
		APIVariantOptions:         storeutil.NormalizeJSON(current.APIVariantOptions),
		Pricing:                   current.Pricing,
	}
}

func applyConfiguredModelPatch(update *configuredModelUpdate, patch PatchConfiguredModelInput) {
	if patch.Name != nil {
		update.Name = *patch.Name
	}
	if patch.ProviderModelSlug != nil {
		update.ProviderModelSlug = *patch.ProviderModelSlug
	}
	if patch.ContextWindowTokens != nil {
		update.ContextWindowTokens = *patch.ContextWindowTokens
	}
	applyNullableIntPatch(&update.MaxOutputTokens, patch.MaxOutputTokens)
	applyNullableIntPatch(&update.DefaultMaxOutputTokens, patch.DefaultMaxOutputTokens)
	if patch.DefaultCacheRetention != nil {
		update.DefaultCacheRetention = *patch.DefaultCacheRetention
	}
	if patch.SupportsTools != nil {
		supportsTools := *patch.SupportsTools
		update.SupportsTools = &supportsTools
	}
	if patch.SupportsReasoning != nil {
		update.SupportsReasoning = *patch.SupportsReasoning
	}
	if patch.DefaultReasoningEffort != nil {
		update.DefaultReasoningEffort = *patch.DefaultReasoningEffort
	}
	if patch.SupportedReasoningEfforts != nil {
		update.SupportedReasoningEfforts = append([]string(nil), (*patch.SupportedReasoningEfforts)...)
	}
	if patch.InputModalities != nil {
		update.InputModalities = append([]string(nil), (*patch.InputModalities)...)
	}
	if patch.OutputModalities != nil {
		update.OutputModalities = append([]string(nil), (*patch.OutputModalities)...)
	}
	if patch.APIVariantOptions != nil {
		update.APIVariantOptions = *patch.APIVariantOptions
	}
	if patch.Pricing.Set {
		update.Pricing = patch.Pricing.Value
	}
}

func configuredModelBehaviorChanged(current ConfiguredModelRecord, update configuredModelUpdate) bool {
	return current.ProviderModelSlug != update.ProviderModelSlug ||
		current.ContextWindowTokens != update.ContextWindowTokens ||
		!storeutil.SameIntPtr(current.MaxOutputTokens, update.MaxOutputTokens) ||
		!storeutil.SameIntPtr(current.DefaultMaxOutputTokens, update.DefaultMaxOutputTokens) ||
		current.DefaultCacheRetention != update.DefaultCacheRetention ||
		current.SupportsTools != boolPtrDefault(update.SupportsTools, true) ||
		current.SupportsReasoning != update.SupportsReasoning ||
		current.DefaultReasoningEffort != update.DefaultReasoningEffort ||
		!slices.Equal(current.SupportedReasoningEfforts, update.SupportedReasoningEfforts) ||
		!slices.Equal(current.InputModalities, update.InputModalities) ||
		!slices.Equal(current.OutputModalities, update.OutputModalities) ||
		!jsoncanonical.Equal(
			storeutil.NormalizeJSON(current.APIVariantOptions),
			storeutil.NormalizeJSON(update.APIVariantOptions),
		) ||
		!samePricing(current.Pricing, update.Pricing)
}

func samePricing(left, right *modelprice.Pricing) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func applyNullableIntPatch(target **int, value patch.NullableInt) {
	if value.Set {
		*target = storeutil.ClonePtr(value.Value)
	}
}

func (s *Store) GetConfiguredModel(ctx context.Context, orgID, id uuid.UUID) (ConfiguredModelRecord, error) {
	row, err := s.q.GetConfiguredModel(ctx, dbsqlc.GetConfiguredModelParams{OrgID: orgID, ID: id})
	if err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("get configured model: %w", err)
	}
	return configuredModelRecordFromGetSQLC(row), nil
}

func (s *Store) GetConfiguredModelDisplay(ctx context.Context, orgID, id uuid.UUID) (ConfiguredModelRecord, error) {
	row, err := s.q.GetConfiguredModelDisplay(ctx, dbsqlc.GetConfiguredModelDisplayParams{OrgID: orgID, ID: id})
	if err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("get configured model display: %w", err)
	}
	return configuredModelRecordFromDisplaySQLC(row), nil
}

func (s *Store) GetConfiguredModelByName(
	ctx context.Context,
	orgID, providerConfigID uuid.UUID,
	name string,
) (ConfiguredModelRecord, error) {
	normalizedName, err := resourcename.CanonicalizeRequired("configured model name", name)
	if err != nil {
		return ConfiguredModelRecord{}, storeerr.InvalidRequest(err)
	}
	row, err := s.q.GetConfiguredModelByName(
		ctx,
		dbsqlc.GetConfiguredModelByNameParams{
			OrgID: orgID, ModelProviderConfigID: providerConfigID, Name: normalizedName,
		},
	)
	if err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("get configured model by name: %w", err)
	}
	return configuredModelRecordFromGetByNameSQLC(row), nil
}

type ListConfiguredModelsInput struct {
	OrgID            uuid.UUID
	ProviderConfigID uuid.UUID
	Limit            int
	After            listing.KeysetCursor
}

type ListConfiguredModelsResult struct {
	Models  []ConfiguredModelRecord
	HasMore bool
}

func (s *Store) ListConfiguredModels(
	ctx context.Context,
	input ListConfiguredModelsInput,
) (ListConfiguredModelsResult, error) {
	if input.OrgID == uuid.Nil || input.ProviderConfigID == uuid.Nil {
		return ListConfiguredModelsResult{}, errors.New("org and provider config are required")
	}
	if input.Limit <= 0 {
		return ListConfiguredModelsResult{}, errors.New("limit must be positive")
	}
	params := dbsqlc.ListConfiguredModelsParams{
		OrgID:                 input.OrgID,
		ModelProviderConfigID: input.ProviderConfigID,
		RowLimit:              int64(input.Limit) + 1,
	}
	if input.After.Set {
		createdAt := input.After.CreatedAt
		id := input.After.ID
		params.CursorCreatedAt = &createdAt
		params.CursorID = &id
	}
	rows, err := s.q.ListConfiguredModels(ctx, params)
	if err != nil {
		return ListConfiguredModelsResult{}, fmt.Errorf("list configured models: %w", err)
	}
	result := ListConfiguredModelsResult{}
	if len(rows) > input.Limit {
		result.HasMore = true
		rows = rows[:input.Limit]
	}
	result.Models = make([]ConfiguredModelRecord, 0, len(rows))
	for _, row := range rows {
		result.Models = append(result.Models, configuredModelRecordFromListSQLC(row))
	}
	return result, nil
}

func (s *Store) GetConfiguredModelRevisionForUse(
	ctx context.Context,
	orgID, revisionID uuid.UUID,
) (ConfiguredModelRevisionRecord, error) {
	row, err := s.q.GetConfiguredModelRevisionForUse(
		ctx,
		dbsqlc.GetConfiguredModelRevisionForUseParams{OrgID: orgID, ID: revisionID},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConfiguredModelRevisionRecord{}, storeerr.ErrNotFound
	}
	if err != nil {
		return ConfiguredModelRevisionRecord{}, fmt.Errorf("get configured model revision: %w", err)
	}
	return configuredModelRevisionRecordFromSQLC(row), nil
}

func (s *Store) GetConfiguredModelRevisionDisplay(
	ctx context.Context,
	orgID, revisionID uuid.UUID,
) (ConfiguredModelRevisionDisplayRecord, error) {
	row, err := s.q.GetConfiguredModelRevisionDisplay(
		ctx,
		dbsqlc.GetConfiguredModelRevisionDisplayParams{OrgID: orgID, ID: revisionID},
	)
	if err != nil {
		return ConfiguredModelRevisionDisplayRecord{}, fmt.Errorf("get configured model revision display: %w", err)
	}
	return configuredModelRevisionDisplayRecordFromSQLC(row), nil
}

func (s *Store) DeleteConfiguredModel(
	ctx context.Context,
	orgID, id uuid.UUID,
) (ConfiguredModelRecord, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("begin delete configured model: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := s.q.WithTx(tx)

	lockedModel, err := lockConfiguredModelCurrentRevisionForDeleteTx(ctx, qtx, orgID, id)
	if err != nil {
		return ConfiguredModelRecord{}, err
	}
	if err := management.RequireTenant(lockedModel.ManagementKind, "configured models"); err != nil {
		return ConfiguredModelRecord{}, err
	}
	hasGrants, err := qtx.ConfiguredModelHasActiveGrants(
		ctx,
		dbsqlc.ConfiguredModelHasActiveGrantsParams{OrgID: orgID, ID: id},
	)
	if err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("check configured model active grants: %w", err)
	}
	if hasGrants {
		return ConfiguredModelRecord{}, fmt.Errorf(
			"configured model has active project grants: %w",
			storeerr.ErrConflict,
		)
	}
	deleted, err := qtx.DeleteConfiguredModel(ctx, dbsqlc.DeleteConfiguredModelParams{
		OrgID: orgID, ID: id, ManagementKind: string(management.Tenant),
	})
	if err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("delete configured model: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return ConfiguredModelRecord{}, fmt.Errorf("commit delete configured model: %w", err)
	}
	record := lockedModel
	record.DeletedAt = deleted.DeletedAt
	record.UpdatedAt = deleted.UpdatedAt
	return record, nil
}

func configuredModelRecordFromInsertSQLC(row dbsqlc.InsertConfiguredModelRow) ConfiguredModelRecord {
	return ConfiguredModelRecord{
		ID:                        row.ID,
		OrgID:                     row.OrgID,
		ModelProviderConfigID:     row.ModelProviderConfigID,
		ManagementKind:            management.Kind(row.ManagementKind),
		Name:                      row.Name,
		CurrentRevisionID:         row.CurrentRevisionID,
		ProviderModelSlug:         row.ProviderModelSlug,
		ContextWindowTokens:       int(row.ContextWindowTokens),
		MaxOutputTokens:           storeutil.IntPtr(row.MaxOutputTokens),
		DefaultMaxOutputTokens:    storeutil.IntPtr(row.DefaultMaxOutputTokens),
		DefaultCacheRetention:     stringFromSQLCText(row.DefaultCacheRetention),
		SupportsTools:             row.SupportsTools,
		SupportsReasoning:         row.SupportsReasoning,
		DefaultReasoningEffort:    row.DefaultReasoningEffort,
		SupportedReasoningEfforts: nonNilStringSlice(row.SupportedReasoningEfforts),
		InputModalities:           nonNilStringSlice(row.InputModalities),
		OutputModalities:          nonNilStringSlice(row.OutputModalities),
		APIVariantOptions:         storeutil.NormalizeJSON(row.ApiVariantOptions),
		DeletedAt:                 row.DeletedAt,
		CreatedAt:                 row.CreatedAt,
		UpdatedAt:                 row.UpdatedAt,
		RevisionCreatedAt:         row.RevisionCreatedAt,
	}
}

func configuredModelRecordFromGetSQLC(row dbsqlc.GetConfiguredModelRow) ConfiguredModelRecord {
	return ConfiguredModelRecord{
		ID:                        row.ID,
		OrgID:                     row.OrgID,
		ModelProviderConfigID:     row.ModelProviderConfigID,
		ManagementKind:            management.Kind(row.ManagementKind),
		Name:                      row.Name,
		CurrentRevisionID:         row.CurrentRevisionID,
		ProviderModelSlug:         row.ProviderModelSlug,
		ContextWindowTokens:       int(row.ContextWindowTokens),
		MaxOutputTokens:           storeutil.IntPtr(row.MaxOutputTokens),
		DefaultMaxOutputTokens:    storeutil.IntPtr(row.DefaultMaxOutputTokens),
		DefaultCacheRetention:     stringFromSQLCText(row.DefaultCacheRetention),
		SupportsTools:             row.SupportsTools,
		SupportsReasoning:         row.SupportsReasoning,
		DefaultReasoningEffort:    row.DefaultReasoningEffort,
		SupportedReasoningEfforts: nonNilStringSlice(row.SupportedReasoningEfforts),
		InputModalities:           nonNilStringSlice(row.InputModalities),
		OutputModalities:          nonNilStringSlice(row.OutputModalities),
		APIVariantOptions:         storeutil.NormalizeJSON(row.ApiVariantOptions),
		Pricing:                   row.Pricing,
		DeletedAt:                 row.DeletedAt,
		CreatedAt:                 row.CreatedAt,
		UpdatedAt:                 row.UpdatedAt,
		RevisionCreatedAt:         row.RevisionCreatedAt,
	}
}

func configuredModelRecordFromLockForUseSQLC(row dbsqlc.LockConfiguredModelForUseRow) ConfiguredModelRecord {
	return ConfiguredModelRecord{
		ID:                        row.ID,
		OrgID:                     row.OrgID,
		ModelProviderConfigID:     row.ModelProviderConfigID,
		ManagementKind:            management.Kind(row.ManagementKind),
		Name:                      row.Name,
		CurrentRevisionID:         row.CurrentRevisionID,
		ProviderModelSlug:         row.ProviderModelSlug,
		ContextWindowTokens:       int(row.ContextWindowTokens),
		MaxOutputTokens:           storeutil.IntPtr(row.MaxOutputTokens),
		DefaultMaxOutputTokens:    storeutil.IntPtr(row.DefaultMaxOutputTokens),
		DefaultCacheRetention:     stringFromSQLCText(row.DefaultCacheRetention),
		SupportsTools:             row.SupportsTools,
		SupportsReasoning:         row.SupportsReasoning,
		DefaultReasoningEffort:    row.DefaultReasoningEffort,
		SupportedReasoningEfforts: nonNilStringSlice(row.SupportedReasoningEfforts),
		InputModalities:           nonNilStringSlice(row.InputModalities),
		OutputModalities:          nonNilStringSlice(row.OutputModalities),
		APIVariantOptions:         storeutil.NormalizeJSON(row.ApiVariantOptions),
		Pricing:                   row.Pricing,
		DeletedAt:                 row.DeletedAt,
		CreatedAt:                 row.CreatedAt,
		UpdatedAt:                 row.UpdatedAt,
		RevisionCreatedAt:         row.RevisionCreatedAt,
	}
}

func configuredModelRecordFromDisplaySQLC(row dbsqlc.GetConfiguredModelDisplayRow) ConfiguredModelRecord {
	return ConfiguredModelRecord{
		ID:                        row.ID,
		OrgID:                     row.OrgID,
		ModelProviderConfigID:     row.ModelProviderConfigID,
		ManagementKind:            management.Kind(row.ManagementKind),
		Name:                      row.Name,
		CurrentRevisionID:         row.CurrentRevisionID,
		ProviderModelSlug:         row.ProviderModelSlug,
		ContextWindowTokens:       int(row.ContextWindowTokens),
		MaxOutputTokens:           storeutil.IntPtr(row.MaxOutputTokens),
		DefaultMaxOutputTokens:    storeutil.IntPtr(row.DefaultMaxOutputTokens),
		DefaultCacheRetention:     stringFromSQLCText(row.DefaultCacheRetention),
		SupportsTools:             row.SupportsTools,
		SupportsReasoning:         row.SupportsReasoning,
		DefaultReasoningEffort:    row.DefaultReasoningEffort,
		SupportedReasoningEfforts: nonNilStringSlice(row.SupportedReasoningEfforts),
		InputModalities:           nonNilStringSlice(row.InputModalities),
		OutputModalities:          nonNilStringSlice(row.OutputModalities),
		APIVariantOptions:         storeutil.NormalizeJSON(row.ApiVariantOptions),
		Pricing:                   row.Pricing,
		DeletedAt:                 row.DeletedAt,
		CreatedAt:                 row.CreatedAt,
		UpdatedAt:                 row.UpdatedAt,
		RevisionCreatedAt:         row.RevisionCreatedAt,
	}
}

func configuredModelRecordFromGetByNameSQLC(row dbsqlc.GetConfiguredModelByNameRow) ConfiguredModelRecord {
	return ConfiguredModelRecord{
		ID:                        row.ID,
		OrgID:                     row.OrgID,
		ModelProviderConfigID:     row.ModelProviderConfigID,
		ManagementKind:            management.Kind(row.ManagementKind),
		Name:                      row.Name,
		CurrentRevisionID:         row.CurrentRevisionID,
		ProviderModelSlug:         row.ProviderModelSlug,
		ContextWindowTokens:       int(row.ContextWindowTokens),
		MaxOutputTokens:           storeutil.IntPtr(row.MaxOutputTokens),
		DefaultMaxOutputTokens:    storeutil.IntPtr(row.DefaultMaxOutputTokens),
		DefaultCacheRetention:     stringFromSQLCText(row.DefaultCacheRetention),
		SupportsTools:             row.SupportsTools,
		SupportsReasoning:         row.SupportsReasoning,
		DefaultReasoningEffort:    row.DefaultReasoningEffort,
		SupportedReasoningEfforts: nonNilStringSlice(row.SupportedReasoningEfforts),
		InputModalities:           nonNilStringSlice(row.InputModalities),
		OutputModalities:          nonNilStringSlice(row.OutputModalities),
		APIVariantOptions:         storeutil.NormalizeJSON(row.ApiVariantOptions),
		Pricing:                   row.Pricing,
		DeletedAt:                 row.DeletedAt,
		CreatedAt:                 row.CreatedAt,
		UpdatedAt:                 row.UpdatedAt,
		RevisionCreatedAt:         row.RevisionCreatedAt,
	}
}

func configuredModelRecordFromListSQLC(row dbsqlc.ListConfiguredModelsRow) ConfiguredModelRecord {
	return ConfiguredModelRecord{
		ID:                        row.ID,
		OrgID:                     row.OrgID,
		ModelProviderConfigID:     row.ModelProviderConfigID,
		ManagementKind:            management.Kind(row.ManagementKind),
		Name:                      row.Name,
		CurrentRevisionID:         row.CurrentRevisionID,
		ProviderModelSlug:         row.ProviderModelSlug,
		ContextWindowTokens:       int(row.ContextWindowTokens),
		MaxOutputTokens:           storeutil.IntPtr(row.MaxOutputTokens),
		DefaultMaxOutputTokens:    storeutil.IntPtr(row.DefaultMaxOutputTokens),
		DefaultCacheRetention:     stringFromSQLCText(row.DefaultCacheRetention),
		SupportsTools:             row.SupportsTools,
		SupportsReasoning:         row.SupportsReasoning,
		DefaultReasoningEffort:    row.DefaultReasoningEffort,
		SupportedReasoningEfforts: nonNilStringSlice(row.SupportedReasoningEfforts),
		InputModalities:           nonNilStringSlice(row.InputModalities),
		OutputModalities:          nonNilStringSlice(row.OutputModalities),
		APIVariantOptions:         storeutil.NormalizeJSON(row.ApiVariantOptions),
		Pricing:                   row.Pricing,
		DeletedAt:                 row.DeletedAt,
		CreatedAt:                 row.CreatedAt,
		UpdatedAt:                 row.UpdatedAt,
		RevisionCreatedAt:         row.RevisionCreatedAt,
	}
}

func configuredModelRecordFromUpdateSQLC(row dbsqlc.UpdateConfiguredModelRow) ConfiguredModelRecord {
	return ConfiguredModelRecord{
		ID:                        row.ID,
		OrgID:                     row.OrgID,
		ModelProviderConfigID:     row.ModelProviderConfigID,
		ManagementKind:            management.Kind(row.ManagementKind),
		Name:                      row.Name,
		CurrentRevisionID:         row.CurrentRevisionID,
		ProviderModelSlug:         row.ProviderModelSlug,
		ContextWindowTokens:       int(row.ContextWindowTokens),
		MaxOutputTokens:           storeutil.IntPtr(row.MaxOutputTokens),
		DefaultMaxOutputTokens:    storeutil.IntPtr(row.DefaultMaxOutputTokens),
		DefaultCacheRetention:     stringFromSQLCText(row.DefaultCacheRetention),
		SupportsTools:             row.SupportsTools,
		SupportsReasoning:         row.SupportsReasoning,
		DefaultReasoningEffort:    row.DefaultReasoningEffort,
		SupportedReasoningEfforts: nonNilStringSlice(row.SupportedReasoningEfforts),
		InputModalities:           nonNilStringSlice(row.InputModalities),
		OutputModalities:          nonNilStringSlice(row.OutputModalities),
		APIVariantOptions:         storeutil.NormalizeJSON(row.ApiVariantOptions),
		DeletedAt:                 row.DeletedAt,
		CreatedAt:                 row.CreatedAt,
		UpdatedAt:                 row.UpdatedAt,
		RevisionCreatedAt:         row.RevisionCreatedAt,
	}
}

func configuredModelRecordFromRenameSQLC(row dbsqlc.RenameConfiguredModelRow) ConfiguredModelRecord {
	return ConfiguredModelRecord{
		ID:                        row.ID,
		OrgID:                     row.OrgID,
		ModelProviderConfigID:     row.ModelProviderConfigID,
		ManagementKind:            management.Kind(row.ManagementKind),
		Name:                      row.Name,
		CurrentRevisionID:         row.CurrentRevisionID,
		ProviderModelSlug:         row.ProviderModelSlug,
		ContextWindowTokens:       int(row.ContextWindowTokens),
		MaxOutputTokens:           storeutil.IntPtr(row.MaxOutputTokens),
		DefaultMaxOutputTokens:    storeutil.IntPtr(row.DefaultMaxOutputTokens),
		DefaultCacheRetention:     stringFromSQLCText(row.DefaultCacheRetention),
		SupportsTools:             row.SupportsTools,
		SupportsReasoning:         row.SupportsReasoning,
		DefaultReasoningEffort:    row.DefaultReasoningEffort,
		SupportedReasoningEfforts: nonNilStringSlice(row.SupportedReasoningEfforts),
		InputModalities:           nonNilStringSlice(row.InputModalities),
		OutputModalities:          nonNilStringSlice(row.OutputModalities),
		APIVariantOptions:         storeutil.NormalizeJSON(row.ApiVariantOptions),
		Pricing:                   row.Pricing,
		DeletedAt:                 row.DeletedAt,
		CreatedAt:                 row.CreatedAt,
		UpdatedAt:                 row.UpdatedAt,
		RevisionCreatedAt:         row.RevisionCreatedAt,
	}
}

func configuredModelRecordFromLockedConfiguredModelAndRevisionSQLC(
	configuredModel dbsqlc.ConfiguredModel,
	revision ConfiguredModelRevisionRecord,
) ConfiguredModelRecord {
	return ConfiguredModelRecord{
		ID:                        configuredModel.ID,
		OrgID:                     configuredModel.OrgID,
		ModelProviderConfigID:     configuredModel.ModelProviderConfigID,
		ManagementKind:            management.Kind(configuredModel.ManagementKind),
		Name:                      configuredModel.Name,
		CurrentRevisionID:         configuredModel.CurrentRevisionID,
		ProviderModelSlug:         revision.ProviderModelSlug,
		ContextWindowTokens:       revision.ContextWindowTokens,
		MaxOutputTokens:           storeutil.ClonePtr(revision.MaxOutputTokens),
		DefaultMaxOutputTokens:    storeutil.ClonePtr(revision.DefaultMaxOutputTokens),
		DefaultCacheRetention:     revision.DefaultCacheRetention,
		SupportsTools:             revision.SupportsTools,
		SupportsReasoning:         revision.SupportsReasoning,
		DefaultReasoningEffort:    revision.DefaultReasoningEffort,
		SupportedReasoningEfforts: append([]string(nil), revision.SupportedReasoningEfforts...),
		InputModalities:           append([]string(nil), revision.InputModalities...),
		OutputModalities:          append([]string(nil), revision.OutputModalities...),
		APIVariantOptions:         storeutil.NormalizeJSON(revision.APIVariantOptions),
		Pricing:                   revision.Pricing,
		DeletedAt:                 configuredModel.DeletedAt,
		CreatedAt:                 configuredModel.CreatedAt,
		UpdatedAt:                 configuredModel.UpdatedAt,
		RevisionCreatedAt:         revision.CreatedAt,
	}
}

func configuredModelRevisionRecordFromSQLC(row dbsqlc.ConfiguredModelRevision) ConfiguredModelRevisionRecord {
	return ConfiguredModelRevisionRecord{
		ID:                        row.ID,
		OrgID:                     row.OrgID,
		ConfiguredModelID:         row.ConfiguredModelID,
		ModelProviderConfigID:     row.ModelProviderConfigID,
		ProviderModelSlug:         row.ProviderModelSlug,
		ContextWindowTokens:       int(row.ContextWindowTokens),
		MaxOutputTokens:           storeutil.IntPtr(row.MaxOutputTokens),
		DefaultMaxOutputTokens:    storeutil.IntPtr(row.DefaultMaxOutputTokens),
		DefaultCacheRetention:     stringFromSQLCText(row.DefaultCacheRetention),
		SupportsTools:             row.SupportsTools,
		SupportsReasoning:         row.SupportsReasoning,
		DefaultReasoningEffort:    row.DefaultReasoningEffort,
		SupportedReasoningEfforts: nonNilStringSlice(row.SupportedReasoningEfforts),
		InputModalities:           nonNilStringSlice(row.InputModalities),
		OutputModalities:          nonNilStringSlice(row.OutputModalities),
		APIVariantOptions:         storeutil.NormalizeJSON(row.ApiVariantOptions),
		Pricing:                   row.Pricing,
		CreatedAt:                 row.CreatedAt,
	}
}

func configuredModelRevisionDisplayRecordFromSQLC(
	row dbsqlc.GetConfiguredModelRevisionDisplayRow,
) ConfiguredModelRevisionDisplayRecord {
	return ConfiguredModelRevisionDisplayRecord{
		ConfiguredModelRevisionRecord: ConfiguredModelRevisionRecord{
			ID:                        row.ID,
			OrgID:                     row.OrgID,
			ConfiguredModelID:         row.ConfiguredModelID,
			ModelProviderConfigID:     row.ModelProviderConfigID,
			ProviderModelSlug:         row.ProviderModelSlug,
			ContextWindowTokens:       int(row.ContextWindowTokens),
			MaxOutputTokens:           storeutil.IntPtr(row.MaxOutputTokens),
			DefaultMaxOutputTokens:    storeutil.IntPtr(row.DefaultMaxOutputTokens),
			DefaultCacheRetention:     stringFromSQLCText(row.DefaultCacheRetention),
			SupportsTools:             row.SupportsTools,
			SupportsReasoning:         row.SupportsReasoning,
			DefaultReasoningEffort:    row.DefaultReasoningEffort,
			SupportedReasoningEfforts: nonNilStringSlice(row.SupportedReasoningEfforts),
			InputModalities:           nonNilStringSlice(row.InputModalities),
			OutputModalities:          nonNilStringSlice(row.OutputModalities),
			APIVariantOptions:         storeutil.NormalizeJSON(row.ApiVariantOptions),
			Pricing:                   row.Pricing,
			CreatedAt:                 row.CreatedAt,
		},
		ConfiguredModelName: row.ConfiguredModelName,
		ProviderConfigName:  row.ProviderConfigName,
		APIFormat:           modelprotocol.APIFormat(row.ApiFormat),
		APIVariant:          modelprotocol.APIVariant(row.ApiVariant),
	}
}
