package webaccess

import (
	"context"
	"errors"
)

type observationKey struct{}

type Observation struct {
	Provider       string
	Attempts       int
	Status         int
	Bytes          int64
	Method         string
	Stage          string
	Reason         string
	RetryReason    string
	RetryStatus    int
	RecoveryMethod string
	Truncated      bool
	ExtractedBytes int
	ResultCount    int
	SnippetCount   int
}

func WithObservation(ctx context.Context, o *Observation) context.Context {
	return context.WithValue(ctx, observationKey{}, o)
}

func observation(ctx context.Context, provider string) *Observation {
	o, _ := ctx.Value(observationKey{}).(*Observation)
	if o == nil {
		o = &Observation{}
	}
	o.Provider = provider
	o.Stage = "validation"
	return o
}

func (o *Observation) startAttempt() {
	o.Attempts++
	o.Stage = "connect"
}

func (o *Observation) finish(err error) {
	if err == nil {
		o.Stage = ""
		if o.Attempts > 1 && o.RecoveryMethod == "" {
			o.RecoveryMethod = "retry"
		}
	} else if o.Reason == "" {
		o.Reason = reason(err)
	}
}

func (o *Observation) recordRetry(cause error) {
	o.RetryStatus, o.RetryReason = o.Status, reason(cause)
	o.Status, o.Bytes, o.Method = 0, 0, ""
	o.Stage = "backoff"
}

func reason(err error) string {
	if p, ok := AsProviderError(err); ok {
		return p.Code
	}
	switch {
	case isTimeout(err):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "request_error"
	}
}
