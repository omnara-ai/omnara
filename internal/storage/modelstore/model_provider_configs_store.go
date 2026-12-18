package modelstore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/resourcename"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/resourceguard"
	"github.com/omnara-ai/omnara/internal/storage/internal/secretops"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

func (s *Store) CreateModelProviderConfig(
	ctx context.Context,
	input CreateModelProviderConfigInput,
) (ModelProviderConfigRecord, error) {
	input.managementKind = management.Tenant
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ModelProviderConfigRecord{}, fmt.Errorf("begin create model provider config: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := s.q.WithTx(tx)
	record, err := s.createModelProviderConfigTx(ctx, tx, qtx, input)
	if err != nil {
		return ModelProviderConfigRecord{}, err
	}
	if err := resourceguard.Lock(
		ctx,
		qtx,
		resourceModelProviderConfigs,
		input.OrgID.String(),
	); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	limits, err := resourceguard.ResolveLimits(ctx, qtx, input.OrgID)
	if err != nil {
		return ModelProviderConfigRecord{}, err
	}
	configCount, err := qtx.CountActiveTenantModelProviderConfigsForOrg(
		ctx,
		dbsqlc.CountActiveTenantModelProviderConfigsForOrgParams{OrgID: input.OrgID},
	)
	if err != nil {
		return ModelProviderConfigRecord{}, fmt.Errorf(
			"count tenant model provider configs: %w",
			err,
		)
	}
	if configCount > limits.MaxActiveTenantModelProviderConfigsPerOrg {
		return ModelProviderConfigRecord{}, resourceguard.LimitExceeded(
			"active model provider configs",
			limits.MaxActiveTenantModelProviderConfigsPerOrg,
		)
	}
	if err := tx.Commit(ctx); err != nil {
		return ModelProviderConfigRecord{}, fmt.Errorf("commit create model provider config: %w", err)
	}
	return record, nil
}

func (s *Store) createModelProviderConfigTx(
	ctx context.Context,
	tx pgx.Tx,
	qtx *dbsqlc.Queries,
	input CreateModelProviderConfigInput,
) (ModelProviderConfigRecord, error) {
	if input.OrgID == uuid.Nil || input.Name == "" || input.APIFormat == "" || input.BaseURL == "" ||
		input.CredentialSecretID == uuid.Nil {
		return ModelProviderConfigRecord{}, errors.New("org, name, API format, base url, and credential secret are required")
	}
	normalizedName, err := resourcename.CanonicalizeRequired("model provider config name", input.Name)
	if err != nil {
		return ModelProviderConfigRecord{}, storeerr.InvalidRequest(err)
	}
	input.Name = normalizedName
	if err := validateModelProviderAPIFormat(input.APIFormat); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	input.BaseURL, err = normalizeModelProviderBaseURL(input.BaseURL, s.endpointAllowlist)
	if err != nil {
		return ModelProviderConfigRecord{}, err
	}
	input.EndpointPath = normalizeModelProviderEndpointPath(input.APIFormat, input.EndpointPath)
	if err := validateModelProviderEndpointPath(input.EndpointPath); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	input.AuthKind = normalizeModelProviderAuthKind(input.APIFormat, input.AuthKind)
	input.AuthOptions = normalizeModelProviderAuthOptions(input.APIFormat, input.AuthKind, input.AuthOptions)
	if err := ValidateModelProviderAuth(input.AuthKind, input.AuthOptions); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	if input.APIVariant == "" {
		input.APIVariant = modelprotocol.APIVariantDefault
	}
	if err := validateModelProviderAPIVariant(input.APIFormat, input.APIVariant); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	if err := validateModelProviderAuthAPIVariant(input.AuthKind, input.APIVariant); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	if err := validateBedrockEndpoint(input.BaseURL, input.EndpointPath, input.APIFormat,
		input.AuthKind, input.AuthOptions); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	input.RequestTimeoutMS = normalizeModelProviderTimeoutMS(input.RequestTimeoutMS, DefaultModelProviderRequestTimeoutMS)
	input.IdleTimeoutMS = normalizeModelProviderTimeoutMS(input.IdleTimeoutMS, DefaultModelProviderIdleTimeoutMS)
	if err := validateModelProviderTimeoutMS("request_timeout_ms", input.RequestTimeoutMS); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	if err := validateModelProviderTimeoutMS("idle_timeout_ms", input.IdleTimeoutMS); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	if err := management.Validate(input.managementKind); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	if err := lifecyclelock.EnterActiveOrganization(ctx, tx, input.OrgID); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	if err := validateModelProviderCredentialTx(
		ctx,
		tx,
		input.OrgID,
		input.CredentialSecretID,
		input.managementKind,
		input.AuthKind,
	); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	input.Headers = storeutil.NormalizeJSON(input.Headers)
	input.SecretHeaders = storeutil.NormalizeJSON(input.SecretHeaders)
	headers, err := ModelProviderHeadersFromColumns(
		input.Headers,
		input.SecretHeaders,
		modelProviderAuthHeaders(input.AuthKind, input.AuthOptions)...,
	)
	if err != nil {
		return ModelProviderConfigRecord{}, err
	}
	if err := validateModelProviderHeaderSecretsTx(ctx, qtx, input.OrgID, input.managementKind, headers); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	if err := validateModelProviderFallbackCredentials(
		input.CredentialSecretID,
		input.FallbackCredentialSecretIDs,
	); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	if err := validateModelProviderFallbackCredentialSecretsTx(
		ctx,
		qtx,
		input.OrgID,
		input.managementKind,
		input.AuthKind,
		input.FallbackCredentialSecretIDs,
	); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	row, err := qtx.InsertModelProviderConfig(
		ctx,
		dbsqlc.InsertModelProviderConfigParams{
			OrgID:                       input.OrgID,
			ManagementKind:              string(input.managementKind),
			Name:                        input.Name,
			ApiFormat:                   string(input.APIFormat),
			ApiVariant:                  string(input.APIVariant),
			BaseUrl:                     input.BaseURL,
			EndpointPath:                input.EndpointPath,
			RequestTimeoutMs:            int32(input.RequestTimeoutMS),
			IdleTimeoutMs:               int32(input.IdleTimeoutMS),
			AuthKind:                    input.AuthKind,
			AuthOptions:                 input.AuthOptions,
			CredentialSecretID:          &input.CredentialSecretID,
			Headers:                     input.Headers,
			SecretHeaders:               input.SecretHeaders,
			FallbackCredentialSecretIds: nonNilUUIDSlice(input.FallbackCredentialSecretIDs),
		},
	)
	if err != nil {
		if storeutil.IsUniqueViolationOnConstraint(err, "model_provider_configs_active_name_idx") {
			return ModelProviderConfigRecord{}, storeerr.Tag(storeerr.ErrConflict, fmt.Errorf(
				"a model provider config named %q already exists", input.Name,
			))
		}
		return ModelProviderConfigRecord{}, fmt.Errorf("insert model provider config: %w", err)
	}
	return modelProviderConfigRecordFromSQLC(row), nil
}

func (s *Store) GetModelProviderConfig(ctx context.Context, orgID, id uuid.UUID) (ModelProviderConfigRecord, error) {
	row, err := s.q.GetModelProviderConfig(ctx, dbsqlc.GetModelProviderConfigParams{OrgID: orgID, ID: id})
	if err != nil {
		return ModelProviderConfigRecord{}, fmt.Errorf("get model provider config: %w", err)
	}
	return modelProviderConfigRecordFromSQLC(row), nil
}

func (s *Store) GetModelProviderConfigByName(
	ctx context.Context,
	orgID uuid.UUID,
	name string,
) (ModelProviderConfigRecord, error) {
	normalizedName, err := resourcename.CanonicalizeRequired("model provider config name", name)
	if err != nil {
		return ModelProviderConfigRecord{}, storeerr.InvalidRequest(err)
	}
	row, err := s.q.GetModelProviderConfigByName(
		ctx,
		dbsqlc.GetModelProviderConfigByNameParams{OrgID: orgID, Name: normalizedName},
	)
	if err != nil {
		return ModelProviderConfigRecord{}, fmt.Errorf("get model provider config by name: %w", err)
	}
	return modelProviderConfigRecordFromSQLC(row), nil
}

type ListModelProviderConfigsInput struct {
	OrgID uuid.UUID
	Limit int
	List  listing.Options
}

type ListModelProviderConfigsResult struct {
	Configs []ModelProviderConfigRecord
	HasMore bool
	Next    listing.Cursor
}

func (s *Store) ListModelProviderConfigs(
	ctx context.Context,
	input ListModelProviderConfigsInput,
) (ListModelProviderConfigsResult, error) {
	if input.OrgID == uuid.Nil {
		return ListModelProviderConfigsResult{}, errors.New("org id is required")
	}
	if input.Limit <= 0 {
		return ListModelProviderConfigsResult{}, errors.New("limit must be positive")
	}
	input.List = listing.Normalize(input.List)
	if !listing.SortAllowed(input.List.SortField, "name", "created_at", "updated_at") {
		return ListModelProviderConfigsResult{}, errors.New("unsupported sort")
	}
	params := dbsqlc.ListModelProviderConfigsParams{
		OrgID:       input.OrgID,
		RowLimit:    int64(input.Limit) + 1,
		SortField:   input.List.SortField,
		SortDesc:    input.List.SortDesc,
		NamePattern: input.List.NamePattern,
	}
	if input.List.After.Set {
		params.CursorSet, params.CursorKey, params.CursorID = true, input.List.After.Key, input.List.After.ID
	}
	rows, err := s.q.ListModelProviderConfigs(ctx, params)
	if err != nil {
		return ListModelProviderConfigsResult{}, fmt.Errorf("list model provider configs: %w", err)
	}
	result := ListModelProviderConfigsResult{}
	if len(rows) > input.Limit {
		result.HasMore = true
		rows = rows[:input.Limit]
	}
	result.Configs = make([]ModelProviderConfigRecord, 0, len(rows))
	for _, row := range rows {
		result.Configs = append(result.Configs, modelProviderConfigRecordFromListSQLC(row))
		result.Next = listing.Cursor{Set: true, IsNull: row.SortIsNull, Key: row.SortKey, ID: row.ID}
	}
	return result, nil
}

func validateModelProviderCredentialTx(
	ctx context.Context,
	tx pgx.Tx,
	orgID, credentialSecretID uuid.UUID,
	managementKind management.Kind,
	authKind string,
) error {
	credential, err := secretops.LockReference(ctx, tx, orgID, credentialSecretID)
	if errors.Is(err, pgx.ErrNoRows) {
		return storeerr.ErrNotFound
	}
	if err != nil {
		return err
	}
	kind, err := ModelProviderCredentialSecretKind(authKind)
	if err != nil {
		return err
	}
	return validateModelProviderSecret("credential_secret_id", credential, managementKind, kind)
}

func validateModelProviderHeaderSecretsTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	orgID uuid.UUID,
	managementKind management.Kind,
	headers ModelProviderHeaders,
) error {
	for name, secretID := range headers.SecretHeaders {
		field := "secret_headers." + name
		secret, err := secretops.GetFacts(ctx, qtx, orgID, secretID)
		if errors.Is(err, pgx.ErrNoRows) {
			return storeerr.Tag(storeerr.ErrNotFound, fmt.Errorf(
				"the secret for header %s no longer exists; remove the header or choose another secret",
				name,
			))
		}
		if err != nil {
			return err
		}
		if err := validateModelProviderSecret(field, secret, managementKind, secrets.KindGeneric); err != nil {
			return err
		}
	}
	return nil
}

