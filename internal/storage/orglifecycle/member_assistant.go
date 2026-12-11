package orglifecycle

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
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
	if member.OmnaraAssistantAgentID == nil {
		return membership, nil
	}
	agent, err := s.q.GetAssistantInOrg(ctx, dbsqlc.GetAssistantInOrgParams{
		OrgID: orgID, AgentID: *member.OmnaraAssistantAgentID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return membership, nil
	}
	if err != nil {
		return CurrentOrgMembership{}, err
	}
	readable, err := identitystore.AuthorizeProject(ctx, s.q, identitystore.AuthorizeProjectInput{
		Principal: principal, OrgID: orgID, ProjectID: agent.ProjectID, Action: identitystore.AgentActionRead,
	})
	if err != nil {
		return CurrentOrgMembership{}, err
	}
	if readable {
		membership.Assistant = &MemberAssistant{AgentID: agent.ID, ProjectID: agent.ProjectID}
	}
	return membership, nil
}

type UpdateCurrentOrgMembershipInput struct {
	Principal        identitystore.PrincipalRecord
	OrgID            uuid.UUID
	AssistantAgentID *uuid.UUID
	DismissWelcome   bool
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

func (s *Service) beginManualAssistantSetup(
	ctx context.Context,
	tx dbsqlc.DBTX,
	orgID uuid.UUID,
	principal identitystore.PrincipalRecord,
) error {
	if principal.Type != identitystore.PrincipalTypeUser || principal.ID == uuid.Nil ||
		principal.BrowserSessionID == uuid.Nil {
		return storeerr.ErrUnauthorized
	}
	q := dbsqlc.New(tx)
	if err := q.SupersedeDefaultAssistantSetup(ctx, dbsqlc.SupersedeDefaultAssistantSetupParams{
		OrganizationID: orgID, CreatorUserID: principal.ID,
	}); err != nil {
		return err
	}
	if _, err := lockAssistantMember(ctx, q, orgID, principal.ID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return storeerr.ErrNotFound
		}
		return err
	}
	return s.identity.EnsureUserPrincipalStillActiveTx(ctx, tx, principal)
}

