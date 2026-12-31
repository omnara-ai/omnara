//go:build integration

package notifications

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/integrationredis"
	"github.com/stretchr/testify/require"
)

func TestAgentEventWakeupBusPublishSubscribeRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := integrationredis.OpenClient(t)
	bus, err := NewRedisBus(client, nil)
	require.NoError(t, err, "create redis bus")

	agentID := uuid.New()
	otherAgentID := uuid.New()

	received := make(chan struct{}, 4)
	sub, err := bus.SubscribeAgentEventWakeups(ctx, agentID, func(context.Context) {
		received <- struct{}{}
	})
	require.NoError(t, err, "subscribe agent events")
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	wrong := make(chan struct{}, 4)
	wrongSub, err := bus.SubscribeAgentEventWakeups(ctx, otherAgentID, func(context.Context) {
		wrong <- struct{}{}
	})
	require.NoError(t, err, "subscribe other agent events")
	t.Cleanup(func() { _ = wrongSub.Unsubscribe() })

	require.NoError(t, bus.PublishAgentEventWakeup(ctx, agentID), "publish agent event wakeup")

	select {
	case <-received:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for agent-event wakeup: %v", ctx.Err())
	}
	select {
	case <-wrong:
		t.Fatalf("wrong agent channel received wakeup")
	case <-time.After(100 * time.Millisecond):
	}

	streamReceived := make(chan json.RawMessage, 4)
	streamSub, err := bus.SubscribeAgentStreamDeltas(ctx, agentID, func(_ context.Context, payload json.RawMessage) {
		streamReceived <- payload
	})
	require.NoError(t, err, "subscribe agent stream")
	t.Cleanup(func() { _ = streamSub.Unsubscribe() })
	streamPayload := json.RawMessage(`{"seq":1,"event":{"kind":"text_delta","delta":"hi"}}`)
	require.NoError(t, bus.PublishAgentStreamDelta(ctx, agentID, streamPayload), "publish stream delta")
	select {
	case got := <-streamReceived:
		require.Equal(t, string(streamPayload), string(got), "stream payload = %s, want %s", got, streamPayload)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for stream delta: %v", ctx.Err())
	}
	select {
	case <-received:
		t.Fatalf("event subscriber received stream delta")
	case <-time.After(100 * time.Millisecond):
	}
}

// Redis pub/sub ignores the database number, so other packages' integration
// tests can publish to this shared channel too. Assertions tolerate extra
// wakeups and never require silence.
func TestEventWebhookWakeupReachesEveryWorkerAfterCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := integrationredis.OpenClient(t)
	bus, err := NewRedisBus(client, nil)
	require.NoError(t, err, "create redis bus")
	presence, err := NewRedisPresenceStore(client)
	require.NoError(t, err, "create presence store")
	publisher, err := NewRoutedPublisher(RoutedPublisherPorts{
		DaemonWakeups: bus, AgentEventWakeups: bus, ToolCallUpdates: bus, WorkerControls: bus,
		EventWebhookWakeups: bus,
	}, presence, nil, nil)
	require.NoError(t, err, "create routed publisher")
	t.Cleanup(publisher.Close)

	workers := make([]chan struct{}, 2)
	for i := range workers {
		workers[i] = make(chan struct{}, 16)
		sub, err := bus.SubscribeEventWebhookWakeups(ctx, func(context.Context) {
			select {
			case workers[i] <- struct{}{}:
			default:
			}
		})
		require.NoError(t, err, "subscribe worker %d", i)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
	}

	tx := NewTxNotifications()
	tx.AddEventWebhookDeliveries()
	tx.Flush(ctx, publisher)
	for i, received := range workers {
		select {
		case <-received:
		case <-ctx.Done():
			t.Fatalf("worker %d timed out waiting for event webhook wakeup: %v", i, ctx.Err())
		}
	}

	stopped := workers[0]
	var unsubscribed atomic.Bool
	sub, err := bus.SubscribeEventWebhookWakeups(ctx, func(context.Context) {
		if unsubscribed.Load() {
			t.Error("handler ran after unsubscribe")
		}
	})
	require.NoError(t, err)
	require.NoError(t, sub.Unsubscribe())
	unsubscribed.Store(true)
	require.NoError(t, bus.PublishEventWebhookWakeup(ctx), "publish event webhook wakeup")
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for direct event webhook wakeup: %v", ctx.Err())
	}
}

