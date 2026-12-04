//go:build integration

package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/testutil/integrationredis"
	"github.com/stretchr/testify/require"
)

var (
	testReplicaA       = uuid.MustParse("10000000-0000-0000-0000-000000000001")
	testReplicaB       = uuid.MustParse("10000000-0000-0000-0000-000000000002")
	testReplicaMissing = uuid.MustParse("10000000-0000-0000-0000-000000000003")
)

func TestRedisPresenceStoreOwnerCAS(t *testing.T) {
	ctx := context.Background()
	client := integrationredis.OpenClient(t)
	store, err := NewRedisPresenceStore(client)
	require.NoError(t, err, "create presence store")

	machineID := uuid.New()
	runtimeID := uuid.New()
	connectionID := uuid.New()
	require.NoError(t, store.PutIfRuntime(
		ctx,
		machineID,
		DaemonPresence{
			PresenceOwner: PresenceOwner{ReplicaID: testReplicaA, RuntimeID: runtimeID, ConnectionID: connectionID},
		},
		time.Minute,
	), "put presence")
	require.Error(t, store.DeleteIfOwned(
		ctx,
		uuid.Nil,
		PresenceOwner{RuntimeID: runtimeID, ReplicaID: testReplicaA, ConnectionID: connectionID},
	), "DeleteIfOwned accepted nil machine id")
	require.ErrorIs(t, store.Refresh(ctx, machineID,
		PresenceOwner{RuntimeID: uuid.New(), ReplicaID: testReplicaA, ConnectionID: connectionID},
		time.Minute), ErrPresenceNotOwned, "refresh wrong runtime error")
	require.ErrorIs(t, store.Refresh(ctx, machineID,
		PresenceOwner{RuntimeID: runtimeID, ReplicaID: testReplicaB, ConnectionID: connectionID},
		time.Minute), ErrPresenceNotOwned, "refresh wrong replica error")
	require.ErrorIs(t, store.Refresh(ctx, machineID,
		PresenceOwner{RuntimeID: runtimeID, ReplicaID: testReplicaA, ConnectionID: uuid.New()},
		time.Minute), ErrPresenceNotOwned, "refresh wrong connection error")
	require.NoError(t, store.Refresh(ctx, machineID,
		PresenceOwner{RuntimeID: runtimeID, ReplicaID: testReplicaA, ConnectionID: connectionID},
		time.Minute), "refresh owner")
	require.NoError(t, store.DeleteIfOwned(
		ctx,
		machineID,
		PresenceOwner{RuntimeID: uuid.New(), ReplicaID: testReplicaA, ConnectionID: connectionID},
	), "delete wrong owner")
	if _, ok, err := store.Get(ctx, machineID); err != nil || !ok {
		t.Fatalf("presence after wrong-owner delete ok=%v err=%v", ok, err)
	}
	require.NoError(t, store.DeleteIfOwned(
		ctx,
		machineID,
		PresenceOwner{RuntimeID: runtimeID, ReplicaID: testReplicaA, ConnectionID: uuid.New()},
	), "delete wrong connection")
	if _, ok, err := store.Get(ctx, machineID); err != nil || !ok {
		t.Fatalf("presence after wrong-connection delete ok=%v err=%v", ok, err)
	}
	require.NoError(t, store.DeleteIfOwned(ctx, machineID,
		PresenceOwner{RuntimeID: runtimeID, ReplicaID: testReplicaA, ConnectionID: connectionID}), "delete owner")
	if _, ok, err := store.Get(ctx, machineID); err != nil || ok {
		t.Fatalf("presence after owner delete ok=%v err=%v", ok, err)
	}
	require.ErrorIs(t, store.Refresh(ctx, machineID,
		PresenceOwner{RuntimeID: runtimeID, ReplicaID: testReplicaA, ConnectionID: connectionID},
		time.Minute), ErrPresenceNotOwned, "refresh missing presence error")
	require.NoError(t, store.PutIfRuntime(
		ctx,
		machineID,
		DaemonPresence{
			PresenceOwner: PresenceOwner{ReplicaID: testReplicaA, RuntimeID: runtimeID, ConnectionID: connectionID},
		},
		time.Minute,
	), "restore presence")
	require.ErrorIs(t, store.PutIfMissing(
		ctx,
		machineID,
		DaemonPresence{
			PresenceOwner: PresenceOwner{ReplicaID: testReplicaMissing, RuntimeID: runtimeID, ConnectionID: uuid.New()},
		},
		time.Minute,
	), ErrPresenceNotOwned, "put-if-missing existing presence error")
	require.ErrorIs(t, store.PutIfRuntime(
		ctx,
		machineID,
		DaemonPresence{
			PresenceOwner: PresenceOwner{ReplicaID: testReplicaB, RuntimeID: uuid.New(), ConnectionID: uuid.New()},
		},
		time.Minute,
	), ErrPresenceNotOwned, "put-if-runtime wrong runtime error")
	unchanged, ok, err := store.Get(ctx, machineID)
	require.NoError(t, err, "presence after wrong-runtime put-if ok")
	require.True(t, ok, "presence after wrong-runtime put-if ok")
	if unchanged.RuntimeID != runtimeID || unchanged.ReplicaID != testReplicaA || unchanged.ConnectionID != connectionID {
		t.Fatalf("wrong-runtime put-if changed presence to %+v", unchanged)
	}
	replacementConnectionID := uuid.New()
	require.NoError(t, store.PutIfRuntime(
		ctx,
		machineID,
		DaemonPresence{
			PresenceOwner: PresenceOwner{ReplicaID: testReplicaB, RuntimeID: runtimeID, ConnectionID: replacementConnectionID},
		},
		time.Minute,
	), "put-if-runtime same runtime")
	replaced, ok, err := store.Get(ctx, machineID)
	require.NoError(t, err, "presence after same-runtime put-if ok")
	require.True(t, ok, "presence after same-runtime put-if ok")
	if replaced.RuntimeID != runtimeID || replaced.ReplicaID != testReplicaB ||
		replaced.ConnectionID != replacementConnectionID {
		t.Fatalf("same-runtime put-if presence = %+v, want replacement connection", replaced)
	}
	require.NoError(t, store.DeleteIfOwned(
		ctx,
		machineID,
		PresenceOwner{RuntimeID: runtimeID, ReplicaID: testReplicaB, ConnectionID: replacementConnectionID},
	), "delete replaced presence")
	missingPresence := DaemonPresence{
		PresenceOwner: PresenceOwner{ReplicaID: testReplicaMissing, RuntimeID: runtimeID, ConnectionID: uuid.New()},
	}
	require.NoError(t, store.PutIfMissing(ctx, machineID, missingPresence, time.Minute), "put-if-missing absent presence")
	storedMissing, ok, err := store.Get(ctx, machineID)
	require.NoError(t, err, "presence after put-if-missing ok")
	require.True(t, ok, "presence after put-if-missing ok")
	if storedMissing.RuntimeID != runtimeID || storedMissing.ReplicaID != missingPresence.ReplicaID ||
		storedMissing.ConnectionID != missingPresence.ConnectionID {
		t.Fatalf("put-if-missing presence = %+v, want %+v", storedMissing, missingPresence)
	}
}

