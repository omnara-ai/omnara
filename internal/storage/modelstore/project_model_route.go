package modelstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

// ProjectModelRoute pairs a pinned revision with the provider and project
// policy visible at resolution time. Resolve again for every attempt.
type ProjectModelRoute struct {
	Revision ConfiguredModelRevisionRecord
	Provider ModelProviderConfigRecord
	Grant    ProjectModelGrantRecord
}

func (s *Store) GetProjectModelRoute(
	ctx context.Context, orgID, projectID, revisionID uuid.UUID,
) (ProjectModelRoute, error) {
	row, err := s.q.GetProjectModelRoute(ctx, dbsqlc.GetProjectModelRouteParams{
		OrgID: orgID, ProjectID: projectID, RevisionID: revisionID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ProjectModelRoute{}, storeerr.ErrNotFound
	}
	if err != nil {
		return ProjectModelRoute{}, fmt.Errorf("get project model route: %w", err)
	}
	if row.GrantID == nil {
		return ProjectModelRoute{}, storeerr.ErrModelGrantUnavailable
	}
	return ProjectModelRoute{
		Revision: configuredModelRevisionRecordFromSQLC(dbsqlc.ConfiguredModelRevision{
			ID: row.ID, OrgID: row.OrgID, ConfiguredModelID: row.ConfiguredModelID,
			ModelProviderConfigID: row.ModelProviderConfigID, ProviderModelSlug: row.ProviderModelSlug,
			ContextWindowTokens: row.ContextWindowTokens, MaxOutputTokens: row.MaxOutputTokens,
			DefaultMaxOutputTokens: row.DefaultMaxOutputTokens, DefaultCacheRetention: row.DefaultCacheRetention,
			SupportsTools: row.SupportsTools, SupportsReasoning: row.SupportsReasoning,
			DefaultReasoningEffort: row.DefaultReasoningEffort, SupportedReasoningEfforts: row.SupportedReasoningEfforts,
			InputModalities: row.InputModalities, OutputModalities: row.OutputModalities,
			ApiVariantOptions: row.ApiVariantOptions, CreatedAt: row.CreatedAt, Pricing: row.Pricing,
		}),
		Provider: modelProviderConfigRecordFromSQLC(dbsqlc.ModelProviderConfig{
			ID: row.ModelProviderConfigID, OrgID: row.OrgID, ManagementKind: row.ManagementKind, Name: row.Name,
			ApiFormat: row.ApiFormat, ApiVariant: row.ApiVariant, BaseUrl: row.BaseUrl, EndpointPath: row.EndpointPath,
			RequestTimeoutMs: row.RequestTimeoutMs, IdleTimeoutMs: row.IdleTimeoutMs,
			AuthKind: row.AuthKind, AuthOptions: row.AuthOptions, CredentialSecretID: row.CredentialSecretID,
			Headers: row.Headers, SecretHeaders: row.SecretHeaders, FallbackCredentialSecretIds: row.FallbackCredentialSecretIds,
			CreatedAt: row.ProviderCreatedAt, UpdatedAt: row.ProviderUpdatedAt,
		}),
		Grant: projectModelGrantRecordFromActiveSQLC(dbsqlc.ProjectModelGrant{
			ID: *row.GrantID, OrgID: row.OrgID, ProjectID: projectID, ConfiguredModelID: row.ConfiguredModelID,
			ContextWindowTokens: row.GrantContextWindowTokens, MaxOutputTokens: row.GrantMaxOutputTokens,
			DefaultMaxOutputTokens: row.GrantDefaultMaxOutputTokens, DefaultCacheRetention: row.GrantDefaultCacheRetention,
			SupportsTools: row.GrantSupportsTools, SupportsReasoning: row.GrantSupportsReasoning,
			DefaultReasoningEffort:    storeutil.ValueOrZero(row.GrantDefaultReasoningEffort),
			SupportedReasoningEfforts: row.GrantSupportedReasoningEfforts,
			InputModalities:           row.GrantInputModalities, OutputModalities: row.GrantOutputModalities,
			CreatedAt: storeutil.ValueOrZero(row.GrantCreatedAt), UpdatedAt: storeutil.ValueOrZero(row.GrantUpdatedAt),
		}),
	}, nil
}