func TestAgentToolCallUpdateBusPublishSubscribeRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := integrationredis.OpenClient(t)
	bus, err := NewRedisBus(client, nil)
	require.NoError(t, err, "create redis bus")

	agentID := uuid.New()
	toolCallID := uuid.New()
	received := make(chan ToolCallUpdatedCommitted, 1)
	sub, err := bus.SubscribeAgentToolCallUpdates(
		ctx,
		agentID,
		func(_ context.Context, update ToolCallUpdatedCommitted) {
			received <- update
		},
	)
	require.NoError(t, err, "subscribe tool call updates")
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	want := ToolCallUpdatedCommitted{
		AgentID:    agentID,
		ToolCallID: toolCallID,
		State:      "ready",
		InteractionUpdate: &AgentInteractionUpdate{
			ID: uuid.New(), InteractionKind: "permission", State: "resolved",
		},
	}
	require.NoError(t, bus.PublishAgentToolCallUpdate(ctx, want), "publish tool call update")

	select {
	case got := <-received:
		require.True(t, reflect.DeepEqual(got, want), "tool call update = %+v, want %+v", got, want)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for tool call update: %v", ctx.Err())
	}
}

func TestAgentEventWakeupBusMultiplexesSameAgentSubscriptions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := integrationredis.OpenClient(t)
	bus, err := NewRedisBus(client, nil)
	require.NoError(t, err, "create redis bus")

	agentID := uuid.New()
	receivedA := make(chan struct{}, 2)
	subA, err := bus.SubscribeAgentEventWakeups(ctx, agentID, func(context.Context) {
		receivedA <- struct{}{}
	})
	require.NoError(t, err, "subscribe agent events A")
	t.Cleanup(func() { _ = subA.Unsubscribe() })

	receivedB := make(chan struct{}, 2)
	subB, err := bus.SubscribeAgentEventWakeups(ctx, agentID, func(context.Context) {
		receivedB <- struct{}{}
	})
	require.NoError(t, err, "subscribe agent events B")
	t.Cleanup(func() { _ = subB.Unsubscribe() })

	bus.mu.Lock()
	fanoutCount := len(bus.agentEventFanouts)
	fanout := bus.agentEventFanouts[agentID]
	bus.mu.Unlock()
	if fanoutCount != 1 || fanout == nil {
		t.Fatalf("agent fanouts = %d, fanout exists = %v; want one fanout for agent", fanoutCount, fanout != nil)
	}
	fanout.mu.Lock()
	subscriberCount := len(fanout.subscribers)
	fanout.mu.Unlock()
	require.Equal(t, 2, subscriberCount, "fanout subscribers")

	require.NoError(t, bus.PublishAgentEventWakeup(ctx, agentID), "publish agent event wakeup")
	assertAgentEventWakeupReceived(t, ctx, receivedA)
	assertAgentEventWakeupReceived(t, ctx, receivedB)

	require.NoError(t, subA.Unsubscribe(), "unsubscribe A")
	bus.mu.Lock()
	fanout = bus.agentEventFanouts[agentID]
	bus.mu.Unlock()
	require.NotNil(t, fanout, "fanout removed while one subscriber remains")
	fanout.mu.Lock()
	subscriberCount = len(fanout.subscribers)
	fanout.mu.Unlock()
	require.Equal(t, 1, subscriberCount, "fanout subscribers after unsubscribe A")

	require.NoError(t, bus.PublishAgentEventWakeup(ctx, agentID), "publish second agent event wakeup")
	assertAgentEventWakeupReceived(t, ctx, receivedB)
	select {
	case <-receivedA:
		t.Fatalf("unsubscribed handler received message")
	case <-time.After(100 * time.Millisecond):
	}

	require.NoError(t, subB.Unsubscribe(), "unsubscribe B")
	bus.mu.Lock()
	_, ok := bus.agentEventFanouts[agentID]
	bus.mu.Unlock()
	require.False(t, ok, "fanout remains after final subscriber unsubscribed")
}