func (s *Service) UpdateCurrentOrgMembership(ctx context.Context, input UpdateCurrentOrgMembershipInput) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if input.AssistantAgentID != nil {
		if err := s.setMemberAssistant(ctx, tx, input.Principal, input.OrgID, *input.AssistantAgentID); err != nil {
			return err
		}
	}
	if input.DismissWelcome {
		if err := dbsqlc.New(tx).DismissMemberWelcome(ctx, dbsqlc.DismissMemberWelcomeParams{
			OrgID: input.OrgID, UserID: input.Principal.ID,
		}); err != nil {
			return err
		}
		if err := s.identity.EnsureUserPrincipalStillActiveTx(ctx, tx, input.Principal); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Service) setMemberAssistant(
	ctx context.Context, tx pgx.Tx, principal identitystore.PrincipalRecord, orgID, agentID uuid.UUID,
) error {
	q := dbsqlc.New(tx)
	var projects []uuid.UUID
	if agentID != uuid.Nil {
		agent, err := q.GetAssistantInOrg(ctx, dbsqlc.GetAssistantInOrgParams{
			OrgID: orgID, AgentID: agentID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return storeerr.ErrNotFound
		}
		if err != nil {
			return err
		}
		if agent.State != "active" {
			return storeerr.ErrNotFound
		}
		projects = append(projects, agent.ProjectID)
	}
	if err := lifecyclelock.EnterActiveProjects(ctx, tx, orgID, projects); err != nil {
		return err
	}
	if err := s.beginManualAssistantSetup(ctx, tx, orgID, principal); err != nil {
		return err
	}
	if len(projects) != 0 {
		allowed, err := identitystore.AuthorizeProject(
			ctx,
			q,
			identitystore.AuthorizeProjectInput{
				Principal: principal,
				OrgID:     orgID,
				ProjectID: projects[0],
				Action:    identitystore.AgentActionRead,
			},
		)
		if err != nil {
			return err
		}
		if !allowed {
			return storeerr.ErrNotFound
		}
	}
	return q.SetMemberAssistant(
		ctx,
		dbsqlc.SetMemberAssistantParams{
			OrgID:   orgID,
			UserID:  principal.ID,
			AgentID: storeutil.IDFromNil(agentID),
		},
	)
}

type CreateAssistantAgentInput struct {
	Principal                 identitystore.PrincipalRecord
	OrgID, ProjectID, ModelID uuid.UUID
	IdempotencyKey            string
}

func (s *Service) CreateAssistantAgent(ctx context.Context, input CreateAssistantAgentInput) (uuid.UUID, error) {
	if input.ModelID == uuid.Nil || input.ProjectID == uuid.Nil || input.OrgID == uuid.Nil {
		return uuid.Nil, storeerr.InvalidRequest(errors.New("organization, project and model are required"))
	}
	return agentexecution.Retry(ctx, "create assistant", func(ctx context.Context) (uuid.UUID, error) {
		unit, err := s.cell.Begin(ctx)
		if err != nil {
			return uuid.Nil, err
		}
		defer func() { _ = unit.Rollback(ctx) }()
		tx := unit.DB()
		q := dbsqlc.New(tx)
		if err := lifecyclelock.EnterActiveProject(ctx, tx, input.OrgID, input.ProjectID); err != nil {
			return uuid.Nil, err
		}
		if err := s.beginManualAssistantSetup(ctx, tx, input.OrgID, input.Principal); err != nil {
			return uuid.Nil, err
		}
		roles, err := identitystore.ProjectRoles(ctx, q, input.Principal, input.OrgID, input.ProjectID)
		if err != nil {
			return uuid.Nil, err
		}
		if !identitystore.ProjectRolesAllow(roles, identitystore.AgentActionOperate) {
			if !identitystore.ProjectRolesAllow(roles, identitystore.ProjectActionRead) {
				return uuid.Nil, storeerr.ErrNotFound
			}
			return uuid.Nil, storeerr.ErrUnauthorized
		}
		var key string
		if input.IdempotencyKey != "" {
			key = fmt.Sprintf("assistant:%x", sha256.Sum256([]byte(input.Principal.ID.String()+":"+input.IdempotencyKey)))
			previous, err := q.GetAgentByIdempotencyKey(ctx, dbsqlc.GetAgentByIdempotencyKeyParams{
				ProjectID: input.ProjectID, IdempotencyKey: key,
			})
			if err == nil {
				if previous.OmnaraAssistantDefinitionVersion == nil {
					return uuid.Nil, storeerr.ErrIdempotencyConflict
				}
				return previous.ID, nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return uuid.Nil, err
			}
		}
		model, found, err := assistantModel(ctx, q, input.OrgID, input.ProjectID, input.ModelID)
		if err != nil {
			return uuid.Nil, err
		}
		if !found {
			return uuid.Nil, storeerr.Tag(
				storeerr.ErrConflict,
				errors.New("select a tool-capable model granted to this project"),
			)
		}
		id, err := s.launchAndSelectAssistant(ctx, unit, input.OrgID, input.ProjectID, input.Principal, model, key)
		if err != nil {
			return uuid.Nil, err
		}
		return id, unit.Commit(ctx, "create assistant agent")
	})
}

func (s *Service) launchAndSelectAssistant(
	ctx context.Context,
	unit *agentexecution.Unit,
	orgID, projectID uuid.UUID,
	principal identitystore.PrincipalRecord,
	model modelstore.ConfiguredModelSummaryRecord,
	key string,
) (uuid.UUID, error) {
	q := dbsqlc.New(unit.DB())
	compiled, err := compileAssistantPreset(model)
	if err != nil {
		return uuid.Nil, err
	}
	name := "Omnara assistant"
	launched, err := s.execution.LaunchAgentInUnit(ctx, unit, executionstore.LaunchAgentInput{
		ProjectID:      projectID,
		LaunchedBy:     principal,
		Name:           &name,
		IdempotencyKey: key,
		DerivedConfig: &executionstore.CreateAgentConfigInput{
			OrgID:                   orgID,
			ProjectID:               projectID,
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
	if !launched.Created {
		if launched.Agent.OmnaraAssistantDefinitionVersion == nil {
			return uuid.Nil, storeerr.ErrIdempotencyConflict
		}
		return launched.Agent.ID, nil
	}
	err = q.SetMemberAssistant(
		ctx,
		dbsqlc.SetMemberAssistantParams{OrgID: orgID, UserID: principal.ID, AgentID: &launched.Agent.ID},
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
