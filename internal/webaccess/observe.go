package webaccess

import (
	"context"
	"errors"
)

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

func (o *Observation) startAttempt() {
	o.Attempts++
	o.Stage = "connect"
}

func (o *Observation) finish(err error) Observation {
	if err == nil {
		o.Stage = ""
		if o.Attempts > 1 && o.RecoveryMethod == "" {
			o.RecoveryMethod = "retry"
		}
	} else if o.Reason == "" {
		o.Reason = reason(err)
	}
	return *o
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