func TestAgentStreamDeltaBusMultiplexesSameAgentSubscriptions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := integrationredis.OpenClient(t)
	bus, err := NewRedisBus(client, nil)
	require.NoError(t, err, "create redis bus")

	agentID := uuid.New()
	receivedA := make(chan json.RawMessage, 2)
	subA, err := bus.SubscribeAgentStreamDeltas(ctx, agentID, func(_ context.Context, payload json.RawMessage) {
		receivedA <- payload
	})
	require.NoError(t, err, "subscribe agent stream A")
	t.Cleanup(func() { _ = subA.Unsubscribe() })

	receivedB := make(chan json.RawMessage, 2)
	subB, err := bus.SubscribeAgentStreamDeltas(ctx, agentID, func(_ context.Context, payload json.RawMessage) {
		receivedB <- payload
	})
	require.NoError(t, err, "subscribe agent stream B")
	t.Cleanup(func() { _ = subB.Unsubscribe() })

	bus.mu.Lock()
	fanoutCount := len(bus.streamDeltaFanouts)
	fanout := bus.streamDeltaFanouts[agentID]
	bus.mu.Unlock()
	if fanoutCount != 1 || fanout == nil {
		t.Fatalf("stream fanouts = %d, fanout exists = %v; want one fanout for agent", fanoutCount, fanout != nil)
	}
	fanout.mu.Lock()
	subscriberCount := len(fanout.subscribers)
	fanout.mu.Unlock()
	require.Equal(t, 2, subscriberCount, "stream fanout subscribers")

	firstPayload := json.RawMessage(`{"seq":1}`)
	require.NoError(t, bus.PublishAgentStreamDelta(ctx, agentID, firstPayload), "publish first stream delta")
	assertAgentStreamDeltaReceived(t, ctx, receivedA, firstPayload)
	assertAgentStreamDeltaReceived(t, ctx, receivedB, firstPayload)

	require.NoError(t, subA.Unsubscribe(), "unsubscribe stream A")
	bus.mu.Lock()
	fanout = bus.streamDeltaFanouts[agentID]
	bus.mu.Unlock()
	require.NotNil(t, fanout, "stream fanout removed while one subscriber remains")
	fanout.mu.Lock()
	subscriberCount = len(fanout.subscribers)
	fanout.mu.Unlock()
	require.Equal(t, 1, subscriberCount, "stream fanout subscribers after unsubscribe A")

	secondPayload := json.RawMessage(`{"seq":2}`)
	require.NoError(t, bus.PublishAgentStreamDelta(ctx, agentID, secondPayload), "publish second stream delta")
	assertAgentStreamDeltaReceived(t, ctx, receivedB, secondPayload)
	select {
	case payload := <-receivedA:
		t.Fatalf("unsubscribed stream handler received payload %s", payload)
	case <-time.After(100 * time.Millisecond):
	}

	require.NoError(t, subB.Unsubscribe(), "unsubscribe stream B")
	bus.mu.Lock()
	_, ok := bus.streamDeltaFanouts[agentID]
	bus.mu.Unlock()
	require.False(t, ok, "stream fanout remains after final subscriber unsubscribed")
}

