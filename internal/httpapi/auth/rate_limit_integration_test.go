//go:build integration

package auth

import (
	"context"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/testutil/integrationredis"
	"github.com/stretchr/testify/require"
)

const redisNowMillisScript = `
local redis_time = redis.call("TIME")
return (redis_time[1] * 1000) + math.floor(redis_time[2] / 1000)
`

func TestRedisRateLimiterUsesRollingBudget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	redisClient := integrationredis.OpenClient(t)
	limiter := NewRedisRateLimiter(redisClient)
	key := "auth:test:rolling:" + identitystore.HashBearerToken(t.Name()+time.Now().UTC().Format(time.RFC3339Nano))
	const limit = 3
	window := 3 * time.Second

	for i := range limit {
		require.NoError(t, limiter.Allow(ctx, key, limit, window), "burst request %d error", i)
	}
	require.ErrorIs(t, limiter.Allow(ctx, key, limit, window), ErrRateLimited, "post-burst request error")

	boundaryKey := key + ":boundary"
	nowMillis, err := redisClient.EvalInt(ctx, redisNowMillisScript, nil)
	require.NoError(t, err, "load redis time")
	interval := window / limit
	burst := window - interval
	require.NoError(t, redisClient.Set(ctx, boundaryKey, nowMillis+int(burst/time.Millisecond), 10*time.Second),
		"seed rolling boundary state")
	require.NoError(t, limiter.Allow(ctx, boundaryKey, limit, window), "first boundary request error")
	require.ErrorIs(t, limiter.Allow(ctx, boundaryKey, limit, window), ErrRateLimited, "second boundary request error")
}
