package httpapi

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/observability/metrics"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/require"
)

type unavailablePresence struct {
	notifications.DaemonPresenceStore
}

func (unavailablePresence) PutIfRuntime(context.Context, uuid.UUID, notifications.DaemonPresence, time.Duration) error {
	return net.ErrClosed
}

func TestDaemonSocketRegistrationFailureStopsTimerBeforePeerClose(t *testing.T) {
	set := metrics.New()
	s := &Server{daemonHub: &daemonSocketHub{presence: unavailablePresence{}}}
	_, logger := newRequestEventCapture()
	handler := requestEventsWithTiming(logger, nil, nil, metrics.NewAPIRequestRecorder(set))
	finished := make(chan struct{})
	server := httptest.NewServer(handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		apiRequestTimer(r.Context()).Attempt(metrics.DaemonWebSocket)
		s.socketMachineDaemonRuntime(w, r, machineDaemonScope{}, uuid.New())
	})))
	defer server.Close()
	conn, response, err := websocket.Dial(t.Context(), server.URL, nil)
	if response != nil && response.Body != nil {
		defer func() { _ = response.Body.Close() }()
	}
	require.NoError(t, err)
	defer func() { _ = conn.CloseNow() }()
	requireAPIRequestMetric(t, set, `stream_lifetime_seconds_count{kind="daemon_websocket"} 1`)
	requireAPIRequestMetric(t, set, `streams_active{kind="daemon_websocket"} 0`)
	select {
	case <-finished:
		t.Fatal("handler already returned before the peer read the close frame")
	default:
	}
}

type failedRuntimePut struct {
	notifications.DaemonPresenceStore
	err        error
	onRollback func()
}

func (*failedRuntimePut) PutIfRuntime(context.Context, uuid.UUID, notifications.DaemonPresence, time.Duration) error {
	return nil
}

func (p *failedRuntimePut) PutRuntime(context.Context, uuid.UUID, notifications.DaemonPresence, time.Duration) error {
	err := p.err
	p.err = nil
	return err
}

func (*failedRuntimePut) Get(context.Context, uuid.UUID) (notifications.DaemonPresence, bool, error) {
	return notifications.DaemonPresence{}, false, nil
}

func (p *failedRuntimePut) DeleteIfOwned(context.Context, uuid.UUID, notifications.PresenceOwner) error {
	p.onRollback()
	return nil
}

