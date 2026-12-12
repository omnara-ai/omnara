package orglifecycle

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/resourcename"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/resourceguard"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

const (
	defaultModelProviderProvisioningClaimLease = 2 * time.Minute
	maximumDefaultModelProviderRetryDelay      = 24 * time.Hour
)

// ErrDefaultModelProviderProvisioningSuperseded means organization state made the job terminal.
var ErrDefaultModelProviderProvisioningSuperseded = errors.New(
	"default model provider provisioning was superseded by organization state",
)

type DefaultModelProviderProvisioningClaim struct {
	InstalledProviderID *uuid.UUID
	OrgID               uuid.UUID
	CreatorUserID       uuid.UUID
	ClaimToken          uuid.UUID
	Attempt             int32
}

type CompleteDefaultModelProviderProvisioningInput struct {
	Claim           DefaultModelProviderProvisioningClaim
	Template        modelstore.DefaultModelProviderTemplate
	CredentialValue string
}

type RetryDefaultModelProviderProvisioningInput struct {
	Claim DefaultModelProviderProvisioningClaim
	Delay time.Duration
}

func (s *Service) ClaimDefaultModelProviderProvisioning(
	ctx context.Context,
) (DefaultModelProviderProvisioningClaim, bool, error) {
	row, err := s.q.ClaimDefaultModelProviderProvisioning(
		ctx,
		dbsqlc.ClaimDefaultModelProviderProvisioningParams{
			ClaimLeaseSeconds: int64(defaultModelProviderProvisioningClaimLease / time.Second),
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return DefaultModelProviderProvisioningClaim{}, false, nil
	}
	if err != nil {
		return DefaultModelProviderProvisioningClaim{}, false, fmt.Errorf(
			"claim default model provider provisioning: %w",
			err,
		)
	}
	return defaultModelProviderProvisioningClaim(
		row.OrganizationID,
		row.CreatorUserID,
		row.ClaimToken,
		row.AttemptCount,
		row.InstalledProviderID,
	)
}

func (s *Service) ClaimDefaultModelProviderProvisioningForOrganization(
	ctx context.Context,
	organizationID uuid.UUID,
) (DefaultModelProviderProvisioningClaim, bool, error) {
	if organizationID == uuid.Nil {
		return DefaultModelProviderProvisioningClaim{}, false, errors.New("organization is required")
	}
	row, err := s.q.ClaimDefaultModelProviderProvisioningForOrganization(
		ctx,
		dbsqlc.ClaimDefaultModelProviderProvisioningForOrganizationParams{
			OrganizationID:    organizationID,
			ClaimLeaseSeconds: int64(defaultModelProviderProvisioningClaimLease / time.Second),
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return DefaultModelProviderProvisioningClaim{}, false, nil
	}
	if err != nil {
		return DefaultModelProviderProvisioningClaim{}, false, fmt.Errorf(
			"claim default model provider provisioning for organization: %w",
			err,
		)
	}
	return defaultModelProviderProvisioningClaim(
		row.OrganizationID,
		row.CreatorUserID,
		row.ClaimToken,
		row.AttemptCount,
		row.InstalledProviderID,
	)
}

func defaultModelProviderProvisioningClaim(
	organizationID, creatorUserID uuid.UUID,
	claimToken *uuid.UUID,
	attempt int32,
	installedProviderID *uuid.UUID,
) (DefaultModelProviderProvisioningClaim, bool, error) {
	if claimToken == nil || *claimToken == uuid.Nil || attempt <= 0 {
		return DefaultModelProviderProvisioningClaim{}, false, storeerr.ErrStateTransitionConflict
	}
	return DefaultModelProviderProvisioningClaim{
		OrgID:               organizationID,
		CreatorUserID:       creatorUserID,
		ClaimToken:          *claimToken,
		Attempt:             attempt,
		InstalledProviderID: installedProviderID,
	}, true, nil
}

func (s *Service) CompleteDefaultModelProviderProvisioning(
	ctx context.Context,
	input CompleteDefaultModelProviderProvisioningInput,
) error {
	if !validDefaultModelProviderProvisioningClaim(input.Claim) {
		return errors.New("valid default model provider provisioning claim is required")
	}
	if input.Claim.InstalledProviderID != nil {
		return s.finishDefaultAssistant(ctx, input.Claim, assistantModelOrder(input.Template))
	}
	prepared, err := modelstore.PrepareDefaultModelProviderTemplate(input.Template, s.endpointAllowlist)
	if err != nil {
		return fmt.Errorf("default model provider %q: %w", input.Template.Name, err)
	}
	credentialValue := strings.TrimSpace(input.CredentialValue)
	if credentialValue == "" {
		return errors.New("default model provider credential is required")
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin default model provider provisioning completion: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := s.q.WithTx(tx)
	defaultProject, projectErr := qtx.GetProjectByIdempotencyKey(
		ctx,
		dbsqlc.GetProjectByIdempotencyKeyParams{
			OrgID:          input.Claim.OrgID,
			IdempotencyKey: identitystore.DefaultProjectKey,
		},
	)
	if projectErr != nil && !errors.Is(projectErr, pgx.ErrNoRows) {
		return fmt.Errorf("load default project: %w", projectErr)
	}
	if errors.Is(projectErr, pgx.ErrNoRows) {
		if err := lifecyclelock.EnterActiveOrganization(ctx, tx, input.Claim.OrgID); err != nil {
			return err
		}
	} else {
		if err := lifecyclelock.EnterActiveProject(
			ctx,
			tx,
			input.Claim.OrgID,
			defaultProject.ID,
		); err != nil {
			if !errors.Is(err, storeerr.ErrNotFound) {
				return err
			}
			projectErr = pgx.ErrNoRows
		}
	}
	if _, err := lockDefaultModelProviderClaim(ctx, qtx, input.Claim); err != nil {
		return err
	}
	if _, err := qtx.GetModelProviderConfigByName(
		ctx,
		dbsqlc.GetModelProviderConfigByNameParams{
			OrgID: input.Claim.OrgID,
			Name:  prepared.Name,
		},
	); err == nil {
		return finishSupersededDefaultModelProviderProvisioning(
			ctx,
			tx,
			qtx,
			input.Claim,
			fmt.Sprintf("model provider %q already exists", prepared.Name),
		)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("load default model provider %q: %w", prepared.Name, err)
	}
	if errors.Is(projectErr, pgx.ErrNoRows) {
		return finishSupersededDefaultModelProviderProvisioning(
			ctx,
			tx,
			qtx,
			input.Claim,
			"default project is missing",
		)
	}
	credentialNameID, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("generate default model provider credential name: %w", err)
	}
	prepared.CredentialSecretName = defaultModelProviderCredentialName(
		prepared.CredentialSecretName,
		credentialNameID,
	)
	providerID, err := s.installDefaultModelProviderTx(
		ctx,
		tx,
		input.Claim.OrgID,
		defaultProject.ID,
		input.Claim.CreatorUserID,
		prepared,
		credentialValue,
	)
	if err != nil {
		return err
	}
	if err := qtx.MarkDefaultModelProviderInstalled(
		ctx,
		dbsqlc.MarkDefaultModelProviderInstalledParams{
			OrganizationID: input.Claim.OrgID,
			ProviderID:     providerID,
			ClaimToken:     input.Claim.ClaimToken,
		},
	); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit default model provider provisioning completion: %w", err)
	}
	input.Claim.InstalledProviderID = &providerID
	return s.finishDefaultAssistant(ctx, input.Claim, assistantModelOrder(prepared))
}

func defaultModelProviderCredentialName(base string, id uuid.UUID) string {
	suffix := "-" + base64.RawURLEncoding.EncodeToString(id[:])
	prefixRunes := []rune(base)
	maximumPrefix := resourcename.MaxCodePoints - len([]rune(suffix))
	prefix := strings.TrimRight(string(prefixRunes[:min(len(prefixRunes), maximumPrefix)]), " ")
	return prefix + suffix
}

func finishSupersededDefaultModelProviderProvisioning(
	ctx context.Context,
	tx pgx.Tx,
	qtx *dbsqlc.Queries,
	claim DefaultModelProviderProvisioningClaim,
	reason string,
) error {
	if err := completeDefaultModelProviderProvisioningJob(ctx, qtx, claim); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit superseded default model provider provisioning: %w", err)
	}
	return fmt.Errorf("%w: %s", ErrDefaultModelProviderProvisioningSuperseded, reason)
}

