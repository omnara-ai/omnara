package orglifecycle

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type MemberAssistant struct {
	AgentID   uuid.UUID
	ProjectID uuid.UUID
}

type CurrentOrgMembership struct {
	Role                  string
	CreatedAt             time.Time
	Assistant             *MemberAssistant
	AssistantSetupPending bool
	WelcomePending        bool
}

func (s *Service) GetCurrentOrgMembership(
	ctx context.Context,
	principal identitystore.PrincipalRecord,
	orgID uuid.UUID,
) (CurrentOrgMembership, error) {
	if principal.Type != identitystore.PrincipalTypeUser || principal.ID == uuid.Nil {
		return CurrentOrgMembership{}, storeerr.ErrUnauthorized
	}
	member, err := s.q.GetMemberAssistant(ctx, dbsqlc.GetMemberAssistantParams{OrgID: orgID, UserID: principal.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return CurrentOrgMembership{}, storeerr.ErrNotFound
	}
	if err != nil {
		return CurrentOrgMembership{}, err
	}
	return CurrentOrgMembership{
		Role:                  member.Role,
		CreatedAt:             member.CreatedAt,
		Assistant:             readableAssistant(member),
		AssistantSetupPending: member.SetupPending,
		WelcomePending:        member.WelcomePending,
	}, nil
}

func readableAssistant(member dbsqlc.GetMemberAssistantRow) *MemberAssistant {
	if member.AssistantID == nil || member.AssistantProjectID == nil ||
		!identitystore.ProjectRolesAllow(member.AssistantRoles, identitystore.AgentActionRead) {
		return nil
	}
	return &MemberAssistant{AgentID: *member.AssistantID, ProjectID: *member.AssistantProjectID}
}

func lockAssistantMemberships(ctx context.Context, q *dbsqlc.Queries, input CreateAssistantAgentInput) (bool, error) {
	orgID, userID := input.OrgID, input.Principal.ID
	if _, err := q.LockUserForKeyShare(ctx, dbsqlc.LockUserForKeyShareParams{ID: userID}); err != nil {
		return false, err
	}
	if _, err := q.LockOrgForKeyShare(ctx, dbsqlc.LockOrgForKeyShareParams{ID: orgID}); err != nil {
		return false, err
	}
	member, err := q.LockMemberAssistant(ctx, dbsqlc.LockMemberAssistantParams{OrgID: orgID, UserID: userID})
	if err != nil {
		return false, err
	}
	err = q.LockAssistantProjectMembership(ctx, dbsqlc.LockAssistantProjectMembershipParams{
		ProjectID: input.ProjectID, OrgMembershipID: member.ID,
	})
	return member.OmnaraAssistantAgentID != nil, err
}

func (s *Service) DismissMemberWelcome(
	ctx context.Context, principal identitystore.PrincipalRecord, orgID uuid.UUID,
) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := dbsqlc.New(tx).DismissMemberWelcome(ctx, dbsqlc.DismissMemberWelcomeParams{
		OrgID: orgID, UserID: principal.ID,
	}); err != nil {
		return err
	}
	if err := s.identity.EnsureUserPrincipalStillActiveTx(ctx, tx, principal); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type CreateAssistantAgentInput struct {
	Principal                 identitystore.PrincipalRecord
	OrgID, ProjectID, ModelID uuid.UUID
}

func (s *Service) CreateAssistantAgent(ctx context.Context, input CreateAssistantAgentInput) (MemberAssistant, error) {
	if input.Principal.Type != identitystore.PrincipalTypeUser || input.Principal.ID == uuid.Nil ||
		input.Principal.BrowserSessionID == uuid.Nil {
		return MemberAssistant{}, storeerr.ErrUnauthorized
	}
	if input.ModelID == uuid.Nil || input.ProjectID == uuid.Nil || input.OrgID == uuid.Nil {
		return MemberAssistant{}, storeerr.InvalidRequest(errors.New("organization, project and model are required"))
	}
	return s.ensureAssistant(ctx, input, nil)
}

func (s *Service) SetupDefaultAssistant(
	ctx context.Context, orgID, userID uuid.UUID, template modelstore.DefaultModelProviderTemplate,
) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	project, err := s.q.GetProjectByIdempotencyKey(ctx, dbsqlc.GetProjectByIdempotencyKeyParams{
		OrgID: orgID, IdempotencyKey: identitystore.DefaultProjectKey,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.ensureAssistant(ctx, CreateAssistantAgentInput{
		Principal: identitystore.NewUserPrincipal(userID), OrgID: orgID, ProjectID: project.ID,
	}, &template)
	return err
}

func assistantModelOrder(template modelstore.DefaultModelProviderTemplate) map[string]int {
	order := make(map[string]int, len(template.Models))
	if template.AssistantModel != "" {
		order[template.AssistantModel] = 0
	}
	for _, model := range template.Models {
		if model.Name != template.AssistantModel {
			order[model.Name] = len(order)
		}
	}
	return order
}

func (s *Service) ensureAssistant(
	ctx context.Context, input CreateAssistantAgentInput, defaults *modelstore.DefaultModelProviderTemplate,
) (MemberAssistant, error) {
	return agentexecution.Retry(ctx, "create assistant", func(ctx context.Context) (MemberAssistant, error) {
		unit, err := s.cell.Begin(ctx)
		if err != nil {
			return MemberAssistant{}, err
		}
		defer func() { _ = unit.Rollback(ctx) }()
		if err := lifecyclelock.EnterActiveProject(ctx, unit.DB(), input.OrgID, input.ProjectID); err != nil {
			return MemberAssistant{}, err
		}
		assistant, err := s.ensureAssistantInUnit(ctx, unit, input, defaults)
		if err != nil {
			return MemberAssistant{}, err
		}
		return assistant, unit.Commit(ctx, "create assistant agent")
	})
}

func (s *Service) ensureAssistantInUnit(
	ctx context.Context, unit *agentexecution.Unit, input CreateAssistantAgentInput,
	defaults *modelstore.DefaultModelProviderTemplate,
) (MemberAssistant, error) {
	orgID, projectID, principal := input.OrgID, input.ProjectID, input.Principal
	q := dbsqlc.New(unit.DB())
	assigned, err := lockAssistantMemberships(ctx, q, input)
	if errors.Is(err, pgx.ErrNoRows) {
		return MemberAssistant{}, storeerr.ErrNotFound
	}
	if err != nil {
		return MemberAssistant{}, err
	}
	if defaults != nil && assigned {
		return MemberAssistant{}, nil
	}
	member, err := q.GetMemberAssistant(ctx, dbsqlc.GetMemberAssistantParams{
		OrgID: orgID, UserID: principal.ID, RequestedProjectID: &projectID,
	})
	if err != nil {
		return MemberAssistant{}, err
	}
	if !identitystore.ProjectRolesAllow(member.RequestedRoles, identitystore.AgentActionOperate) {
		if defaults != nil {
			return MemberAssistant{}, nil
		}
		if !identitystore.ProjectRolesAllow(member.RequestedRoles, identitystore.ProjectActionRead) {
			return MemberAssistant{}, storeerr.ErrNotFound
		}
		return MemberAssistant{}, storeerr.ErrUnauthorized
	}
	models := modelstore.ListProjectModelGrantsInput{OrgID: orgID, ProjectID: projectID}
	var order map[string]int
	if defaults != nil {
		models.ClusterProviderName = &defaults.Name
		order = assistantModelOrder(*defaults)
	} else {
		if err := s.identity.EnsureUserPrincipalStillActiveTx(ctx, unit.DB(), principal); err != nil {
			return MemberAssistant{}, err
		}
		if current := readableAssistant(member); current != nil {
			return *current, nil
		}
		models.ConfiguredModelFilter = &input.ModelID
	}
	model, found, err := findAssistantModel(ctx, q, models, order)
	if err != nil {
		return MemberAssistant{}, err
	}
	if !found {
		if defaults != nil {
			return MemberAssistant{}, nil
		}
		return MemberAssistant{}, storeerr.Tag(storeerr.ErrConflict,
			errors.New("select a tool-capable model granted to this project"))
	}
	return s.launchAssistant(ctx, unit, input, model)
}

func (s *Service) launchAssistant(
	ctx context.Context, unit *agentexecution.Unit, input CreateAssistantAgentInput,
	model modelstore.ConfiguredModelSummaryRecord,
) (MemberAssistant, error) {
	compiled, err := compileAssistantPreset(model)
	if err != nil {
		return MemberAssistant{}, err
	}
	name := "Omnara assistant"
	launched, err := s.execution.LaunchAgentInUnit(ctx, unit, executionstore.LaunchAgentInput{
		ProjectID:  input.ProjectID,
		LaunchedBy: input.Principal,
		Name:       &name,
		DerivedConfig: &executionstore.CreateAgentConfigInput{
			OrgID:                   input.OrgID,
			ProjectID:               input.ProjectID,
			Source:                  compiled.Source,
			SourceFormat:            string(compiled.SourceFormat),
			ConfiguredModelID:       model.ID,
			CompiledDefinition:      compiled.CanonicalJSON,
			EffectiveDefinitionHash: compiled.Hash,
		},
		AssistantDefinitionVersion: AssistantDefinitionVersion,
	})
	if err != nil {
		return MemberAssistant{}, err
	}
	err = dbsqlc.New(unit.DB()).SetMemberAssistant(
		ctx,
		dbsqlc.SetMemberAssistantParams{OrgID: input.OrgID, UserID: input.Principal.ID, AgentID: launched.Agent.ID},
	)
	return MemberAssistant{AgentID: launched.Agent.ID, ProjectID: input.ProjectID}, err
}

func assistantModel(
	ctx context.Context,
	q *dbsqlc.Queries,
	orgID, projectID, modelID uuid.UUID,
) (modelstore.ConfiguredModelSummaryRecord, bool, error) {
	return findAssistantModel(
		ctx,
		q,
		modelstore.ListProjectModelGrantsInput{OrgID: orgID, ProjectID: projectID, ConfiguredModelFilter: &modelID},
		nil,
	)
}

func findAssistantModel(
	ctx context.Context,
	q *dbsqlc.Queries,
	input modelstore.ListProjectModelGrantsInput,
	order map[string]int,
) (modelstore.ConfiguredModelSummaryRecord, bool, error) {
	input.Limit = 100
	input.List = listing.Options{SortField: "created_at"}
	var best modelstore.ConfiguredModelSummaryRecord
	bestRank := len(order) + 1
	for {
		page, err := modelstore.ListProjectModelGrants(ctx, q, input)
		if err != nil {
			return modelstore.ConfiguredModelSummaryRecord{}, false, err
		}
		for _, grant := range page.Grants {
			if grant.Effective == nil || !grant.Effective.SupportsTools {
				continue
			}
			rank, listed := order[grant.Model.Name]
			if !listed {
				rank = len(order)
			}
			if rank == 0 {
				return grant.Model, true, nil
			}
			if rank < bestRank {
				best, bestRank = grant.Model, rank
			}
		}
		if !page.HasMore {
			return best, best.ID != uuid.Nil, nil
		}
		input.List.After = page.Next
	}
}
