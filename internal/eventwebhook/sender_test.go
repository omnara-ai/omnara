package eventwebhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/httpapi/publicevents"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/outboundhttp"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

type testStore struct {
	retryResult      executionstore.EventWebhookDeliveryRetryResult
	endpoint         executionstore.EventWebhookEndpoint
	record           executionstore.AgentEventReadRecord
	toolCall         *executionstore.CustomToolCallInput
	toolCallErr      error
	parentToolCallID uuid.UUID
	secret           string
	secretErr        error
	pending          chan executionstore.EventWebhookDelivery
	completed        atomic.Int64
	retried          atomic.Int64
	claims           atomic.Int64
	perOrgLimit      atomic.Int64
}

func (s *testStore) GetEventWebhookEndpoint(
	context.Context, uuid.UUID, uuid.UUID, uuid.UUID,
) (executionstore.EventWebhookEndpoint, error) {
	return s.endpoint, nil
}

func (s *testStore) GetAgentEventForRead(
	_ context.Context, _, _ uuid.UUID, sequence int64,
) (executionstore.AgentEventReadRecord, error) {
	if sequence != s.record.Sequence {
		return executionstore.AgentEventReadRecord{}, storeerr.ErrNotFound
	}
	return s.record, nil
}

func (s *testStore) GetCustomToolCallInput(
	context.Context, uuid.UUID, uuid.UUID, uuid.UUID,
) (executionstore.CustomToolCallInput, bool, error) {
	if s.toolCallErr != nil {
		return executionstore.CustomToolCallInput{}, false, s.toolCallErr
	}
	if s.toolCall == nil {
		return executionstore.CustomToolCallInput{}, false, nil
	}
	return *s.toolCall, true, nil
}

func (s *testStore) GetToolCallSummary(
	context.Context, uuid.UUID, uuid.UUID, uuid.UUID,
) (executionstore.ToolCallSummary, error) {
	return executionstore.ToolCallSummary{ParentToolCallID: s.parentToolCallID}, nil
}

func (s *testStore) ReadEventWebhookSigningSecret(
	context.Context, executionstore.EventWebhookEndpoint,
) (string, error) {
	return s.secret, s.secretErr
}

func (s *testStore) ClaimEventWebhookDelivery(
	_ context.Context, perOrgLimit int,
) (executionstore.EventWebhookDelivery, error) {
	s.claims.Add(1)
	s.perOrgLimit.Store(int64(perOrgLimit))
	select {
	case delivery := <-s.pending:
		return delivery, nil
	default:
		return executionstore.EventWebhookDelivery{}, storeerr.ErrNotFound
	}
}

func (s *testStore) CompleteEventWebhookDelivery(context.Context, uuid.UUID, uuid.UUID) error {
	s.completed.Add(1)
	return nil
}

func (s *testStore) RetryEventWebhookDelivery(
	context.Context, uuid.UUID, uuid.UUID, time.Duration,
) (executionstore.EventWebhookDeliveryRetryResult, error) {
	s.retried.Add(1)
	return s.retryResult, nil
}

type testTransport func(*http.Request) (*http.Response, error)