func completeDefaultModelProviderProvisioningJob(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	claim DefaultModelProviderProvisioningClaim,
) error {
	rows, err := qtx.CompleteDefaultModelProviderProvisioning(
		ctx,
		dbsqlc.CompleteDefaultModelProviderProvisioningParams{
			OrganizationID: claim.OrgID,
			ClaimToken:     claim.ClaimToken,
		},
	)
	if err != nil {
		return fmt.Errorf("complete default model provider provisioning job: %w", err)
	}
	if rows != 1 {
		return storeerr.ErrStateTransitionConflict
	}
	return nil
}

func (s *Service) RetryDefaultModelProviderProvisioning(
	ctx context.Context,
	input RetryDefaultModelProviderProvisioningInput,
) error {
	if !validDefaultModelProviderProvisioningClaim(input.Claim) ||
		input.Delay < time.Second || input.Delay > maximumDefaultModelProviderRetryDelay {
		return errors.New("valid default model provider provisioning claim and retry delay are required")
	}
	rows, err := s.q.RetryDefaultModelProviderProvisioning(
		ctx,
		dbsqlc.RetryDefaultModelProviderProvisioningParams{
			RetryDelaySeconds: int64(input.Delay / time.Second),
			OrganizationID:    input.Claim.OrgID,
			ClaimToken:        input.Claim.ClaimToken,
		},
	)
	if err != nil {
		return fmt.Errorf("retry default model provider provisioning: %w", err)
	}
	if rows != 1 {
		return storeerr.ErrStateTransitionConflict
	}
	return nil
}