func TestRedisBusRejectsNilRoutingIDs(t *testing.T) {
	ctx := context.Background()
	client := integrationredis.OpenClient(t)
	bus, err := NewRedisBus(client, nil)
	require.NoError(t, err, "create redis bus")

	checks := []struct {
		name string
		call func() error
	}{
		{
			name: "publish daemon wakeup",
			call: func() error {
				return bus.PublishDaemonReplicaWakeup(ctx, uuid.Nil,
					WakeupMessage{Type: WakeupTypeDaemonWork, MachineID: uuid.New()})
			},
		},
		{
			name: "subscribe daemon wakeup",
			call: func() error {
				_, err := bus.SubscribeDaemonReplicaWakeups(ctx, uuid.Nil, func(context.Context, WakeupMessage) {})
				return err
			},
		},
		{
			name: "publish agent event",
			call: func() error {
				return bus.PublishAgentEventWakeup(ctx, uuid.Nil)
			},
		},
		{
			name: "subscribe agent event",
			call: func() error {
				_, err := bus.SubscribeAgentEventWakeups(ctx, uuid.Nil, func(context.Context) {})
				return err
			},
		},
		{
			name: "publish agent stream delta",
			call: func() error {
				return bus.PublishAgentStreamDelta(ctx, uuid.Nil, json.RawMessage(`{"seq":1}`))
			},
		},
		{
			name: "subscribe agent stream delta",
			call: func() error {
				_, err := bus.SubscribeAgentStreamDeltas(ctx, uuid.Nil, func(context.Context, json.RawMessage) {})
				return err
			},
		},
		{
			name: "publish worker control",
			call: func() error {
				return bus.PublishWorkerControl(ctx, uuid.Nil, NewWorkerControlCancel(uuid.New(), uuid.New()))
			},
		},
		{
			name: "subscribe worker control",
			call: func() error {
				_, err := bus.SubscribeWorkerControl(ctx, uuid.Nil, func(context.Context, WorkerControl) {})
				return err
			},
		},
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			require.Error(t, check.call(), "Redis bus accepted a nil routing id")
		})
	}
}

func TestRedisBusRejectsNilHandlers(t *testing.T) {
	ctx := context.Background()
	client := integrationredis.OpenClient(t)
	bus, err := NewRedisBus(client, nil)
	require.NoError(t, err, "create redis bus")

	checks := []struct {
		name string
		call func() error
	}{
		{
			name: "daemon wakeup",
			call: func() error {
				_, err := bus.SubscribeDaemonReplicaWakeups(ctx, uuid.New(), nil)
				return err
			},
		},
		{
			name: "agent event",
			call: func() error {
				_, err := bus.SubscribeAgentEventWakeups(ctx, uuid.New(), nil)
				return err
			},
		},
		{
			name: "agent stream delta",
			call: func() error {
				_, err := bus.SubscribeAgentStreamDeltas(ctx, uuid.New(), nil)
				return err
			},
		},
		{
			name: "worker control",
			call: func() error {
				_, err := bus.SubscribeWorkerControl(ctx, uuid.New(), nil)
				return err
			},
		},
		{
			name: "event webhook wakeup",
			call: func() error {
				_, err := bus.SubscribeEventWebhookWakeups(ctx, nil)
				return err
			},
		},
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			require.Error(t, check.call(), "Redis bus accepted a nil handler")
		})
	}
}

func TestDaemonWakeupBusDropsInvalidPayloadFromRedis(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := integrationredis.OpenClient(t)
	bus, err := NewRedisBus(client, nil)
	require.NoError(t, err, "create redis bus")

	replicaID := uuid.New()
	received := make(chan WakeupMessage, 1)
	sub, err := bus.SubscribeDaemonReplicaWakeups(ctx, replicaID, func(_ context.Context, msg WakeupMessage) {
		received <- msg
	})
	require.NoError(t, err, "subscribe daemon wakeup")
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	channel := daemonReplicaWakeupChannel(replicaID)
	for _, payload := range [][]byte{
		[]byte(`{"type":`),
		[]byte(`{"type":"daemon_work","machine_id":"00000000-0000-0000-0000-000000000000"}`),
	} {
		require.NoError(t, client.Publish(ctx, channel, payload), "publish invalid daemon wakeup directly")
	}
	valid := WakeupMessage{Type: WakeupTypeDaemonWork, MachineID: uuid.New()}
	payload, err := json.Marshal(valid)
	require.NoError(t, err, "marshal valid daemon wakeup")
	require.NoError(t, client.Publish(ctx, channel, payload), "publish valid daemon wakeup directly")
	select {
	case got := <-received:
		require.Equal(t, valid.Type, got.Type, "daemon wakeup = %+v, want %+v", got, valid)
		require.Equal(t, valid.MachineID, got.MachineID, "daemon wakeup = %+v, want %+v", got, valid)
		require.Nil(t, got.RuntimeID, "daemon wakeup = %+v, want %+v", got, valid)
		require.Len(t, got.ProcessIDs, 0, "daemon wakeup = %+v, want %+v", got, valid)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for valid daemon wakeup: %v", ctx.Err())
	}
}