func (transport testTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func testSender() (*Sender, *testStore, executionstore.EventWebhookDelivery) {
	store := &testStore{
		endpoint: executionstore.EventWebhookEndpoint{ProjectID: uuid.New(), URL: "https://example.com/events"},
		pending:  make(chan executionstore.EventWebhookDelivery, 32),
	}
	toolID, state := uuid.New(), "ready"
	delivery := executionstore.EventWebhookDelivery{
		ID: uuid.New(), WebhookID: uuid.New(), AgentID: uuid.New(),
		OrgID: uuid.New(), ToolCallID: &toolID, ToolState: &state,
		ClaimToken: uuid.New(), AttemptCount: 1,
	}
	store.endpoint.OrgID = delivery.OrgID
	store.endpoint.RootAgentID = delivery.AgentID
	return New(store, slog.New(slog.NewTextHandler(io.Discard, nil)), 8, 7, nil, nil, nil, nil), store, delivery
}

func TestSenderReachesOnlyListedPrivateEndpoints(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	listed, err := ssrf.ParseAllowlist([]string{"127.0.0.1:" + port})
	require.NoError(t, err)
	for _, allowlist := range []*ssrf.Allowlist{listed, nil} {
		_, store, delivery := testSender()
		store.endpoint.URL = server.URL + "/events"
		sender := New(store, slog.New(slog.NewTextHandler(io.Discard, nil)), 8, 7, nil, nil, allowlist, nil)
		sender.deliver(t.Context(), delivery)
		require.Equal(t, allowlist != nil, store.completed.Load() == 1, "allowlist %v", allowlist != nil)
		require.Equal(t, allowlist == nil, store.retried.Load() == 1, "allowlist %v", allowlist != nil)
	}
}

func TestSenderSignsExactBodyAndKeepsRetryIdentity(t *testing.T) {
	sender, store, delivery := testSender()
	interactionID := uuid.New()
	store.parentToolCallID = uuid.New()
	delivery.InteractionUpdate = &notifications.AgentInteractionUpdate{
		ID: interactionID, InteractionKind: "permission", State: "resolved",
	}
	key := []byte("12345678901234567890123456789012")
	store.secret = "whsec_" + base64.StdEncoding.EncodeToString(key)
	store.endpoint.SigningSecretID = uuid.New()
	var bodies [][]byte
	sender.client = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		bodies = append(bodies, body)
		require.Equal(t, delivery.ID.String(), req.Header.Get("Webhook-Id"))
		mac := hmac.New(sha256.New, key)
		_, err = io.WriteString(mac, delivery.ID.String()+"."+req.Header.Get("Webhook-Timestamp")+".")
		require.NoError(t, err)
		_, err = mac.Write(body)
		require.NoError(t, err)
		require.Equal(t, "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)), req.Header.Get("Webhook-Signature"))
		code := http.StatusServiceUnavailable
		if len(bodies) == 2 {
			code = http.StatusNoContent
		}
		return &http.Response{StatusCode: code, Body: http.NoBody}, nil
	})}
	sender.deliver(t.Context(), delivery)
	require.Equal(t, int64(1), store.retried.Load())
	require.Zero(t, store.completed.Load())
	sender.deliver(t.Context(), delivery)
	require.Equal(t, int64(1), store.completed.Load())
	require.Equal(t, bodies[0], bodies[1])

	var payload struct {
		Event string                 `json:"event"`
		Data  openapi.ToolCallUpdate `json:"data"`
	}
	require.NoError(t, json.Unmarshal(bodies[0], &payload))
	require.Equal(t, "tool_call_update", payload.Event)
	require.Equal(t, openapi.ToolCallStateReady, payload.Data.State)
	publicInteractionID, err := publicid.Encode(publicid.KindAgentInteraction, interactionID)
	require.NoError(t, err)
	require.Equal(t, &openapi.AgentInteractionUpdate{
		Id: publicInteractionID, InteractionKind: openapi.AgentInteractionKindPermission,
		State: openapi.AgentInteractionStateResolved,
	}, payload.Data.InteractionUpdate)
	publicParentID, err := publicid.Encode(publicid.KindToolCall, store.parentToolCallID)
	require.NoError(t, err)
	require.Equal(t, &publicParentID, payload.Data.ParentToolCallId)
}

func TestSenderKeepsLargestToolCallUpdateUnderReceiverLimit(t *testing.T) {
	const expressDefaultBodyLimit = 100 * 1024
	sender, store, delivery := testSender()
	input := `{"blob":"` + strings.Repeat("x", notifications.MaxToolCallUpdateInputBytes-len(`{"blob":""}`)) + `"}`
	store.toolCall = &executionstore.CustomToolCallInput{Name: strings.Repeat("t", 64), Input: json.RawMessage(input)}
	delivery.InteractionUpdate = &notifications.AgentInteractionUpdate{
		ID: uuid.New(), InteractionKind: "permission", State: "resolved",
	}
	var body []byte
	sender.client = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		var err error
		body, err = io.ReadAll(req.Body)
		require.NoError(t, err)
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})}
	sender.deliver(t.Context(), delivery)
	require.Contains(t, string(body), input)
	require.LessOrEqual(t, len(body), expressDefaultBodyLimit)
}