func validDefaultModelProviderProvisioningClaim(claim DefaultModelProviderProvisioningClaim) bool {
	return claim.OrgID != uuid.Nil && claim.CreatorUserID != uuid.Nil &&
		claim.ClaimToken != uuid.Nil && claim.Attempt > 0
}

func (s *Service) installDefaultModelProviderTx(
	ctx context.Context,
	tx pgx.Tx,
	orgID, defaultProjectID, createdByUserID uuid.UUID,
	template modelstore.DefaultModelProviderTemplate,
	credentialValue string,
) (uuid.UUID, error) {
	credential, _, err := s.secrets.CreateTx(ctx, tx, secretstore.CreateSecretInput{
		OrgID:          orgID,
		ManagementKind: management.Cluster,
		OwnerKind:      secretstore.SecretOwnerOrg,
		Name:           template.CredentialSecretName,
		Material:       secrets.GenericMaterial{Value: credentialValue},
		Actor:          identitystore.NewUserPrincipal(createdByUserID),
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("create default model provider credential: %w", err)
	}
	providerID, err := s.models.ProvisionDefaultTx(
		ctx,
		tx,
		orgID,
		defaultProjectID,
		createdByUserID,
		credential.ID,
		template,
	)
	if err != nil {
		return uuid.Nil, fmt.Errorf("provision default model provider: %w", err)
	}
	return providerID, nil
}

func lockDefaultModelProviderClaim(
	ctx context.Context, q *dbsqlc.Queries, claim DefaultModelProviderProvisioningClaim,
) (bool, error) {
	assistantPending, err := q.LockDefaultModelProviderProvisioning(ctx, dbsqlc.LockDefaultModelProviderProvisioningParams{
		OrganizationID: claim.OrgID, ClaimToken: claim.ClaimToken,
		CreatorUserID: claim.CreatorUserID, InstalledProviderID: claim.InstalledProviderID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, storeerr.ErrStateTransitionConflict
	}
	return assistantPending, err
}

func (s *Service) finishDefaultAssistant(
	ctx context.Context,
	claim DefaultModelProviderProvisioningClaim,
	order map[string]int,
) error {
	_, err := agentexecution.Retry(ctx, "bootstrap default assistant", func(ctx context.Context) (struct{}, error) {
		return struct{}{}, s.finishDefaultAssistantOnce(ctx, claim, order)
	})
	if errors.Is(err, resourceguard.ErrLimitExceeded) || errors.Is(err, storeerr.ErrManagedWorkAdmissionDenied) ||
		errors.Is(err, storeerr.ErrNotFound) {
		return completeDefaultModelProviderProvisioningJob(ctx, s.q, claim)
	}
	return err
}

func (s *Service) finishDefaultAssistantOnce(
	ctx context.Context,
	claim DefaultModelProviderProvisioningClaim,
	order map[string]int,
) error {
	unit, err := s.cell.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = unit.Rollback(ctx) }()
	tx := unit.DB()
	q := dbsqlc.New(tx)
	project, err := q.GetProjectByIdempotencyKey(
		ctx,
		dbsqlc.GetProjectByIdempotencyKeyParams{OrgID: claim.OrgID, IdempotencyKey: identitystore.DefaultProjectKey},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return storeerr.ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := lifecyclelock.EnterActiveProject(ctx, tx, claim.OrgID, project.ID); err != nil {
		return err
	}
	pending, err := lockDefaultModelProviderClaim(ctx, q, claim)
	if err != nil {
		return err
	}
	if pending {
		if err := s.createDefaultAssistant(ctx, unit, q, claim, order, project.ID); err != nil {
			return err
		}
	}
	if err := completeDefaultModelProviderProvisioningJob(ctx, q, claim); err != nil {
		return err
	}
	return unit.Commit(ctx, "complete default assistant setup")
}

func (s *Service) createDefaultAssistant(
	ctx context.Context,
	unit *agentexecution.Unit,
	q *dbsqlc.Queries,
	claim DefaultModelProviderProvisioningClaim,
	order map[string]int,
	projectID uuid.UUID,
) error {
	selected, err := lockAssistantMember(ctx, q, claim.OrgID, claim.CreatorUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return storeerr.ErrNotFound
	}
	if err != nil || selected != nil {
		return err
	}
	actor := identitystore.NewUserPrincipal(claim.CreatorUserID)
	allowed, err := identitystore.AuthorizeProject(
		ctx,
		q,
		identitystore.AuthorizeProjectInput{
			Principal: actor,
			OrgID:     claim.OrgID,
			ProjectID: projectID,
			Action:    identitystore.AgentActionOperate,
		},
	)
	if err != nil || !allowed {
		return err
	}
	model, found, err := findAssistantModel(
		ctx,
		q,
		modelstore.ListProjectModelGrantsInput{
			OrgID:                 claim.OrgID,
			ProjectID:             projectID,
			ClusterProviderFilter: claim.InstalledProviderID,
		},
		order,
	)
	if err != nil || !found {
		return err
	}
	_, err = s.launchAndSelectAssistant(ctx, unit, claim.OrgID, projectID, actor, model, "")
	return err
}

func assistantModelOrder(template modelstore.DefaultModelProviderTemplate) map[string]int {
	order := make(map[string]int, len(template.Models))
	if template.AssistantModel != "" {
		order[template.AssistantModel] = 0
	}
	for _, model := range template.Models {
		if model.Name != template.AssistantModel && (model.SupportsTools == nil || *model.SupportsTools) {
			order[model.Name] = len(order)
		}
	}
	return order
}