func validateModelProviderFallbackCredentials(credentialSecretID uuid.UUID, fallbackIDs []uuid.UUID) error {
	if len(fallbackIDs) > maxModelProviderFallbackCredentials {
		return fmt.Errorf(
			"fallback_credential_secret_ids may contain at most %d secrets: %w",
			maxModelProviderFallbackCredentials,
			storeerr.ErrInvalidModelProviderConfig,
		)
	}
	seen := make(map[uuid.UUID]bool, len(fallbackIDs)+1)
	seen[credentialSecretID] = true
	for _, secretID := range fallbackIDs {
		if secretID == uuid.Nil || seen[secretID] {
			return fmt.Errorf(
				"fallback_credential_secret_ids must be distinct secrets other than credential_secret_id: %w",
				storeerr.ErrInvalidModelProviderConfig,
			)
		}
		seen[secretID] = true
	}
	return nil
}

func validateModelProviderFallbackCredentialSecretsTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	orgID uuid.UUID,
	managementKind management.Kind,
	authKind string,
	fallbackIDs []uuid.UUID,
) error {
	if len(fallbackIDs) == 0 {
		return nil
	}
	kind, err := ModelProviderCredentialSecretKind(authKind)
	if err != nil {
		return err
	}
	for i, secretID := range fallbackIDs {
		field := fmt.Sprintf("fallback_credential_secret_ids[%d]", i)
		secret, err := secretops.GetFacts(ctx, qtx, orgID, secretID)
		if errors.Is(err, pgx.ErrNoRows) {
			return storeerr.Tag(storeerr.ErrNotFound, fmt.Errorf(
				"the secret for %s no longer exists; remove it or choose another secret",
				field,
			))
		}
		if err != nil {
			return err
		}
		if err := validateModelProviderSecret(field, secret, managementKind, kind); err != nil {
			return err
		}
	}
	return nil
}

