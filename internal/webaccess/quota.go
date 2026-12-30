package webaccess

import (
	"context"
	"sync"
	"time"
)

type keylessCooldown struct {
	mu    sync.Mutex
	until time.Time
}

func (c *keylessCooldown) pause(delay time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if until := time.Now().Add(delay); until.After(c.until) {
		c.until = until
	}
}

func (c *keylessCooldown) wait(ctx context.Context, o *Observation) error {
	for waited := false; ; waited = true {
		c.mu.Lock()
		delay := time.Until(c.until)
		c.mu.Unlock()
		if err := ctx.Err(); err != nil || delay <= 0 {
			return err
		}
		o.Stage = "cooldown"
		if waited || delay > time.Second {
			return throttled(ErrorCodeRateLimited, delay)
		}
		if err := waitRetry(ctx, delay); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return throttled(ErrorCodeRateLimited, delay)
		}
	}
}