func TestSenderRetryUsesCurrentWebhookConfiguration(t *testing.T) {
	sender, store, delivery := testSender()
	store.endpoint.SigningSecretID = uuid.New()
	store.secret = base64.StdEncoding.EncodeToString([]byte("12345678901234567890123456789012"))
	var calls int
	sender.client = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, delivery.ID.String(), req.Header.Get("Webhook-Id"))
		if calls == 1 {
			require.Equal(t, "https://example.com/events", req.URL.String())
			require.NotEmpty(t, req.Header.Get("Webhook-Signature"))
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
		}
		require.Equal(t, "https://example.com/new", req.URL.String())
		require.Empty(t, req.Header.Get("Webhook-Signature"))
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})}
	sender.deliver(t.Context(), delivery)
	require.Equal(t, int64(1), store.retried.Load())
	store.endpoint.URL = "https://example.com/new"
	store.endpoint.SigningSecretID = uuid.Nil
	sender.deliver(t.Context(), delivery)
	require.Equal(t, 2, calls)
	require.Equal(t, int64(1), store.completed.Load())
}

func TestSenderUsesExistingTimelinePayload(t *testing.T) {
	sender, store, delivery := testSender()
	store.record = executionstore.AgentEventReadRecord{
		ID: uuid.New(), OrgID: uuid.New(), ProjectID: store.endpoint.ProjectID,
		AgentID: delivery.AgentID, RootAgentID: delivery.AgentID,
		TurnID: uuid.New(), Sequence: 17, EventKind: "context_checkpoint",
		ContextCheckpointID: uuid.New(), CheckpointSummary: "summary", CreatedAt: time.Now(),
	}
	delivery.EventSequence = &store.record.Sequence
	delivery.ToolCallID, delivery.ToolState = nil, nil
	sender.client = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		require.Empty(t, req.Header.Get("Webhook-Signature"))
		var body struct {
			Event string          `json:"event"`
			Data  json.RawMessage `json:"data"`
		}
		require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
		expected, err := publicevents.EventFromReadRecord(store.record)
		require.NoError(t, err)
		encoded, err := json.Marshal(expected)
		require.NoError(t, err)
		require.Equal(t, "context_checkpoint", body.Event)
		require.JSONEq(t, string(encoded), string(body.Data))
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})}
	_, err := sender.send(t.Context(), delivery)
	require.NoError(t, err)
	sequence := int64(18)
	delivery.EventSequence = &sequence
	_, err = sender.send(t.Context(), delivery)
	require.ErrorIs(t, err, storeerr.ErrNotFound)
}

func TestSenderBlocksPrivateDestinationsAndRedirects(t *testing.T) {
	var calls atomic.Int64
	destination := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer destination.Close()
	sender, store, delivery := testSender()
	store.endpoint.URL = destination.URL
	_, err := sender.send(t.Context(), delivery)
	require.Error(t, err)
	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	store.endpoint.URL = redirect.URL
	sender.client = outboundhttp.CloneWithoutRedirects(redirect.Client())
	_, err = sender.send(t.Context(), delivery)
	require.ErrorContains(t, err, "HTTP 307")
	require.Zero(t, calls.Load())
}

func TestSenderTimeoutAndShutdownLeaveClaimsRecoverable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sender, store, delivery := testSender()
		sender.client = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}
		start := time.Now()
		sender.deliver(t.Context(), delivery)
		require.Equal(t, attemptTimeout, time.Since(start))
		require.Equal(t, int64(1), store.retried.Load())
		ctx, cancel := context.WithCancel(t.Context())
		for range sender.maxInFlight + 2 {
			delivery.OrgID = uuid.New()
			store.pending <- delivery
		}
		done := make(chan struct{})
		go func() {
			sender.Run(ctx)
			close(done)
		}()
		synctest.Wait()
		require.Len(t, store.pending, 2)
		cancel()
		<-done
		require.Zero(t, store.completed.Load())
		require.Equal(t, int64(1), store.retried.Load())
	})
}