func TestRedisPresenceStoreRejectsMismatchedRuntimePresenceOwner(t *testing.T) {
	ctx := context.Background()
	client := integrationredis.OpenClient(t)
	store, err := NewRedisPresenceStore(client)
	require.NoError(t, err, "create presence store")

	runtimeID := uuid.New()
	otherRuntimeID := uuid.New()
	presence := DaemonPresence{
		PresenceOwner: PresenceOwner{ReplicaID: testReplicaA, RuntimeID: otherRuntimeID, ConnectionID: uuid.New()},
	}
	const mismatch = "runtime presence key must match presence owner"
	require.ErrorContains(t, store.PutRuntime(ctx, runtimeID, presence, time.Minute), mismatch, "PutRuntime")
	require.ErrorContains(t, store.PutRuntimeIfMissing(ctx, runtimeID, presence, time.Minute), mismatch,
		"PutRuntimeIfMissing")
	require.ErrorContains(t, store.RefreshRuntime(ctx, runtimeID, presence.PresenceOwner, time.Minute), mismatch,
		"RefreshRuntime")
	require.ErrorContains(t, store.DeleteRuntimeIfOwned(ctx, runtimeID, presence.PresenceOwner), mismatch,
		"DeleteRuntimeIfOwned")
}

func TestRedisPresenceStoreRejectsInvalidIdentity(t *testing.T) {
	ctx := context.Background()
	client := integrationredis.OpenClient(t)
	store, err := NewRedisPresenceStore(client)
	require.NoError(t, err, "create presence store")

	for _, tc := range []struct {
		name  string
		field string
		value string
	}{
		{name: "invalid runtime", field: "runtime_id", value: "not-a-uuid"},
		{name: "nil replica", field: "replica_id", value: uuid.Nil.String()},
		{name: "uppercase runtime", field: "runtime_id", value: "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA"},
		{name: "compact replica", field: "replica_id", value: "aaaaaaaaaaaa4aaa8aaaaaaaaaaaaaaa"},
		{name: "urn connection", field: "connection_id", value: "urn:uuid:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			machineID := uuid.New()
			record := map[string]any{
				"runtime_id":    uuid.New(),
				"replica_id":    uuid.New(),
				"connection_id": uuid.New(),
			}
			record[tc.field] = tc.value
			body, err := json.Marshal(record)
			require.NoError(t, err, "marshal invalid presence")
			require.NoError(t, client.Set(ctx, daemonPresenceKey(machineID), body, time.Minute), "seed invalid presence")
			if _, ok, err := store.Get(ctx, machineID); ok || !errors.Is(err, errInvalidPresence) {
				t.Fatalf("get invalid presence ok=%v err=%v, want invalid presence error", ok, err)
			}
		})
	}
}