func nonNilUUIDSlice(value []uuid.UUID) []uuid.UUID {
	if value == nil {
		return []uuid.UUID{}
	}
	return value
}

func validateModelProviderSecret(
	field string,
	secret secretops.Facts,
	managementKind management.Kind,
	kind secrets.Kind,
) error {
	if secret.OwnerKind != secretstore.SecretOwnerOrg {
		return fmt.Errorf("%s secret is not found or not org-owned: %w", field, storeerr.ErrNotFound)
	}
	if secret.Kind != kind {
		return fmt.Errorf(
			"%s secret kind %q does not match required kind %q: %w",
			field,
			secret.Kind,
			kind,
			storeerr.ErrInvalidSecretRequest,
		)
	}
	if secret.ManagementKind != managementKind {
		return fmt.Errorf(
			"%s secret must have the same management kind as the model provider: %w",
			field,
			storeerr.ErrInvalidSecretRequest,
		)
	}
	return nil
}

func (s *Store) PatchModelProviderConfig(
	ctx context.Context,
	input PatchModelProviderConfigInput,
) (ModelProviderConfigRecord, error) {
	if input.OrgID == uuid.Nil || input.ID == uuid.Nil {
		return ModelProviderConfigRecord{}, errors.New("org and provider config are required")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ModelProviderConfigRecord{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := s.q.WithTx(tx)
	if err := lifecyclelock.EnterActiveOrganization(ctx, tx, input.OrgID); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	currentRow, err := qtx.LockModelProviderConfigForMutation(
		ctx,
		dbsqlc.LockModelProviderConfigForMutationParams{OrgID: input.OrgID, ID: input.ID},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ModelProviderConfigRecord{}, fmt.Errorf(
			"model provider config not found for mutation: %w",
			storeerr.ErrNotFound,
		)
	}
	if err != nil {
		return ModelProviderConfigRecord{}, fmt.Errorf("lock model provider config for mutation: %w", err)
	}
	current := modelProviderConfigRecordFromSQLC(currentRow)
	if err := management.RequireTenant(current.ManagementKind, "model providers"); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	update := updateModelProviderConfigInputFromCurrent(current)
	applyModelProviderConfigPatch(&update, current, input)
	if update.BaseURL != current.BaseURL || update.EndpointPath != current.EndpointPath ||
		update.AuthKind != current.AuthKind || !jsoncanonical.Equal(update.AuthOptions, current.AuthOptions) {
		if err := validateBedrockEndpoint(update.BaseURL, update.EndpointPath, update.APIFormat,
			strings.TrimSpace(update.AuthKind), update.AuthOptions); err != nil {
			return ModelProviderConfigRecord{}, err
		}
		if service := current.changedBedrockService(update.BaseURL, update.EndpointPath); service != "" {
			models, err := qtx.ListCurrentProviderModelSlugs(ctx, dbsqlc.ListCurrentProviderModelSlugsParams{
				OrgID: current.OrgID, ModelProviderConfigID: current.ID,
			})
			if err != nil {
				return ModelProviderConfigRecord{}, fmt.Errorf("check current provider models: %w", err)
			}
			for _, m := range models {
				if err := validateBedrockModel(service, current.APIFormat, m.ProviderModelSlug); err != nil {
					return ModelProviderConfigRecord{}, fmt.Errorf("configured model %q: %w", m.Name, err)
				}
			}
		}
	}
	if input.SecretHeaders != nil {
		headers, err := ModelProviderHeadersFromColumns(update.Headers, update.SecretHeaders)
		if err != nil {
			return ModelProviderConfigRecord{}, err
		}
		if err := validateModelProviderHeaderSecretsTx(ctx, qtx, input.OrgID, management.Tenant, headers); err != nil {
			return ModelProviderConfigRecord{}, err
		}
	}
	if input.FallbackCredentialSecretIDs != nil || update.AuthKind != current.AuthKind {
		if err := validateModelProviderFallbackCredentialSecretsTx(
			ctx,
			qtx,
			input.OrgID,
			management.Tenant,
			update.AuthKind,
			update.FallbackCredentialSecretIDs,
		); err != nil {
			return ModelProviderConfigRecord{}, err
		}
	}
	record, err := updateModelProviderConfigTx(ctx, tx, qtx, update, management.Tenant, s.endpointAllowlist)
	if err != nil {
		return ModelProviderConfigRecord{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	return record, nil
}

func updateModelProviderConfigTx(
	ctx context.Context,
	tx pgx.Tx,
	qtx *dbsqlc.Queries,
	input modelProviderConfigUpdate,
	managementKind management.Kind,
	endpointAllowlist *ssrf.Allowlist,
) (ModelProviderConfigRecord, error) {
	update, err := normalizeModelProviderConfigUpdate(
		ctx,
		input,
		endpointAllowlist,
		func(ctx context.Context, orgID, credentialSecretID uuid.UUID, authKind string) error {
			return validateModelProviderCredentialTx(
				ctx,
				tx,
				orgID,
				credentialSecretID,
				managementKind,
				authKind,
			)
		},
	)
	if err != nil {
		return ModelProviderConfigRecord{}, err
	}
	row, err := qtx.UpdateModelProviderConfig(
		ctx,
		dbsqlc.UpdateModelProviderConfigParams{
			ManagementKind:              string(managementKind),
			OrgID:                       update.OrgID,
			ID:                          update.ID,
			BaseUrl:                     update.BaseURL,
			EndpointPath:                update.EndpointPath,
			RequestTimeoutMs:            int32(update.RequestTimeoutMS),
			IdleTimeoutMs:               int32(update.IdleTimeoutMS),
			AuthKind:                    update.AuthKind,
			AuthOptions:                 update.AuthOptions,
			CredentialSecretID:          &update.CredentialSecretID,
			Headers:                     update.Headers,
			SecretHeaders:               update.SecretHeaders,
			FallbackCredentialSecretIds: nonNilUUIDSlice(update.FallbackCredentialSecretIDs),
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ModelProviderConfigRecord{}, fmt.Errorf(
			"model provider config update target not found: %w",
			storeerr.ErrNotFound,
		)
	}
	if err != nil {
		return ModelProviderConfigRecord{}, fmt.Errorf("update model provider config: %w", err)
	}
	return modelProviderConfigRecordFromSQLC(row), nil
}

func normalizeModelProviderConfigUpdate(
	ctx context.Context,
	input modelProviderConfigUpdate,
	endpointAllowlist *ssrf.Allowlist,
	validateCredential func(context.Context, uuid.UUID, uuid.UUID, string) error,
) (modelProviderConfigUpdate, error) {
	if input.OrgID == uuid.Nil || input.ID == uuid.Nil || input.BaseURL == "" || input.EndpointPath == "" ||
		input.AuthKind == "" ||
		input.CredentialSecretID == uuid.Nil {
		return modelProviderConfigUpdate{}, errors.New(
			"org, provider config, base url, endpoint path, auth kind, and credential secret are required",
		)
	}
	var err error
	input.BaseURL, err = normalizeModelProviderBaseURL(input.BaseURL, endpointAllowlist)
	if err != nil {
		return modelProviderConfigUpdate{}, err
	}
	input.EndpointPath = strings.TrimSpace(input.EndpointPath)
	if err := validateModelProviderEndpointPath(input.EndpointPath); err != nil {
		return modelProviderConfigUpdate{}, err
	}
	input.AuthKind = strings.TrimSpace(input.AuthKind)
	input.AuthOptions = storeutil.NormalizeJSON(input.AuthOptions)
	if err := ValidateModelProviderAuth(input.AuthKind, input.AuthOptions); err != nil {
		return modelProviderConfigUpdate{}, err
	}
	input.Headers = storeutil.NormalizeJSON(input.Headers)
	input.SecretHeaders = storeutil.NormalizeJSON(input.SecretHeaders)
	if _, err := ModelProviderHeadersFromColumns(
		input.Headers,
		input.SecretHeaders,
		modelProviderAuthHeaders(input.AuthKind, input.AuthOptions)...,
	); err != nil {
		return modelProviderConfigUpdate{}, err
	}
	if err := validateModelProviderTimeoutMS("request_timeout_ms", input.RequestTimeoutMS); err != nil {
		return modelProviderConfigUpdate{}, err
	}
	if err := validateModelProviderTimeoutMS("idle_timeout_ms", input.IdleTimeoutMS); err != nil {
		return modelProviderConfigUpdate{}, err
	}
	if err := validateModelProviderAPIVariant(input.APIFormat, input.APIVariant); err != nil {
		return modelProviderConfigUpdate{}, err
	}
	if err := validateModelProviderAuthAPIVariant(input.AuthKind, input.APIVariant); err != nil {
		return modelProviderConfigUpdate{}, err
	}
	if err := validateModelProviderFallbackCredentials(
		input.CredentialSecretID,
		input.FallbackCredentialSecretIDs,
	); err != nil {
		return modelProviderConfigUpdate{}, err
	}
	if err := validateCredential(ctx, input.OrgID, input.CredentialSecretID, input.AuthKind); err != nil {
		return modelProviderConfigUpdate{}, err
	}
	return input, nil
}

func updateModelProviderConfigInputFromCurrent(
	current ModelProviderConfigRecord,
) modelProviderConfigUpdate {
	return modelProviderConfigUpdate{
		OrgID:                       current.OrgID,
		ID:                          current.ID,
		BaseURL:                     current.BaseURL,
		EndpointPath:                current.EndpointPath,
		RequestTimeoutMS:            current.RequestTimeoutMS,
		IdleTimeoutMS:               current.IdleTimeoutMS,
		AuthKind:                    current.AuthKind,
		AuthOptions:                 current.AuthOptions,
		CredentialSecretID:          current.CredentialSecretID,
		Headers:                     current.Headers,
		SecretHeaders:               current.SecretHeaders,
		APIFormat:                   current.APIFormat,
		APIVariant:                  current.APIVariant,
		FallbackCredentialSecretIDs: current.FallbackCredentialSecretIDs,
	}
}

func applyModelProviderConfigPatch(
	update *modelProviderConfigUpdate,
	current ModelProviderConfigRecord,
	patch PatchModelProviderConfigInput,
) {
	if patch.BaseURL != nil {
		update.BaseURL = *patch.BaseURL
	}
	if patch.EndpointPath != nil {
		update.EndpointPath = *patch.EndpointPath
	}
	if patch.RequestTimeoutMS != nil {
		update.RequestTimeoutMS = *patch.RequestTimeoutMS
	}
	if patch.IdleTimeoutMS != nil {
		update.IdleTimeoutMS = *patch.IdleTimeoutMS
	}
	if patch.AuthKind != nil {
		update.AuthKind = *patch.AuthKind
	}
	if patch.AuthOptions != nil {
		update.AuthOptions = *patch.AuthOptions
	} else if patch.AuthKind != nil && update.AuthKind != current.AuthKind {
		update.AuthOptions = DefaultModelProviderAuthOptions(current.APIFormat, update.AuthKind)
	}
	if patch.CredentialSecretID != nil {
		update.CredentialSecretID = *patch.CredentialSecretID
	}
	if patch.Headers != nil {
		update.Headers = *patch.Headers
	}
	if patch.SecretHeaders != nil {
		update.SecretHeaders = *patch.SecretHeaders
	}
	if patch.FallbackCredentialSecretIDs != nil {
		update.FallbackCredentialSecretIDs = *patch.FallbackCredentialSecretIDs
	}
}

func (s *Store) DeleteModelProviderConfig(
	ctx context.Context,
	orgID, id uuid.UUID,
) (ModelProviderConfigRecord, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ModelProviderConfigRecord{}, fmt.Errorf("begin delete model provider config: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := s.q.WithTx(tx)

	locked, err := qtx.LockModelProviderConfigForMutation(
		ctx,
		dbsqlc.LockModelProviderConfigForMutationParams{OrgID: orgID, ID: id},
	)
	if errors.Is(
		err,
		pgx.ErrNoRows,
	) {
		return ModelProviderConfigRecord{}, storeerr.ErrNotFound
	} else if err != nil {
		return ModelProviderConfigRecord{}, fmt.Errorf("lock model provider config for delete: %w", err)
	}
	if err := management.RequireTenant(
		management.Kind(locked.ManagementKind),
		"model providers",
	); err != nil {
		return ModelProviderConfigRecord{}, err
	}
	hasModels, err := qtx.ModelProviderConfigHasActiveModels(
		ctx,
		dbsqlc.ModelProviderConfigHasActiveModelsParams{OrgID: orgID, ID: id},
	)
	if err != nil {
		return ModelProviderConfigRecord{}, fmt.Errorf("check model provider config active models: %w", err)
	}
	if hasModels {
		return ModelProviderConfigRecord{}, fmt.Errorf("model provider config has active models: %w", storeerr.ErrConflict)
	}
	row, err := qtx.DeleteModelProviderConfig(
		ctx,
		dbsqlc.DeleteModelProviderConfigParams{OrgID: orgID, ID: id},
	)
	if err != nil {
		return ModelProviderConfigRecord{}, fmt.Errorf("delete model provider config: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return ModelProviderConfigRecord{}, fmt.Errorf("commit delete model provider config: %w", err)
	}
	return modelProviderConfigRecordFromSQLC(row), nil
}

func modelProviderConfigRecordFromSQLC(row dbsqlc.ModelProviderConfig) ModelProviderConfigRecord {
	return ModelProviderConfigRecord{
		ID:                          row.ID,
		OrgID:                       row.OrgID,
		ManagementKind:              management.Kind(row.ManagementKind),
		Name:                        row.Name,
		APIFormat:                   modelprotocol.APIFormat(row.ApiFormat),
		APIVariant:                  modelprotocol.APIVariant(row.ApiVariant),
		BaseURL:                     row.BaseUrl,
		EndpointPath:                row.EndpointPath,
		RequestTimeoutMS:            int(row.RequestTimeoutMs),
		IdleTimeoutMS:               int(row.IdleTimeoutMs),
		AuthKind:                    row.AuthKind,
		AuthOptions:                 storeutil.NormalizeJSON(row.AuthOptions),
		CredentialSecretID:          storeutil.IDFromPtr(row.CredentialSecretID),
		Headers:                     storeutil.NormalizeJSON(row.Headers),
		SecretHeaders:               storeutil.NormalizeJSON(row.SecretHeaders),
		FallbackCredentialSecretIDs: nonNilUUIDSlice(row.FallbackCredentialSecretIds),
		DeletedAt:                   row.DeletedAt,
		CreatedAt:                   row.CreatedAt,
		UpdatedAt:                   row.UpdatedAt,
	}
}

func modelProviderConfigRecordFromListSQLC(row dbsqlc.ListModelProviderConfigsRow) ModelProviderConfigRecord {
	return ModelProviderConfigRecord{
		ID:                          row.ID,
		OrgID:                       row.OrgID,
		ManagementKind:              management.Kind(row.ManagementKind),
		Name:                        row.Name,
		APIFormat:                   modelprotocol.APIFormat(row.ApiFormat),
		APIVariant:                  modelprotocol.APIVariant(row.ApiVariant),
		BaseURL:                     row.BaseUrl,
		EndpointPath:                row.EndpointPath,
		RequestTimeoutMS:            int(row.RequestTimeoutMs),
		IdleTimeoutMS:               int(row.IdleTimeoutMs),
		AuthKind:                    row.AuthKind,
		AuthOptions:                 storeutil.NormalizeJSON(row.AuthOptions),
		CredentialSecretID:          storeutil.IDFromPtr(row.CredentialSecretID),
		Headers:                     storeutil.NormalizeJSON(row.Headers),
		SecretHeaders:               storeutil.NormalizeJSON(row.SecretHeaders),
		FallbackCredentialSecretIDs: nonNilUUIDSlice(row.FallbackCredentialSecretIds),
		DeletedAt:                   row.DeletedAt,
		CreatedAt:                   row.CreatedAt,
		UpdatedAt:                   row.UpdatedAt,
	}
}
