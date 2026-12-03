//go:build integration

package storagetest

import (
	"context"
	"testing"

	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestCreateVerifiedUserRollsBackUserWhenEmailConflicts(t *testing.T) {
	ctx := context.Background()
	pool := integrationdb.OpenMigratedPool(t, ctx, "../../../migrations")
	_, err := CreateVerifiedUser(ctx, pool, CreateVerifiedUserInput{
		DisplayName: "Existing",
		Email:       "person@example.com",
	})
	require.NoError(t, err, "create existing verified user")
	_, err = CreateVerifiedUser(ctx, pool, CreateVerifiedUserInput{
		DisplayName: "Rejected",
		Email:       " Person@Example.com ",
	})
	require.Error(t, err, "expected duplicate verified email to fail")
	var rejectedUsers int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM users WHERE display_name = 'Rejected'`).Scan(&rejectedUsers), "count rejected users")
	require.Equal(t, 0, rejectedUsers, "rejected users")
}
