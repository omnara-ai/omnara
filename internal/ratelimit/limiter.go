package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/omnara-ai/omnara/internal/redistore"
)

type Limit struct {
	Rate   int
	Period time.Duration
	Burst  int
}

type Limiter interface {
	Take(ctx context.Context, key string, limit Limit) (time.Duration, error)
}

type Redis struct {
	Client *redistore.Client
}

const takeScript = `
local interval = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
local ticks_per_ms = tonumber(ARGV[3])
local clock = redis.call("TIME")
local now = clock[1] * 1000 * ticks_per_ms + math.floor(clock[2] * ticks_per_ms / 1000)
local tat = tonumber(redis.call("GET", KEYS[1]) or "0")
local next_at = math.max(tat, now) + interval
local delay = next_at - now - burst * interval
if delay > 0 then
  return delay
end
redis.call("SET", KEYS[1], string.format("%.0f", next_at), "PX", math.ceil((next_at - now) / ticks_per_ms))
return 0
`

func (r Redis) Take(ctx context.Context, key string, limit Limit) (time.Duration, error) {
	if limit.Rate <= 0 || limit.Period <= 0 || limit.Burst <= 0 {
		return 0, errors.New("invalid rate limit")
	}
	interval := (limit.Period-1)/time.Duration(limit.Rate)/time.Microsecond + 1
	tick := time.Microsecond
	if interval%1000 == 0 {
		interval /= 1000
		tick = time.Millisecond
	} else {
		key += ":us"
	}
	delay, err := r.Client.EvalInt(ctx, takeScript, []string{key},
		int64(interval), limit.Burst, int64(time.Millisecond/tick))
	if err != nil {
		return 0, fmt.Errorf("rate limit: %w", err)
	}
	return time.Duration(delay) * tick, nil
}
