//go:build integration

package ratelimit

import (
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/testutil/integrationredis"
	"github.com/stretchr/testify/require"
)

func TestRedisSharesBurstAndReturnsRemainingWait(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	first := Redis{Client: integrationredis.OpenClient(t)}
	second := Redis{Client: integrationredis.OpenClient(t)}
	key := "test:" + uuid.NewString()
	limit := Limit{Rate: 20, Period: time.Hour, Burst: 2}
	for _, replica := range []Redis{first, second} {
		delay, err := replica.Take(ctx, key, limit)
		require.NoError(t, err)
		require.Zero(t, delay)
	}
	delay, err := first.Take(ctx, key, limit)
	require.NoError(t, err)
	require.InDelta(t, 180, delay.Seconds(), 2)

	const seed = `
local clock = redis.call("TIME")
local now = clock[1] * 1000 + math.floor(clock[2] / 1000)
redis.call("SET", KEYS[1], now + tonumber(ARGV[1]), "PX", 300000)
return 1`
	_, err = first.Client.EvalInt(ctx, seed, []string{key}, 197000)
	require.NoError(t, err)
	for _, replica := range []Redis{second, first} {
		delay, err = replica.Take(ctx, key, limit)
		require.NoError(t, err)
		require.InDelta(t, 17, delay.Seconds(), 2)
	}
	_, err = first.Client.EvalInt(ctx, seed, []string{key}, 180000)
	require.NoError(t, err)
	delay, err = second.Take(ctx, key, limit)
	require.NoError(t, err)
	require.Zero(t, delay)
	delay, err = first.Take(ctx, key, limit)
	require.NoError(t, err)
	require.InDelta(t, 180, delay.Seconds(), 2)
}

func TestRedisFractionalRefill(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	redis := Redis{Client: integrationredis.OpenClient(t)}
	for rate, micros := range map[int]int{96_000: 37_500, 10_000_000: 360} {
		key := uuid.NewString()
		const seed = `
local clock = redis.call("TIME")
local tat = clock[1] * 1000000 + clock[2] + 10000000
redis.call("SET", KEYS[1], string.format("%.0f", tat), "PX", 30000)
return tat`
		before, err := redis.Client.EvalInt(ctx, seed, []string{key + ":us"})
		require.NoError(t, err)
		limit := Limit{Rate: rate, Period: time.Hour, Burst: 1}
		delay, err := redis.Take(ctx, key, limit)
		require.NoError(t, err)
		require.InDelta(t, 10, delay.Seconds(), 2)
		limit.Burst = 100_000
		delay, err = redis.Take(ctx, key, limit)
		require.NoError(t, err)
		require.Zero(t, delay)
		data, found, err := redis.Client.GetBytes(ctx, key+":us")
		require.NoError(t, err)
		require.True(t, found)
		after, err := strconv.Atoi(string(data))
		require.NoError(t, err)
		require.Equal(t, micros, after-before)
	}
}
