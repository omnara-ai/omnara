package identitystore

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/authz"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

func (s *Store) AuthorizeProject(ctx context.Context, input AuthorizeProjectInput) (bool, error) {
	return AuthorizeProject(ctx, s.q, input)
}

func AuthorizeProject(ctx context.Context, q *dbsqlc.Queries, input AuthorizeProjectInput) (bool, error) {
	if input.Action == "" {
		return false, errors.New("action is required")
	}
	roles, err := projectRoles(ctx, q, input.Principal, input.OrgID, input.ProjectID)
	return ProjectRolesAllow(roles, input.Action), err
}

func (s *Store) ProjectRoles(
	ctx context.Context, principal PrincipalRecord, orgID, projectID uuid.UUID,
) ([]string, error) {
	return projectRoles(ctx, s.q, principal, orgID, projectID)
}

func projectRoles(
	ctx context.Context, q *dbsqlc.Queries, principal PrincipalRecord, orgID, projectID uuid.UUID,
) ([]string, error) {
	if principal.Type == "" || principal.ID == uuid.Nil {
		return nil, storeerr.ErrUnauthorized
	}
	if orgID == uuid.Nil {
		return nil, errors.New("org id is required")
	}
	if projectID == uuid.Nil {
		return nil, errors.New("project id is required")
	}
	if principal.OrgID != uuid.Nil && principal.OrgID != orgID {
		return nil, nil
	}
	userID, orgAPIKeyID := AccountPrincipalIDs(principal)
	if userID == nil && orgAPIKeyID == nil {
		return nil, nil
	}
	roles, err := q.ListProjectAuthorizationRolesForPrincipal(ctx, dbsqlc.ListProjectAuthorizationRolesForPrincipalParams{
		OrgID: orgID, ProjectID: projectID, UserID: userID, OrgApiKeyID: orgAPIKeyID,
	})
	if err != nil {
		return nil, fmt.Errorf("load project authorization roles: %w", err)
	}
	return roles, nil
}

func (s *Store) AuthorizeOrg(ctx context.Context, input AuthorizeOrgInput) (bool, error) {
	return AuthorizeOrg(ctx, s.q, input)
}

func AuthorizeOrg(ctx context.Context, q *dbsqlc.Queries, input AuthorizeOrgInput) (bool, error) {
	if input.Principal.Type == "" || input.Principal.ID == uuid.Nil {
		return false, storeerr.ErrUnauthorized
	}
	if input.OrgID == uuid.Nil {
		return false, errors.New("org id is required")
	}
	if input.Action == "" {
		return false, errors.New("action is required")
	}
	if !IsAccountPrincipal(input.Principal) {
		return false, nil
	}
	if input.Principal.OrgID != uuid.Nil && input.Principal.OrgID != input.OrgID {
		return false, nil
	}
	userID, orgAPIKeyID := AccountPrincipalIDs(input.Principal)
	if userID == nil && orgAPIKeyID == nil {
		return false, nil
	}
	role, err := q.GetOrgAuthorizationRoleForPrincipal(
		ctx,
		dbsqlc.GetOrgAuthorizationRoleForPrincipalParams{
			OrgID:       input.OrgID,
			UserID:      userID,
			OrgApiKeyID: orgAPIKeyID,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load org authorization role: %w", err)
	}
	return authz.OrgRoleAllows(role, input.Action), nil
}

func RequireOrgOwner(ctx context.Context, q *dbsqlc.Queries, orgID uuid.UUID, principal PrincipalRecord) error {
	owner, err := AuthorizeOrg(ctx, q, AuthorizeOrgInput{Principal: principal, OrgID: orgID, Action: OrgActionOwn})
	if err != nil {
		return err
	}
	if !owner {
		return storeerr.ErrUnauthorized
	}
	return nil
}

func (s *Store) HasOrgMembership(ctx context.Context, principal PrincipalRecord, orgID uuid.UUID) (bool, error) {
	if orgID == uuid.Nil || !IsAccountPrincipal(principal) {
		return false, nil
	}
	userID, orgAPIKeyID := AccountPrincipalIDs(principal)
	_, err := s.q.GetOrgAuthorizationRoleForPrincipal(
		ctx,
		dbsqlc.GetOrgAuthorizationRoleForPrincipalParams{
			OrgID:       orgID,
			UserID:      userID,
			OrgApiKeyID: orgAPIKeyID,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load org membership: %w", err)
	}
	return true, nil
}

type orgMembershipRow struct {
	ID   uuid.UUID
	Role string
}

func getOrgMembershipForPrincipalTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	orgID uuid.UUID,
	principal PrincipalRecord,
) (orgMembershipRow, error) {
	switch principal.Type {
	case authz.PrincipalUser:
		row, err := qtx.GetOrgMembershipForUser(
			ctx,
			dbsqlc.GetOrgMembershipForUserParams{OrgID: orgID, UserID: principal.ID},
		)
		if err != nil {
			return orgMembershipRow{}, err
		}
		return orgMembershipRow{ID: row.ID, Role: row.Role}, nil
	case authz.PrincipalOrgAPIKey:
		row, err := qtx.GetOrgMembershipForOrgAPIKey(
			ctx,
			dbsqlc.GetOrgMembershipForOrgAPIKeyParams{OrgID: orgID, OrgApiKeyID: principal.ID},
		)
		if err != nil {
			return orgMembershipRow{}, err
		}
		return orgMembershipRow{ID: row.ID, Role: row.Role}, nil
	default:
		return orgMembershipRow{}, pgx.ErrNoRows
	}
}

type PrincipalRoles struct {
	OrgRoles     []string
	ProjectRoles []string
}

func (s *Store) ListPrincipalRoles(ctx context.Context, principal PrincipalRecord) (PrincipalRoles, error) {
	if principal.Type == "" || principal.ID == uuid.Nil {
		return PrincipalRoles{}, storeerr.ErrUnauthorized
	}
	userID, orgAPIKeyID := AccountPrincipalIDs(principal)
	if userID == nil && orgAPIKeyID == nil {
		return PrincipalRoles{}, nil
	}
	rows, err := s.q.ListPrincipalRoles(ctx, dbsqlc.ListPrincipalRolesParams{
		UserID:      userID,
		OrgApiKeyID: orgAPIKeyID,
	})
	if err != nil {
		return PrincipalRoles{}, fmt.Errorf("list principal roles: %w", err)
	}
	roles := PrincipalRoles{}
	for _, row := range rows {
		switch row.Scope {
		case "org":
			roles.OrgRoles = append(roles.OrgRoles, row.Role)
		case "project":
			roles.ProjectRoles = append(roles.ProjectRoles, row.Role)
		}
	}
	return roles, nil
}
