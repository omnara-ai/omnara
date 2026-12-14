package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

const historyQueryTimeout = 10 * time.Second

func (s *Server) eventQueue(next, after, before int64, limit int32) *historyQueue {
	last := next - 1
	if before > 0 {
		last = min(last, before-1)
	}
	if min(int64(limit), last-after) > int64(defaultEventPageLimit) {
		return s.bulkHistory
	}
	return s.smallHistory
}

type historyPage func(http.ResponseWriter) error

func (p historyPage) VisitListEventsResponse(w http.ResponseWriter) error     { return p(w) }
func (p historyPage) VisitListTurnEventsResponse(w http.ResponseWriter) error { return p(w) }
func (p historyPage) VisitListTurnsResponse(w http.ResponseWriter) error      { return p(w) }

func historyJSON[T openapi.ListAgentEventsResponse | openapi.ListTurnEventsResponse | openapi.ListAgentTurnsResponse](
	parent context.Context, q *historyQueue, org uuid.UUID, load func(context.Context) (*T, error),
) historyPage {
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
		read, err := q.reserve(ctx, org)
		if err != nil {
			return retryHistory(w, err)
		}
		defer func() {
			if read != nil {
				read.release()
			}
		}()
		if err = read.acquire(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return retryHistory(w, err)
		}
		queryCtx, cancel := context.WithTimeout(ctx, historyQueryTimeout)
		defer cancel()
		page, err := load(queryCtx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			if queryCtx.Err() != nil {
				logpkg.Attach(ctx, logpkg.Fields{"history.rejected": "query_timeout"})
				return retryHistory(w, historyBusy())
			}
			return err
		}
		var data bytes.Buffer
		if err := json.NewEncoder(&data).Encode(page); err != nil {
			return err
		}
		read.yield()

		if delivery != nil {
			delivery.hold(read)
			read = nil
		} else {
			defer historyWriteDeadline(w, data.Len())()
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err = data.WriteTo(w); err != nil {
			logpkg.Error(ctx, err)
		}
		return nil
	}
}

func retryHistory(w http.ResponseWriter, err error) error {
	w.Header().Set("Retry-After", historyRetrySeconds)
	return err
}

func historyWriteDeadline(w http.ResponseWriter, size int) func() {
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(transferBudget(int64(size))))
	return func() { _ = controller.SetWriteDeadline(time.Time{}) }
}
