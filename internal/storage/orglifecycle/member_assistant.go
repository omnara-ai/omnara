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
	membership := CurrentOrgMembership{
		Role: member.Role, CreatedAt: member.CreatedAt, AssistantSetupPending: member.SetupPending,
		WelcomePending: member.WelcomePending,
	}
	assistant, found, err := currentAssistant(ctx, s.q, principal, orgID, member.OmnaraAssistantAgentID)
	if found {
		membership.Assistant = &assistant
	}
	return membership, err
}

func currentAssistant(
	ctx context.Context, q *dbsqlc.Queries, principal identitystore.PrincipalRecord, orgID uuid.UUID, id *uuid.UUID,
) (MemberAssistant, bool, error) {
	if id == nil {
		return MemberAssistant{}, false, nil
	}
	agent, err := q.GetAssistantInOrg(ctx, dbsqlc.GetAssistantInOrgParams{OrgID: orgID, AgentID: *id})
	if errors.Is(err, pgx.ErrNoRows) {
		return MemberAssistant{}, false, nil
	}
	if err != nil {
		return MemberAssistant{}, false, err
	}
	readable, err := identitystore.AuthorizeProject(ctx, q, identitystore.AuthorizeProjectInput{
		Principal: principal, OrgID: orgID, ProjectID: agent.ProjectID, Action: identitystore.AgentActionRead,
	})
	if err != nil || !readable {
		return MemberAssistant{}, false, err
	}
	return MemberAssistant{AgentID: agent.ID, ProjectID: agent.ProjectID}, true, nil
}

func lockAssistantMember(ctx context.Context, q *dbsqlc.Queries, orgID, userID uuid.UUID) (*uuid.UUID, error) {
	if _, err := q.LockUserForKeyShare(ctx, dbsqlc.LockUserForKeyShareParams{ID: userID}); err != nil {
		return nil, err
	}
	if _, err := q.LockOrgForKeyShare(ctx, dbsqlc.LockOrgForKeyShareParams{ID: orgID}); err != nil {
		return nil, err
	}
	return q.LockMemberAssistant(ctx, dbsqlc.LockMemberAssistantParams{OrgID: orgID, UserID: userID})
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

func (s *Service) CreateAssistantAgent(ctx context.Context, input CreateAssistantAgentInput) (uuid.UUID, error) {
	if input.Principal.Type != identitystore.PrincipalTypeUser || input.Principal.ID == uuid.Nil ||
		input.Principal.BrowserSessionID == uuid.Nil {
		return uuid.Nil, storeerr.ErrUnauthorized
	}
	if input.ModelID == uuid.Nil || input.ProjectID == uuid.Nil || input.OrgID == uuid.Nil {
		return uuid.Nil, storeerr.InvalidRequest(errors.New("organization, project and model are required"))
	}
	return s.ensureAssistant(ctx, input, nil)
}

type assistantDefaults struct {
	providerID uuid.UUID
	order      map[string]int
	claim      *DefaultModelProviderProvisioningClaim
}

func (s *Service) ensureAssistant(
	ctx context.Context, input CreateAssistantAgentInput, defaults *assistantDefaults,
) (uuid.UUID, error) {
	return agentexecution.Retry(ctx, "create assistant", func(ctx context.Context) (uuid.UUID, error) {
		unit, err := s.cell.Begin(ctx)
		if err != nil {
			return uuid.Nil, err
		}
		defer func() { _ = unit.Rollback(ctx) }()
		if err := lifecyclelock.EnterActiveProject(ctx, unit.DB(), input.OrgID, input.ProjectID); err != nil {
			return uuid.Nil, err
		}
		q := dbsqlc.New(unit.DB())
		if defaults != nil && defaults.claim != nil {
			if err := lockDefaultModelProviderClaim(ctx, q, *defaults.claim); err != nil {
				return uuid.Nil, err
			}
		}
		id, err := s.ensureAssistantInUnit(ctx, unit, input, defaults)
		if err != nil {
			return uuid.Nil, err
		}
		if defaults != nil && defaults.claim != nil {
			if err := completeDefaultModelProviderProvisioningJob(ctx, q, *defaults.claim); err != nil {
				return uuid.Nil, err
			}
		}
		return id, unit.Commit(ctx, "create assistant agent")
	})
}

func (s *Service) ensureAssistantInUnit(
	ctx context.Context, unit *agentexecution.Unit, input CreateAssistantAgentInput, defaults *assistantDefaults,
) (uuid.UUID, error) {
	orgID, projectID, principal := input.OrgID, input.ProjectID, input.Principal
	q := dbsqlc.New(unit.DB())
	assigned, err := lockAssistantMember(ctx, q, orgID, principal.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, storeerr.ErrNotFound
	}
	if err != nil {
		return uuid.Nil, err
	}
	roles, err := identitystore.ProjectRoles(ctx, q, principal, orgID, projectID)
	if err != nil {
		return uuid.Nil, err
	}
	if !identitystore.ProjectRolesAllow(roles, identitystore.AgentActionOperate) {
		if defaults != nil {
			return uuid.Nil, nil
		}
		if !identitystore.ProjectRolesAllow(roles, identitystore.ProjectActionRead) {
			return uuid.Nil, storeerr.ErrNotFound
		}
		return uuid.Nil, storeerr.ErrUnauthorized
	}
	models := modelstore.ListProjectModelGrantsInput{OrgID: orgID, ProjectID: projectID}
	var order map[string]int
	if defaults != nil {
		if assigned != nil {
			return uuid.Nil, nil
		}
		models.ClusterProviderFilter = &defaults.providerID
		order = defaults.order
	} else {
		if err := s.identity.EnsureUserPrincipalStillActiveTx(ctx, unit.DB(), principal); err != nil {
			return uuid.Nil, err
		}
		current, found, err := currentAssistant(ctx, q, principal, orgID, assigned)
		if err != nil {
			return uuid.Nil, err
		}
		if found {
			return current.AgentID, nil
		}
		models.ConfiguredModelFilter = &input.ModelID
	}
	model, found, err := findAssistantModel(ctx, q, models, order)
	if err != nil {
		return uuid.Nil, err
	}
	if !found {
		if defaults != nil {
			return uuid.Nil, nil
		}
		return uuid.Nil, storeerr.Tag(storeerr.ErrConflict, errors.New("select a tool-capable model granted to this project"))
	}
	return s.launchAssistant(ctx, unit, input, model)
}

func (s *Service) launchAssistant(
	ctx context.Context, unit *agentexecution.Unit, input CreateAssistantAgentInput,
	model modelstore.ConfiguredModelSummaryRecord,
) (uuid.UUID, error) {
	compiled, err := compileAssistantPreset(model)
	if err != nil {
		return uuid.Nil, err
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
		return uuid.Nil, err
	}
	err = dbsqlc.New(unit.DB()).SetMemberAssistant(
		ctx,
		dbsqlc.SetMemberAssistantParams{OrgID: input.OrgID, UserID: input.Principal.ID, AgentID: launched.Agent.ID},
	)
	return launched.Agent.ID, err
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
