package webaccess

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxRetryAfter = 24 * time.Hour

func retryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if n, err := strconv.ParseUint(value, 10, 64); err == nil {
		return time.Duration(min(n, uint64(maxRetryAfter/time.Second))) * time.Second
	}
	if t, err := http.ParseTime(value); err == nil {
		return min(max(t.Sub(now), 0), maxRetryAfter)
	}
	return 0
}

func waitAfterFailure(ctx context.Context, delay time.Duration, cause error, o *Observation) error {
	err := waitRetry(ctx, delay)
	if err != nil && ctx.Err() == nil {
		return cause
	}
	o.recordRetry(cause)
	return err
}

func waitRetry(ctx context.Context, minimum time.Duration) error {
	delay := max(minimum, 250*time.Millisecond) + rand.N(250*time.Millisecond)
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
		return context.DeadlineExceeded
	}
	select {
	case <-time.After(delay):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func throttled(code string, delay time.Duration) *ProviderError {
	seconds := max(1, (delay+time.Second-1)/time.Second)
	return &ProviderError{
		Code: code, retryDelay: delay, Message: fmt.Sprintf("rate limited; retry in %d seconds", seconds), Retryable: true,
	}
}

func isTimeout(err error) bool {
	var networkErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &networkErr) && networkErr.Timeout()
}

func canceledError(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return &ProviderError{Code: ErrorCodeFetchCanceled, Message: "fetch canceled"}
	}
	return &ProviderError{Code: ErrorCodeFetchTimeout, Message: "fetch timed out", Retryable: true}
}