func TestRetryDelayIsBounded(t *testing.T) {
	for _, attempt := range []int32{0, 1, 2, 6, 1000} {
		for range 100 {
			delay := retryDelay(attempt)
			require.GreaterOrEqual(t, delay, time.Second)
			require.LessOrEqual(t, delay, time.Minute)
		}
	}
}

func TestSenderPollsOnceWhenIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sender, store, _ := testSender()
		sender.maxInFlight = 128
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { sender.Run(ctx); close(done) }()
		synctest.Wait()
		require.Equal(t, int64(1), store.claims.Load())
		require.Equal(t, int64(7), store.perOrgLimit.Load())
		<-time.After(idleInterval)
		synctest.Wait()
		require.Equal(t, int64(2), store.claims.Load())
		cancel()
		<-done
	})
}

func TestSenderRefillsAvailableCapacity(t *testing.T) {
	for _, capacity := range []int{1, 2, 8, 128} {
		t.Run(fmt.Sprint(capacity), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sender, store, delivery := testSender()
				sender.maxInFlight = capacity
				store.pending = make(chan executionstore.EventWebhookDelivery, capacity+1)
				release := make(chan struct{})
				sender.client = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
					select {
					case <-release:
						return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				})}
				for range capacity + 1 {
					delivery.ID = uuid.New()
					store.pending <- delivery
				}
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})
				start := time.Now()
				go func() { sender.Run(ctx); close(done) }()
				synctest.Wait()
				require.Len(t, store.pending, 1)
				require.Equal(t, int64(capacity), store.claims.Load())
				release <- struct{}{}
				synctest.Wait()
				require.Empty(t, store.pending)
				require.Equal(t, int64(capacity+1), store.claims.Load())
				require.Equal(t, int64(1), store.completed.Load())
				require.Zero(t, time.Since(start))
				cancel()
				<-done
			})
		})
	}
}

func TestSenderCompletionWakesIdleLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sender, store, delivery := testSender()
		release := make(chan struct{})
		sender.client = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
			select {
			case <-release:
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		})}
		store.pending <- delivery
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		start := time.Now()
		go func() { sender.Run(ctx); close(done) }()
		synctest.Wait()
		require.Equal(t, int64(2), store.claims.Load())
		store.pending <- delivery
		release <- struct{}{}
		synctest.Wait()
		require.Empty(t, store.pending)
		require.Equal(t, int64(1), store.completed.Load())
		require.Zero(t, time.Since(start))
		cancel()
		<-done
	})
}

func TestSenderDrainsResponseForConnectionReuse(t *testing.T) {
	var connections atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Length", "2")
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-time.After(100 * time.Millisecond):
			_, _ = io.WriteString(w, "ok")
		case <-req.Context().Done():
		}
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.StartTLS()
	defer server.Close()
	sender, store, delivery := testSender()
	sender.client = server.Client()
	store.endpoint.URL = server.URL
	for range 3 {
		sender.deliver(t.Context(), delivery)
	}
	require.Equal(t, int64(3), store.completed.Load())
	require.Equal(t, int64(1), connections.Load())
}

func TestSenderBoundsResponseDrainAndPreservesAcknowledgment(t *testing.T) {
	for _, fails := range []bool{false, true} {
		sender, store, delivery := testSender()
		body := strings.NewReader(strings.Repeat("x", responseDrainLimit+1))
		sender.client = &http.Client{Transport: testTransport(func(*http.Request) (*http.Response, error) {
			var reader io.Reader = body
			if fails {
				reader = iotest.ErrReader(errors.New("body read failed"))
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(reader)}, nil
		})}
		sender.deliver(t.Context(), delivery)
		require.Equal(t, int64(1), store.completed.Load())
		require.Zero(t, store.retried.Load())
		if !fails {
			require.Equal(t, 1, body.Len())
		}
	}
}

