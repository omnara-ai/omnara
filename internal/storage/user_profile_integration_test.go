//go:build integration

package storage

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/stretchr/testify/require"
)

func TestListOrgMembershipsForUser(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	now := time.Date(2026, 5, 20, 9, 0, 0, 0, time.UTC)

	user, err := store.CreateVerifiedUser(ctx,
		CreateVerifiedUserInput{Email: "member@example.com", DisplayName: "Member"})
	require.NoError(t, err, "create user")

	alphaOrgID := testID("org_alpha")
	_, err = store.pool.Exec(ctx, `INSERT INTO orgs(id, name, created_at, updated_at) VALUES ($1, 'Alpha Org', $2, $2)`,
		alphaOrgID, now)
	require.NoError(t, err, "seed alpha org")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: user.ID, Role: "owner"})
	require.NoError(t, err, "add owner membership")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: alphaOrgID, UserID: user.ID, Role: "member"})
	require.NoError(t, err, "add member membership")

	other, err := store.CreateVerifiedUser(ctx,
		CreateVerifiedUserInput{Email: "elsewhere@example.com", DisplayName: "Elsewhere"})
	require.NoError(t, err, "create other user")
	otherOrgID := testID("org_other")
	_, err = store.pool.Exec(ctx, `INSERT INTO orgs(id, name, created_at, updated_at) VALUES ($1, 'Zeta Org', $2, $2)`,
		otherOrgID, now)
	require.NoError(t, err, "seed other org")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: otherOrgID, UserID: other.ID, Role: "owner"})
	require.NoError(t, err, "add other membership")

	memberships, err := store.Identity().ListOrgMembershipsForUser(ctx, user.ID)
	require.NoError(t, err, "list org memberships")
	require.Len(t, memberships, 2, "expected exactly the caller's 2 memberships")
	if memberships[0].OrgName != "Alpha Org" || memberships[0].Role != "member" || memberships[0].OrgID != alphaOrgID {
		t.Fatalf("first membership = %+v, want Alpha Org/member/%s", memberships[0], alphaOrgID)
	}
	if memberships[1].OrgName != "Test Org" || memberships[1].Role != "owner" || memberships[1].OrgID != testOrgID {
		t.Fatalf("second membership = %+v, want Test Org/owner/%s", memberships[1], testOrgID)
	}
}

func TestGetUserAndPrimaryVerifiedUserEmail(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)

	withEmail, err := store.CreateVerifiedUser(ctx,
		CreateVerifiedUserInput{Email: "primary@example.com", DisplayName: "Primary"})
	require.NoError(t, err, "create user")
	got, err := store.Identity().GetUser(ctx, withEmail.ID)
	require.NoError(t, err, "get user")
	require.Equal(t, withEmail.ID, got.ID, "unexpected user: %+v", got)
	require.Equal(t, "Primary", got.DisplayName, "unexpected user: %+v", got)
	email, err := store.Identity().PrimaryVerifiedUserEmail(ctx, withEmail.ID)
	require.NoError(t, err, "primary email")
	require.Equal(t, "primary@example.com", email, "primary email")

	noEmail, err := store.Identity().CreateUser(ctx, identitystore.CreateUserInput{DisplayName: "No Email"})
	require.NoError(t, err, "create no-email user")
	email, err = store.Identity().PrimaryVerifiedUserEmail(ctx, noEmail.ID)
	require.NoError(t, err, "primary email (none)")
	require.Equal(t, "", email, "expected empty primary email")

	splitUser, err := store.Identity().CreateUser(ctx, identitystore.CreateUserInput{DisplayName: "Split"})
	require.NoError(t, err, "create split user")
	_, err = store.Identity().CreateUserEmail(ctx, identitystore.CreateUserEmailInput{
		UserID:    splitUser.ID,
		Email:     "unverified-primary@example.com",
		IsPrimary: true,
	})
	require.NoError(t, err, "create unverified primary email")
	_, err = store.Identity().CreateUserEmail(ctx, identitystore.CreateUserEmailInput{
		UserID:    splitUser.ID,
		Email:     "verified-secondary@example.com",
		Verified:  true,
		IsPrimary: false,
	})
	require.NoError(t, err, "create verified secondary email")
	email, err = store.Identity().PrimaryVerifiedUserEmail(ctx, splitUser.ID)
	require.NoError(t, err, "primary email (unverified primary)")
	require.Equal(t, "", email, "expected empty email when primary is unverified")
	emails, err := store.Identity().PrimaryVerifiedUserEmails(ctx, []uuid.UUID{withEmail.ID, noEmail.ID, splitUser.ID})
	require.NoError(t, err, "primary emails batch")
	require.Equal(t, "primary@example.com", emails[withEmail.ID], "primary emails batch withEmail")
	_, ok := emails[noEmail.ID]
	require.False(t, ok, "primary emails batch should omit no-email user, got %+v", emails)
	_, ok = emails[splitUser.ID]
	require.False(t, ok, "primary emails batch should omit user without verified primary, got %+v", emails)
	_, err = store.Identity().PrimaryVerifiedUserEmails(ctx, []uuid.UUID{withEmail.ID, uuid.Nil})
	require.Error(t, err, "expected primary emails batch to reject nil user id")

	_, err = store.Identity().GetUser(ctx, testID("missing-user"))
	require.Error(t, err, "expected error for missing user")
}