func TestAgentBusUnsubscribeWaitsForInFlightHandler(t *testing.T) {
	for name, tc := range map[string]struct {
		subscribe func(*RedisBus, context.Context, uuid.UUID, func()) (Subscription, error)
		publish   func(*RedisBus, context.Context, uuid.UUID) error
	}{
		"event_wakeup": {
			subscribe: func(bus *RedisBus, ctx context.Context, agentID uuid.UUID, handler func()) (Subscription, error) {
				return bus.SubscribeAgentEventWakeups(ctx, agentID, func(context.Context) { handler() })
			},
			publish: func(bus *RedisBus, ctx context.Context, agentID uuid.UUID) error {
				return bus.PublishAgentEventWakeup(ctx, agentID)
			},
		},
		"stream_delta": {
			subscribe: func(bus *RedisBus, ctx context.Context, agentID uuid.UUID, handler func()) (Subscription, error) {
				return bus.SubscribeAgentStreamDeltas(ctx, agentID, func(context.Context, json.RawMessage) { handler() })
			},
			publish: func(bus *RedisBus, ctx context.Context, agentID uuid.UUID) error {
				return bus.PublishAgentStreamDelta(ctx, agentID, json.RawMessage(`{"seq":1}`))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			parentCtx, cancelParent := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancelParent()

			client := integrationredis.OpenClient(t)
			bus, err := NewRedisBus(client, nil)
			require.NoError(t, err, "create redis bus")

			agentID := uuid.New()
			handlerEntered := make(chan struct{})
			releaseHandler := make(chan struct{})
			var enteredOnce sync.Once
			sub, err := tc.subscribe(bus, parentCtx, agentID, func() {
				enteredOnce.Do(func() { close(handlerEntered) })
				<-releaseHandler
			})
			require.NoError(t, err, "subscribe")

			require.NoError(t, tc.publish(bus, parentCtx, agentID), "publish")

			select {
			case <-handlerEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for handler to start")
			}

			unsubDone := make(chan error, 1)
			go func() { unsubDone <- sub.Unsubscribe() }()

			select {
			case err := <-unsubDone:
				close(releaseHandler)
				t.Fatalf("Unsubscribe returned (%v) while handler was still in flight", err)
			case <-time.After(150 * time.Millisecond):
			}

			close(releaseHandler)

			select {
			case err := <-unsubDone:
				require.NoError(t, err, "Unsubscribe")
			case <-time.After(2 * time.Second):
				t.Fatal("Unsubscribe did not return after handler released")
			}
		})
	}
}

func TestAgentEventWakeupBusSurvivesFirstSubscriberContextCancel(t *testing.T) {
	parentCtx, cancelParent := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelParent()

	client := integrationredis.OpenClient(t)
	bus, err := NewRedisBus(client, nil)
	require.NoError(t, err, "create redis bus")

	agentID := uuid.New()

	ctxA, cancelA := context.WithCancel(parentCtx)
	defer cancelA()
	receivedA := make(chan struct{}, 4)
	subA, err := bus.SubscribeAgentEventWakeups(ctxA, agentID, func(context.Context) {
		receivedA <- struct{}{}
	})
	require.NoError(t, err, "subscribe A")
	t.Cleanup(func() { _ = subA.Unsubscribe() })

	receivedB := make(chan struct{}, 4)
	subB, err := bus.SubscribeAgentEventWakeups(parentCtx, agentID, func(context.Context) {
		receivedB <- struct{}{}
	})
	require.NoError(t, err, "subscribe B")
	t.Cleanup(func() { _ = subB.Unsubscribe() })

	cancelA()

	select {
	case <-testutil.RequireType[*fanoutSubscription[struct{}]](t, subA).Done():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for A to drop out of fanout")
	}

	bus.mu.Lock()
	fanout := bus.agentEventFanouts[agentID]
	bus.mu.Unlock()
	require.NotNil(t, fanout, "fanout removed while subscriber B is still active")
	fanout.mu.Lock()
	count := len(fanout.subscribers)
	fanout.mu.Unlock()
	require.Equal(t, 1, count, "fanout subscriber count")

	require.NoError(t, bus.PublishAgentEventWakeup(parentCtx, agentID), "publish after A cancellation")
	assertAgentEventWakeupReceived(t, parentCtx, receivedB)
}