// testWakeups stands in for the Redis commit wakeup subscription.
type testWakeups struct {
	mu           sync.Mutex
	handler      func(context.Context)
	failures     int
	attempts     atomic.Int64
	unsubscribed atomic.Int64
}

func (w *testWakeups) SubscribeEventWebhookWakeups(
	_ context.Context, handler func(context.Context),
) (notifications.Subscription, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.attempts.Add(1) <= int64(w.failures) {
		return nil, errors.New("redis unavailable")
	}
	w.handler = handler
	return testSubscription{w}, nil
}

// wake reports whether a subscription was open to deliver the wakeup.
func (w *testWakeups) wake(ctx context.Context) bool {
	w.mu.Lock()
	handler := w.handler
	w.mu.Unlock()
	if handler != nil {
		handler(ctx)
	}
	return handler != nil
}

type testSubscription struct{ wakeups *testWakeups }

func (s testSubscription) Unsubscribe() error {
	s.wakeups.mu.Lock()
	defer s.wakeups.mu.Unlock()
	s.wakeups.handler = nil
	s.wakeups.unsubscribed.Add(1)
	return nil
}

func acknowledgingClient() *http.Client {
	return &http.Client{Transport: testTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})}
}

func TestSenderClaimsAtOnceWhenACommitWakesIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sender, store, delivery := testSender()
		sender.client = acknowledgingClient()
		wakeups := &testWakeups{}
		sender.wakeups = wakeups
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { sender.Run(ctx); close(done) }()
		synctest.Wait()
		require.EqualValues(t, 1, store.claims.Load())

		start := time.Now()
		store.pending <- delivery
		require.True(t, wakeups.wake(ctx))
		synctest.Wait()
		require.EqualValues(t, 1, store.completed.Load())
		require.Zero(t, time.Since(start), "the wakeup bypassed the idle interval")

		// A burst of wakeups for one commit batch costs one extra claim.
		claims := store.claims.Load()
		for range 5 {
			wakeups.wake(ctx)
		}
		synctest.Wait()
		require.Equal(t, claims+1, store.claims.Load())
		cancel()
		<-done
		require.EqualValues(t, 1, wakeups.unsubscribed.Load())
	})
}

func TestSenderPollsWhileRetryingAFailedWakeupSubscription(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sender, store, delivery := testSender()
		sender.client = acknowledgingClient()
		var output strings.Builder
		sender.log = slog.New(slog.NewJSONHandler(&output, nil))
		wakeups := &testWakeups{failures: 2}
		sender.wakeups = wakeups
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { sender.Run(ctx); close(done) }()
		synctest.Wait()
		require.EqualValues(t, 1, wakeups.attempts.Load())
		require.Contains(t, output.String(), `"event.name":"event_webhook.wakeup_subscribe_failed"`)
		require.Contains(t, output.String(), `"level":"WARN"`)
		require.False(t, wakeups.wake(ctx))

		// Without a subscription, the fallback poll still delivers.
		store.pending <- delivery
		time.Sleep(idleInterval) //nolint:omnaralint // Advance synctest's virtual clock.
		synctest.Wait()
		require.EqualValues(t, 1, store.completed.Load())

		time.Sleep(2 * resubscribeDelay) //nolint:omnaralint // Advance synctest's virtual clock.
		synctest.Wait()
		require.EqualValues(t, 3, wakeups.attempts.Load())
		store.pending <- delivery
		require.True(t, wakeups.wake(ctx))
		synctest.Wait()
		require.EqualValues(t, 2, store.completed.Load())
		cancel()
		<-done
		require.EqualValues(t, 1, wakeups.unsubscribed.Load())
	})
}

func TestSenderStopsRetryingWakeupSubscriptionOnShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sender, _, _ := testSender()
		wakeups := &testWakeups{failures: math.MaxInt}
		sender.wakeups = wakeups
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { sender.Run(ctx); close(done) }()
		synctest.Wait()
		cancel()
		<-done
		require.EqualValues(t, 1, wakeups.attempts.Load())
		require.Zero(t, wakeups.unsubscribed.Load())
	})
}
