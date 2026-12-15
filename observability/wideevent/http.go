package wideevent

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
	"time"
)

func HTTPRequest(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
) (context.Context, *ResponseRecorder, *Event) {
	event := NewEvent(ctx, "http.request", Fields{
		"http.method":     r.Method,
		"http.path":       r.URL.Path,
		"http.user_agent": r.UserAgent(),
	})
	rec := NewResponseRecorder(w)
	body := &requestBody{ReadCloser: r.Body}
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = body
	}
	event.beforeDoneFunc(func(f Finalizer) {
		status := rec.StatusCode()
		canceledOnly := false
		if errors.Is(ctx.Err(), context.Canceled) {
			rec.canceled = true
			fields := Fields{
				"http.request.cancel_cause":  context.Cause(ctx).Error(),
				"http.request.cancel_source": "request_context",
			}
			if deadline, ok := ctx.Deadline(); ok {
				fields["http.request.deadline"] = deadline.UTC()
			}
			f.Attach(fields)
			if OnlyCanceled(f.e.err) {
				canceledOnly = true
				f.e.err = nil
				f.e.level = InfoLevel
				f.e.levelSet = true
			}
		}
		if rec.aborted {
			// The client received a truncated response whatever status was
			// already written, so telemetry reports a server failure.
			f.Attach(Fields{
				"http.response_aborted":    true,
				"http.written_status_code": rec.StatusCode(),
			})
			status = http.StatusInternalServerError
		}
		rec.telemetryStatus = status
		if rec.writeFailure != "" {
			f.Attach(Fields{"http.response_write_failure": rec.writeFailure})
		}
		f.Attach(Fields{
			"http.status_code":    status,
			"http.response_bytes": rec.BytesWritten(),
		})
		if body.read {
			f.Attach(Fields{
				"http.request_bytes":        body.bytes,
				"http.request_body_read_ms": body.wait.Milliseconds(),
			})
		}
		switch {
		case status >= http.StatusInternalServerError && (!canceledOnly || rec.aborted):
			f.Escalate(ErrorLevel)
		case status >= http.StatusBadRequest:
			f.Level(WarnLevel)
		}
	})
	event.requestCanceled = func() bool { return ctx.Err() != nil }
	return WithEvent(ctx, event), rec, event
}

type requestBody struct {
	io.ReadCloser
	read  bool
	bytes int64
	wait  time.Duration
}

func (b *requestBody) Read(p []byte) (int, error) {
	started := time.Now()
	n, err := b.ReadCloser.Read(p)
	b.read = true
	b.wait += time.Since(started)
	b.bytes += int64(n)
	return n, err
}

type ResponseRecorder struct {
	http.ResponseWriter
	status          int
	telemetryStatus int
	bytes           int64
	aborted         bool
	canceled        bool
	writeFailure    string
}

func NewResponseRecorder(w http.ResponseWriter) *ResponseRecorder {
	return &ResponseRecorder{ResponseWriter: w}
}

func (r *ResponseRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *ResponseRecorder) WriteHeader(status int) {
	if r.status != 0 {
		return
	}
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *ResponseRecorder) Write(body []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(body)
	r.bytes += int64(n)
	if err != nil {
		r.recordWriteFailure(err)
	}
	return n, err
}

func (r *ResponseRecorder) Flush() { _ = r.FlushError() }

func (r *ResponseRecorder) FlushError() error {
	err := http.NewResponseController(r.ResponseWriter).Flush()
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		r.recordWriteFailure(err)
	}
	return err
}

func (r *ResponseRecorder) recordWriteFailure(err error) {
	if r.writeFailure != "" {
		return
	}
	var networkError net.Error
	switch {
	case errors.As(err, &networkError) && networkError.Timeout():
		r.writeFailure = "timeout"
	case errors.Is(err, syscall.EPIPE), errors.Is(err, syscall.ECONNRESET), errors.Is(err, context.Canceled):
		r.writeFailure = "disconnect"
	default:
		r.writeFailure = "other"
	}
}

func (r *ResponseRecorder) WriteFailure() string { return r.writeFailure }

func (r *ResponseRecorder) Started() bool { return r.status != 0 }

// Abort records that the handler abandoned the response, so the event and
// metrics report a server error instead of the status already written.
func (r *ResponseRecorder) Abort() { r.aborted = true }

func (r *ResponseRecorder) StatusCode() int {
	if r.status == 0 {
		return http.StatusOK
	}
	return r.status
}

func (r *ResponseRecorder) TelemetryStatusCode() int {
	if r.telemetryStatus == 0 {
		return r.StatusCode()
	}
	return r.telemetryStatus
}

func (r *ResponseRecorder) Canceled() bool { return r.canceled }

func (r *ResponseRecorder) BytesWritten() int64 { return r.bytes }

// OnlyCanceled reports whether err is nothing but context cancellation, so
// shutdown can be told apart from a failure that happened to race it.
func OnlyCanceled(err error) bool { return onlyMatches(err, context.Canceled) }

func onlyMatches(err, target error) bool {
	if err == nil || target == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !onlyMatches(cause, target) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return onlyMatches(wrapped.Unwrap(), target)
	}
	return errors.Is(err, target)
}
