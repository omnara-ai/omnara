package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

const historyBuildTimeout = 10 * time.Second

func (s *Server) eventQueue(next, after, before int64, limit int32) (*historyQueue, int32) {
	last := next - 1
	if before > 0 {
		last = min(last, before-1)
	}
	if min(int64(limit), last-after) > int64(defaultEventPageLimit) {
		return s.bulkHistory, limit
	}
	return s.smallHistory, min(limit, defaultEventPageLimit)
}

type historyResponse func(http.ResponseWriter) error

func (p historyResponse) VisitListEventsResponse(w http.ResponseWriter) error     { return p(w) }
func (p historyResponse) VisitListTurnEventsResponse(w http.ResponseWriter) error { return p(w) }
func (p historyResponse) VisitListTurnsResponse(w http.ResponseWriter) error      { return p(w) }
func (p historyResponse) VisitGetTurnTraceResponse(w http.ResponseWriter) error   { return p(w) }

func buildHistory[Data, Result any](
	ctx context.Context, read *historyRead,
	fetch func(context.Context) (Data, error), encode func(context.Context, Data) (*Result, error),
) (*Result, error) {
	if read != nil {
		if err := read.acquire(ctx); err != nil {
			return nil, err
		}
		defer read.yield()
	}

	buildCtx, cancel := context.WithTimeout(ctx, historyBuildTimeout)
	defer cancel()
	data, err := fetch(buildCtx)
	if err == nil && read != nil {
		select {
		case read.queue.encoder <- struct{}{}:
			defer func() { <-read.queue.encoder }()
		case <-buildCtx.Done():
		}
	}
	if err == nil && buildCtx.Err() == nil {
		var result *Result
		result, err = encode(buildCtx, data)
		if !errors.Is(err, context.DeadlineExceeded) {
			return result, err
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if buildCtx.Err() != nil {
		if read != nil {
			read.stats.rejected = "build_timeout"
		}
		return nil, apierror.FromCode(openapi.ErrorCodeServiceUnavailable,
			"history read timed out, retry after "+historyBuildTimeout.String()).WithCause(context.DeadlineExceeded)
	}
	return nil, err
}

func historyJSON[
	Row any, T openapi.ListAgentEventsResponse | openapi.ListTurnEventsResponse | openapi.ListAgentTurnsResponse,
](
	parent context.Context, q *historyQueue, org uuid.UUID,
	fetch func(context.Context) ([]Row, error), project func([]Row) (*T, error),
) historyResponse {
	return serveHistory(parent, q, org, fetch, func(ctx context.Context, rows []Row) (*bytes.Buffer, error) {
		page, err := project(rows)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		return &buf, json.NewEncoder(&buf).Encode(page)
	})
}

func serveHistory[Data any](
	parent context.Context, q *historyQueue, org uuid.UUID,
	fetch func(context.Context) (Data, error), encode func(context.Context, Data) (*bytes.Buffer, error),
) historyResponse {
	return func(w http.ResponseWriter) error {
		ctx := parent
		delivery, _ := ctx.Value(mcpDeliveryKey{}).(*mcpDelivery)
		if delivery != nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(parent)
			defer cancel()
			//nolint:contextcheck // the MCP SDK can detach tool calls from the HTTP request
			stop := context.AfterFunc(delivery.request.Context(), cancel)
			defer stop()
		}
		var stats historyStats
		defer stats.log(ctx)
		read, err := q.reserve(&stats, org)
		if err != nil {
			return historyError(ctx, w, err)
		}
		defer func() {
			if read != nil {
				read.release()
			}
		}()
		data, err := buildHistory(ctx, read, fetch, encode)
		if err != nil || ctx.Err() != nil {
			return historyError(ctx, w, err)
		}

		w.Header().Set("Content-Type", "application/json")
		if delivery != nil {
			delivery.hold(read)
			read = nil
			_, err = data.WriteTo(w)
		} else {
			_, err = writeHistory(w, data.Bytes())
		}
		if err != nil {
			logpkg.Error(ctx, err)
		}
		return nil
	}
}

func historyError(ctx context.Context, w http.ResponseWriter, err error) error {
	if ctx.Err() != nil {
		return apierror.FromCode(openapi.ErrorCodeServiceUnavailable, "").WithCause(ctx.Err())
	}
	var response apierror.ResponseError
	if !errors.As(err, &response) {
		return apierror.ProjectScoped(err)
	}
	if response.Status == http.StatusTooManyRequests || response.Status == http.StatusServiceUnavailable {
		setHistoryRetry(w, err)
	}
	return err
}

func setHistoryRetry(w http.ResponseWriter, err error) {
	seconds := historyRetrySeconds
	if errors.Is(err, context.DeadlineExceeded) {
		seconds = strconv.Itoa(int(historyBuildTimeout / time.Second))
	}
	w.Header().Set("Retry-After", seconds)
}

func writeHistory(w http.ResponseWriter, data []byte) (int, error) {
	defer historyWriteDeadline(w, len(data))()
	if w.Header().Get("Content-Type") == "application/json" {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	}
	n, err := w.Write(data)
	if err != nil {
		return n, err
	}
	return n, http.NewResponseController(w).Flush()
}

func historyWriteDeadline(w http.ResponseWriter, size int) func() {
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(transferBudget(int64(size))))
	return func() { _ = controller.SetWriteDeadline(time.Time{}) }
}
