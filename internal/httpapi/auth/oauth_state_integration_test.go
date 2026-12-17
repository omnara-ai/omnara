//go:build integration

package auth

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationredis"
	"github.com/stretchr/testify/require"
)

func TestRedisOAuthStateStoreConsumesMatchingStateOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	client := integrationredis.OpenClient(t)
	store := NewRedisOAuthStateStore(client)
	connectorID := uuid.New()
	state := "state-" + uuid.NewString()

	created, err := store.Create(ctx, OAuthStateCreateInput{
		AuthConnectorID:     connectorID,
		State:               state,
		BrowserBindingToken: "browser-binding",
		CodeVerifier:        "code-verifier",
		Nonce:               "nonce",
		ReturnTo:            "/after",
	})
	require.NoError(t, err, "create oauth state")
	if created.CodeVerifier != "code-verifier" || created.Nonce != "nonce" || created.ReturnTo != "/after" {
		t.Fatalf("created oauth state = %+v", created)
	}
	ttlMilliseconds, err := client.EvalInt(ctx, `return redis.call("PTTL", KEYS[1])`,
		[]string{oauthStateRedisKey(state)})
	require.NoError(t, err, "load oauth state ttl")
	if ttlMilliseconds <= 0 || ttlMilliseconds > int(oauthStateTTL.Milliseconds()) {
		t.Fatalf("oauth state ttl = %dms, want Redis-owned ttl up to %s", ttlMilliseconds, oauthStateTTL)
	}

	consumed, err := store.Consume(ctx, connectorID, "wrong-state", "browser-binding")
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "consume wrong state = %+v", consumed)
	require.Empty(t, consumed.CodeVerifier, "consume wrong state = %+v", consumed)

	consumed, err = store.Consume(ctx, connectorID, state, "browser-binding")
	require.NoError(t, err, "consume oauth state")
	if consumed.CodeVerifier != "code-verifier" || consumed.Nonce != "nonce" || consumed.ReturnTo != "/after" {
		t.Fatalf("consumed oauth state = %+v", consumed)
	}
	_, err = store.Consume(ctx, connectorID, state, "browser-binding")
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "replay consume error")
}

func TestRedisOAuthStateStoreWrongBindingOrConnectorDoesNotConsume(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewRedisOAuthStateStore(integrationredis.OpenClient(t))
	connectorID := uuid.New()
	state := "state-" + uuid.NewString()

	_, err := store.Create(ctx, OAuthStateCreateInput{
		AuthConnectorID:     connectorID,
		State:               state,
		BrowserBindingToken: "browser-binding",
		CodeVerifier:        "code-verifier",
		Nonce:               "nonce",
		ReturnTo:            "/",
	})
	require.NoError(t, err, "create oauth state")
	_, err = store.Consume(ctx, connectorID, state, "wrong-binding")
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "consume with wrong binding error = %v, want unauthorized", err)
	_, err = store.Consume(ctx, uuid.New(), state, "browser-binding")
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "consume with wrong connector error = %v, want unauthorized", err)
	consumed, err := store.Consume(ctx, connectorID, state, "browser-binding")
	require.NoError(t, err, "consume after mismatches")
	require.Equal(t, "code-verifier", consumed.CodeVerifier, "consumed oauth state = %+v", consumed)
}

func TestRedisOAuthStateStoreRejectsDuplicateState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewRedisOAuthStateStore(integrationredis.OpenClient(t))
	connectorID := uuid.New()
	state := "state-" + uuid.NewString()

	_, err := store.Create(ctx, OAuthStateCreateInput{
		AuthConnectorID:     connectorID,
		State:               state,
		BrowserBindingToken: "browser-binding",
		CodeVerifier:        "code-verifier",
		Nonce:               "nonce",
	})
	require.NoError(t, err, "create oauth state")
	_, err = store.Create(ctx, OAuthStateCreateInput{
		AuthConnectorID:     connectorID,
		State:               state,
		BrowserBindingToken: "browser-binding",
		CodeVerifier:        "code-verifier",
		Nonce:               "nonce",
	})
	require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict, "duplicate create error = %v, want idempotency conflict", err)
}
