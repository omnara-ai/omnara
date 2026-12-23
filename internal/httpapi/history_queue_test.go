package httpapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

func holdHistoryRead(t *testing.T, q *historyQueue, org uuid.UUID) *historyRead {
	t.Helper()
	read, err := q.reserve(&historyStats{}, org)
	require.NoError(t, err)
	require.NoError(t, read.acquire(t.Context()))
	return read
}

func TestHistoryQueueRotatesOrganizationsAndPreservesArrivalOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newHistoryQueue("bulk", 3, 8, time.Second, semaphore.NewWeighted(historyExtraBytes))
		a, b, c := uuid.New(), uuid.New(), uuid.New()
		first := holdHistoryRead(t, q, a)
		second := holdHistoryRead(t, q, uuid.New())

		order := make(chan int, 6)
		for i, org := range []uuid.UUID{a, a, b, b, c, c} {
			read, err := q.reserve(&historyStats{}, org)
			require.NoError(t, err)
			go func() {
				defer read.release()
				if err := read.acquire(t.Context()); err != nil {
					t.Error(err)
					return
				}
				order <- i
			}()
			synctest.Wait()
		}
		require.Empty(t, order)
		first.yield()
		synctest.Wait()
		close(order)
		var got []int
		for i := range order {
			got = append(got, i)
		}
		require.Equal(t, []int{2, 4, 0, 3, 5, 1}, got)
		second.release()
		require.Equal(t, 1, q.outstanding, "a slow writer keeps only its reservation")
		first.release()
		require.Empty(t, q.orgs)
		require.Empty(t, q.rotation)
	})
}

func TestHistoryQueueCleansUpOnTimeoutAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newHistoryQueue("small", 3, 5, time.Second, semaphore.NewWeighted(historyExtraBytes))
		a, b := uuid.New(), uuid.New()
		first := holdHistoryRead(t, q, a)
		wait := func(ctx context.Context, org uuid.UUID) <-chan error {
			read, err := q.reserve(&historyStats{}, org)
			require.NoError(t, err)
			done := make(chan error, 1)
			go func() {
				defer read.release()
				done <- read.acquire(ctx)
			}()
			synctest.Wait()
			return done
		}
		var timeoutErr apierror.ResponseError
		require.ErrorAs(t, <-wait(t.Context(), a), &timeoutErr)
		require.Equal(t, http.StatusServiceUnavailable, timeoutErr.Status, "the organization is below its reservation limit")

		second := holdHistoryRead(t, q, uuid.New())
		ctx, cancel := context.WithCancel(t.Context())
		same := wait(ctx, a)
		other := wait(ctx, b)
		timeout, err := q.reserve(&historyStats{}, b)
		require.NoError(t, err)
		cancel()
		require.ErrorIs(t, <-same, context.Canceled)
		require.ErrorIs(t, <-other, context.Canceled)
		require.Equal(t, historyBusy(), timeout.acquire(t.Context()))
		ctx, cancel = context.WithCancel(t.Context())
		racing := wait(ctx, b)
		next := wait(t.Context(), a)
		first.release()
		cancel()
		if err := <-racing; err != nil {
			require.ErrorIs(t, err, context.Canceled)
		}
		require.NoError(t, <-next, "timed out reads must leave rotation before writing their error")
		timeout.release()
		second.release()
		synctest.Wait()
		require.Zero(t, q.outstanding)
		require.Empty(t, q.orgs)
		require.Empty(t, q.rotation)
	})
}