func TestRedisPresenceStoreRejectsRuntimeIdentityMismatchedWithKey(t *testing.T) {
	ctx := context.Background()
	client := integrationredis.OpenClient(t)
	store, err := NewRedisPresenceStore(client)
	require.NoError(t, err, "create presence store")

	runtimeID := uuid.New()
	body, err := json.Marshal(DaemonPresence{PresenceOwner: PresenceOwner{
		RuntimeID:    uuid.New(),
		ReplicaID:    uuid.New(),
		ConnectionID: uuid.New(),
	}})
	require.NoError(t, err, "marshal mismatched runtime presence")
	require.NoError(t, client.Set(ctx, daemonRuntimePresenceKey(runtimeID), body, time.Minute),
		"seed mismatched runtime presence")
	if _, ok, err := store.GetRuntime(ctx, runtimeID); ok || !errors.Is(err, errInvalidPresence) {
		t.Fatalf("get mismatched runtime presence ok=%v err=%v, want invalid presence error", ok, err)
	}
}

func TestRedisPresenceStoreRejectsMalformedRecord(t *testing.T) {
	ctx := context.Background()
	client := integrationredis.OpenClient(t)
	store, err := NewRedisPresenceStore(client)
	require.NoError(t, err, "create presence store")
	machineID := uuid.New()
	require.NoError(t, client.Set(ctx, daemonPresenceKey(machineID), []byte(`{"runtime_id":`), time.Minute),
		"seed malformed presence")
	if _, ok, err := store.Get(ctx, machineID); ok || !errors.Is(err, errInvalidPresence) {
		t.Fatalf("get malformed presence ok=%v err=%v, want invalid presence error", ok, err)
	}
}

func TestRedisPresenceStorePutRuntimeIfMissingDoesNotReplaceOwner(t *testing.T) {
	ctx := context.Background()
	client := integrationredis.OpenClient(t)
	store, err := NewRedisPresenceStore(client)
	require.NoError(t, err, "create presence store")

	runtimeID := uuid.New()
	first := DaemonPresence{
		PresenceOwner: PresenceOwner{ReplicaID: testReplicaA, RuntimeID: runtimeID, ConnectionID: uuid.New()},
	}
	second := DaemonPresence{
		PresenceOwner: PresenceOwner{ReplicaID: testReplicaB, RuntimeID: runtimeID, ConnectionID: uuid.New()},
	}
	require.NoError(t, store.PutRuntimeIfMissing(ctx, runtimeID, first, time.Minute), "put first runtime presence")
	require.ErrorIs(t, store.PutRuntimeIfMissing(ctx, runtimeID, second, time.Minute), ErrPresenceNotOwned,
		"put second runtime presence error")
	stored, ok, err := store.GetRuntime(ctx, runtimeID)
	require.NoError(t, err, "get runtime presence ok")
	require.True(t, ok, "get runtime presence ok")
	if stored.ReplicaID != first.ReplicaID || stored.ConnectionID != first.ConnectionID {
		t.Fatalf("runtime presence was replaced by SetNX path: got %+v want %+v", stored, first)
	}
}