func TestDaemonSocketTimingDuringPresenceRollback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		writeErr   error
		wantErr    error
		wantActive string
	}{
		{"terminal failure", net.ErrClosed, net.ErrClosed, "0"},
		{"ownership retry", notifications.ErrPresenceNotOwned, nil, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := metrics.New()
			timer := metrics.NewAPIRequestRecorder(set).Start(false)
			timer.Attempt(metrics.DaemonWebSocket)
			timer.Open()
			defer timer.Finish(http.StatusSwitchingProtocols)
			ctx := context.WithValue(t.Context(), apiRequestTimerKey{}, timer)
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/socket", nil)
			rollbacks := 0
			presence := &failedRuntimePut{err: tc.writeErr, onRollback: func() {
				rollbacks++
				requireAPIRequestMetric(t, set, `streams_active{kind="daemon_websocket"} `+tc.wantActive)
			}}
			s := &Server{daemonHub: &daemonSocketHub{presence: presence}}
			err := s.putDaemonRuntimePresence(req, uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New())
			require.Equal(t, 1, rollbacks)
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

func TestDaemonSocketExitAppearsInRequestLog(t *testing.T) {
	for _, tt := range []struct {
		name string
		code websocket.StatusCode
		want string
	}{
		{name: "normal peer close", code: websocket.StatusNormalClosure, want: "socket_closed"},
		{name: "peer going away", code: websocket.StatusGoingAway, want: "socket_closed"},
		{name: "peer policy error", code: websocket.StatusPolicyViolation, want: "socket_failure"},
		{name: "invalid JSON", code: websocket.StatusInvalidFramePayloadData, want: "socket_failure"},
		{name: "transport closed", want: "socket_failure"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			buf, logger := newRequestEventCapture()
			set := metrics.New()
			recorder := metrics.NewDBRecorder(set, metrics.SubsystemDB)
			finished := make(chan error, 1)
			// accepted closes once Accept has hijacked the connection. Closing the
			// client earlier lets net/http's pending background read cancel the
			// request context first, replacing the socket's cancellation cause.
			accepted := make(chan struct{})
			var handlerErr error
			events := requestEventsWithTiming(logger, nil, nil, metrics.NewAPIRequestRecorder(set))
			handler := events(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				timer := apiRequestTimer(r.Context())
				timer.Attempt(metrics.DaemonWebSocket)
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					handlerErr = err
					return
				}
				timer.Open()
				close(accepted)
				defer func() { _ = conn.CloseNow() }()
				socket := &daemonSocket{
					wire: daemonprotocol.NewBackendSocket(conn, ""), done: make(chan struct{}), requestTimer: timer,
				}
				ctx, cancel := context.WithCancelCause(r.Context())
				defer cancel(nil)
				traceCtx := recorder.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "-- name: InFlightQuery :one"})
				socket.readLoop(ctx, cancel, nil)
				recorder.TraceQueryEnd(traceCtx, nil, pgx.TraceQueryEndData{Err: ctx.Err()})
			}))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handler.ServeHTTP(w, r)
				finished <- handlerErr
			}))
			defer server.Close()
			conn, response, err := websocket.Dial(t.Context(), server.URL, nil)
			if response != nil && response.Body != nil {
				defer func() { _ = response.Body.Close() }()
			}
			require.NoError(t, err)
			defer func() { _ = conn.CloseNow() }()
			select {
			case <-accepted:
			case <-t.Context().Done():
				t.Fatal("socket handler did not accept")
			}
			switch tt.code {
			case websocket.StatusInvalidFramePayloadData:
				require.NoError(t, conn.Write(t.Context(), websocket.MessageText, []byte("not JSON")))
				requireAPIRequestMetric(t, set, `stream_lifetime_seconds_count{kind="daemon_websocket"} 1`)
				requireAPIRequestMetric(t, set, `streams_active{kind="daemon_websocket"} 0`)
				_, _, err := conn.Read(t.Context())
				var closeErr websocket.CloseError
				require.ErrorAs(t, err, &closeErr)
				require.Equal(t, tt.code, closeErr.Code)
				require.Equal(t, "failed to unmarshal JSON", closeErr.Reason)
			case 0:
				_ = conn.CloseNow()
			default:
				_ = conn.Close(tt.code, "private_close_reason")
			}
			select {
			case err := <-finished:
				require.NoError(t, err)
			case <-t.Context().Done():
				t.Fatal("socket handler did not finish")
			}
			event := decodeRequestEvent(t, buf)
			query := requestQueryDetail(t, event, 0)
			require.Equal(t, tt.want, query["cancel_source"])
			if event["http.status_code"] != float64(http.StatusSwitchingProtocols) {
				t.Fatal("socket status changed")
			}
			require.Equal(t, "context_canceled", query["error_kind"])
		})
	}
}

func TestDaemonSocketCancellationClassification(t *testing.T) {
	for _, tt := range []struct {
		name       string
		err        error
		localClose websocket.StatusCode
		want       error
	}{
		{name: "deadline", err: fmt.Errorf("read: %w", context.DeadlineExceeded), want: logpkg.ErrSocketTimeout},
		{name: "network timeout", err: &net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded},
			want: logpkg.ErrSocketTimeout},
		{name: "canceled", err: context.Canceled, want: context.Canceled},
		{name: "local close", localClose: websocket.StatusNormalClosure, want: logpkg.ErrSocketClosed},
		{name: "local policy failure", localClose: websocket.StatusPolicyViolation, want: logpkg.ErrSocketFailure},
	} {
		t.Run(tt.name, func(t *testing.T) {
			socket := &daemonSocket{done: make(chan struct{})}
			if tt.localClose != 0 {
				socket.close(tt.localClose, "private_close_reason")
			}
			require.ErrorIs(t, socket.cancellationCause(tt.err), tt.want, "cause")
		})
	}
}