func TestWorkerControlBusRejectsInvalidCancelPublish(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := integrationredis.OpenClient(t)
	bus, err := NewRedisBus(client, nil)
	require.NoError(t, err, "create redis bus")

	workerID := uuid.New()
	agentID := uuid.New()
	runtimeID := uuid.New()
	cases := []struct {
		name     string
		workerID uuid.UUID
		msg      WorkerControl
	}{
		{name: "missing agent", workerID: workerID, msg: NewWorkerControlCancel(uuid.Nil, runtimeID)},
		{name: "missing runtime lock", workerID: workerID, msg: NewWorkerControlCancel(agentID, uuid.Nil)},
		{name: "missing kind", workerID: workerID, msg: WorkerControl{}},
		{name: "unknown kind", workerID: workerID, msg: WorkerControl{Kind: WorkerControlKind("stop")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, bus.PublishWorkerControl(ctx, tc.workerID, tc.msg),
				"PublishWorkerControl returned nil error, want validation failure")
		})
	}
}

func TestWorkerControlBusDropsInvalidCancelPayload(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := integrationredis.OpenClient(t)
	bus, err := NewRedisBus(client, nil)
	require.NoError(t, err, "create redis bus")

	workerID := uuid.New()
	received := make(chan WorkerControl, 2)
	sub, err := bus.SubscribeWorkerControl(ctx, workerID, func(_ context.Context, msg WorkerControl) {
		received <- msg
	})
	require.NoError(t, err, "subscribe worker control")
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	invalidPayload, err := json.Marshal(WorkerControl{
		Kind:   WorkerControlKindCancel,
		Cancel: &WorkerControlCancel{RuntimeLockID: uuid.New()},
	})
	require.NoError(t, err, "marshal invalid worker control cancel")
	require.NoError(t, client.Publish(ctx, workerControlChannel(workerID), invalidPayload),
		"publish invalid worker control payload")
	valid := NewWorkerControlCancel(uuid.New(), uuid.New())
	require.NoError(t, bus.PublishWorkerControl(ctx, workerID, valid), "publish valid worker control cancel")
	select {
	case got := <-received:
		assertWorkerControlCancel(t, got, valid.Cancel.AgentID, valid.Cancel.RuntimeLockID)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for valid worker-control cancel: %v", ctx.Err())
	}
}

func assertWorkerControlCancel(t *testing.T, got WorkerControl, agentID, runtimeID uuid.UUID) {
	t.Helper()
	require.Equal(t, WorkerControlKindCancel, got.Kind, "worker control = %+v, want cancel", got)
	require.NotNil(t, got.Cancel, "worker control = %+v, want cancel", got)
	require.Equal(t, agentID, got.Cancel.AgentID, "worker control cancel = %+v", got.Cancel)
	require.Equal(t, runtimeID, got.Cancel.RuntimeLockID, "worker control cancel = %+v", got.Cancel)
}

func assertAgentEventWakeupReceived(
	t *testing.T,
	ctx context.Context,
	ch <-chan struct{},
) {
	t.Helper()
	select {
	case <-ch:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for agent event: %v", ctx.Err())
	}
}

func assertAgentStreamDeltaReceived(
	t *testing.T,
	ctx context.Context,
	ch <-chan json.RawMessage,
	want json.RawMessage,
) {
	t.Helper()
	select {
	case got := <-ch:
		require.Equal(t, string(want), string(got), "agent stream payload = %s, want %s", got, want)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for agent stream payload: %v", ctx.Err())
	}
}