func TestRoutedPublisherRoutesRuntimeEndedByRuntimePresence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := integrationredis.OpenClient(t)
	presence, err := NewRedisPresenceStore(client)
	require.NoError(t, err, "create presence store")
	bus, err := NewRedisBus(client, nil)
	require.NoError(t, err, "create redis bus")

	machineID := uuid.New()
	oldRuntimeID := uuid.New()
	newRuntimeID := uuid.New()
	oldReplicaID := uuid.New()
	newReplicaID := uuid.New()
	require.NoError(t, presence.PutRuntime(
		ctx,
		oldRuntimeID,
		DaemonPresence{
			PresenceOwner: PresenceOwner{ReplicaID: oldReplicaID, RuntimeID: oldRuntimeID, ConnectionID: uuid.New()},
		},
		time.Minute,
	), "put old runtime presence")
	require.NoError(t, presence.PutIfRuntime(
		ctx,
		machineID,
		DaemonPresence{
			PresenceOwner: PresenceOwner{ReplicaID: newReplicaID, RuntimeID: newRuntimeID, ConnectionID: uuid.New()},
		},
		time.Minute,
	), "put current machine presence")

	received := make(chan WakeupMessage, 1)
	sub, err := bus.SubscribeDaemonReplicaWakeups(ctx, oldReplicaID, func(_ context.Context, body WakeupMessage) {
		received <- body
	})
	require.NoError(t, err, "subscribe old replica")
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	newReplicaReceived := make(chan WakeupMessage, 1)
	wrongSub, err := bus.SubscribeDaemonReplicaWakeups(ctx, newReplicaID, func(_ context.Context, body WakeupMessage) {
		newReplicaReceived <- body
	})
	require.NoError(t, err, "subscribe new replica")
	t.Cleanup(func() { _ = wrongSub.Unsubscribe() })

	publisher := newTestRoutedPublisher(t, RoutedPublisherPorts{DaemonWakeups: bus}, presence, nil)
	publisher.PublishPostCommit(ctx, DaemonRuntimeEndedCommitted{
		MachineID: machineID,
		RuntimeID: oldRuntimeID,
		Cause:     DaemonRuntimeEndReconnect,
	})

	select {
	case body := <-received:
		if body.Type != WakeupTypeDaemonRuntimeEnded ||
			body.RuntimeID == nil ||
			*body.RuntimeID != oldRuntimeID ||
			body.RuntimeEndCause != DaemonRuntimeEndReconnect {
			t.Fatalf("received wakeup = %+v, want runtime-ended for old runtime", body)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for runtime-routed wakeup: %v", ctx.Err())
	}
	select {
	case body := <-newReplicaReceived:
		t.Fatalf("current machine replica received old runtime-ended wakeup %+v", body)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestRoutedPublisherUsesRedisPresenceAndReplicaWakeupChannel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := integrationredis.OpenClient(t)
	presence, err := NewRedisPresenceStore(client)
	require.NoError(t, err, "create presence store")
	bus, err := NewRedisBus(client, nil)
	require.NoError(t, err, "create redis bus")

	replicaID := uuid.New()
	machineID := uuid.New()
	runtimeID := uuid.New()
	require.NoError(t, presence.PutIfRuntime(
		ctx,
		machineID,
		DaemonPresence{
			PresenceOwner: PresenceOwner{ReplicaID: replicaID, RuntimeID: runtimeID, ConnectionID: uuid.New()},
		},
		time.Minute,
	), "put presence")

	received := make(chan WakeupMessage, 1)
	sub, err := bus.SubscribeDaemonReplicaWakeups(ctx, replicaID, func(_ context.Context, body WakeupMessage) {
		received <- body
	})
	require.NoError(t, err, "subscribe")
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	wrongReplicaReceived := make(chan WakeupMessage, 1)
	wrongReplicaID := uuid.New()
	wrongSub, err := bus.SubscribeDaemonReplicaWakeups(ctx, wrongReplicaID, func(_ context.Context, body WakeupMessage) {
		wrongReplicaReceived <- body
	})
	require.NoError(t, err, "subscribe wrong replica")
	t.Cleanup(func() { _ = wrongSub.Unsubscribe() })

	publisher := newTestRoutedPublisher(t, RoutedPublisherPorts{DaemonWakeups: bus}, presence, nil)
	publisher.PublishPostCommit(ctx, DaemonWorkCommitted{MachineID: machineID})

	select {
	case body := <-received:
		require.Equal(t, WakeupTypeDaemonWork, body.Type, "received wakeup = %+v", body)
		require.Equal(t, machineID, body.MachineID, "received wakeup = %+v", body)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for routed redis wakeup: %v", ctx.Err())
	}
	select {
	case body := <-wrongReplicaReceived:
		t.Fatalf("wrong replica received wakeup %+v", body)
	case <-time.After(100 * time.Millisecond):
	}
}