func TestHistoryPageIsolatesStalledQueriesAndSerializesEncoding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newHistoryQueue("bulk", 2, 3, time.Second, semaphore.NewWeighted(historyExtraBytes))
		fetch := func(context.Context, *historyMemory) ([]int, error) { return []int{1}, nil }
		project := func([]int) (*openapi.ListAgentEventsResponse, error) { return &openapi.ListAgentEventsResponse{}, nil }
		stalled := historyJSON(t.Context(), q, uuid.New(), func(ctx context.Context, _ *historyMemory) ([]int, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, project)
		w := httptest.NewRecorder()
		done := make(chan error, 1)
		go func() { done <- stalled(w) }()
		synctest.Wait()
		next := historyJSON(t.Context(), q, uuid.New(), fetch, project)
		require.NoError(t, next(httptest.NewRecorder()))
		err := <-done
		require.ErrorIs(t, err, context.DeadlineExceeded)
		apierror.WriteError(w, err)
		require.Equal(t, "10", w.Header().Get("Retry-After"))

		unblock := make(chan struct{})
		slow := serveHistory(t.Context(), q, uuid.New(), fetch, func(context.Context, []int) (*bytes.Buffer, error) {
			<-unblock
			return bytes.NewBufferString("{}"), nil
		})
		go func() { done <- slow(httptest.NewRecorder()) }()
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		fetched := false
		waiting := historyJSON(ctx, q, uuid.New(), func(ctx context.Context, _ *historyMemory) ([]int, error) {
			fetched = true
			return fetch(ctx, nil)
		}, project)
		w = httptest.NewRecorder()
		err = waiting(w)
		apierror.WriteError(w, err)
		synctest.Wait()
		close(unblock)
		require.True(t, fetched)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, ctx.Err(), "the server must bound the wait for encoding")
		require.Equal(t, "10", w.Header().Get("Retry-After"))
		require.ErrorIs(t, <-done, context.DeadlineExceeded)
		require.NoError(t, next(httptest.NewRecorder()))
		require.Zero(t, q.outstanding)
	})
}

func TestHistoryStreamDistinguishesReadAndEncodingFailures(t *testing.T) {
	fetch := func(context.Context) (executionstore.AgentEventPage, error) {
		return executionstore.AgentEventPage{}, errors.New("database unavailable")
	}
	encode := func(ctx context.Context, rows executionstore.AgentEventPage) (*streamBatch, error) {
		return encodeStreamBatch(ctx, rows, nil)
	}
	_, readErr := buildHistory(t.Context(), nil, fetch, encode)
	require.Error(t, readErr)
	var encodeErr error
	synctest.Test(t, func(t *testing.T) {
		malformed := func(context.Context) (executionstore.AgentEventPage, error) {
			return executionstore.AgentEventPage{Events: []executionstore.AgentEventReadRecord{{
				ID: testHTTPID(12), Sequence: 417, EventKind: "agent_input",
				OrgID: httpTestOrgID, ProjectID: httpTestProjectID, AgentID: httpTestAgentID,
				RootAgentID: httpTestAgentID, TurnID: httpTestTurnID, AgentInputID: httpTestInputID,
				InputKind: "content", ContentBlocks: []byte(`[{"type":"text","text":"private-value"},{"type":"text"}]`),
			}}}, nil
		}
		_, encodeErr = buildHistory(t.Context(), nil, malformed,
			func(ctx context.Context, rows executionstore.AgentEventPage) (*streamBatch, error) {
				batch, err := encode(ctx, rows)
				<-ctx.Done()
				return batch, err
			})
	})
	require.ErrorIs(t, encodeErr, errInvalidStreamEvent)
	for _, started := range []bool{false, true} {
		w := httptest.NewRecorder()
		writeStreamError(t.Context(), w, readErr, started)
		require.Contains(t, w.Body.String(), "service_unavailable")
		if started {
			require.Contains(t, w.Body.String(), "event: error")
		} else {
			require.Equal(t, http.StatusServiceUnavailable, w.Code)
			require.Equal(t, "1", w.Header().Get("Retry-After"))
		}
		w = httptest.NewRecorder()
		buf, logger := newRequestEventCapture()
		ctx, event := logpkg.Start(logpkg.WithLogger(t.Context(), logger), "http.request")
		writeStreamError(ctx, w, encodeErr, started)
		event.Done(ctx)
		require.Contains(t, buf.String(), "sequence 417: text content block 1 is missing text")
		require.NotContains(t, buf.String(), "private-value")
		require.Equal(t, http.StatusOK, w.Code)
		if !started {
			require.Equal(t, "text/event-stream", w.Header().Get("Content-Type"))
		}
		require.Contains(t, w.Body.String(), "event: error")
		require.Contains(t, w.Body.String(), "internal_error")
		require.NotContains(t, w.Body.String(), "417")
		require.NotContains(t, w.Body.String(), "missing text")
		require.NotContains(t, w.Body.String(), "private-value")
	}
}
