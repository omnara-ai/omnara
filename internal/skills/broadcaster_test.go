package skills

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/stretchr/testify/require"
)

type fakeInbox struct {
	mu         sync.Mutex
	attempted  []capturedInboxCall
	published  []capturedInboxCall
	publishCB  func(call capturedInboxCall)
	publishErr func(call capturedInboxCall) error
	err        error
}

type machineWakerFunc func(context.Context, uuid.UUID, uuid.UUID) (bool, error)

func (f machineWakerFunc) WakeMachine(
	ctx context.Context,
	orgID, machineID uuid.UUID,
) (bool, error) {
	return f(ctx, orgID, machineID)
}

type capturedInboxCall struct {
	machineID    uuid.UUID
	kind         daemonprotocol.MessageType
	msg          daemonprotocol.Message
	replyChannel string
}

func (f *fakeInbox) Publish(
	_ context.Context,
	machineID uuid.UUID,
	kind daemonprotocol.MessageType,
	payload json.RawMessage,
	opts notifications.PublishOptions,
) error {
	var msg daemonprotocol.Message
	if err := json.Unmarshal(payload, &msg); err != nil {
		return err
	}
	call := capturedInboxCall{machineID: machineID, kind: kind, msg: msg, replyChannel: opts.ReplyChannel}
	f.mu.Lock()
	f.attempted = append(f.attempted, call)
	cb := f.publishCB
	publishErr := f.publishErr
	err := f.err
	f.mu.Unlock()
	if publishErr != nil {
		err = publishErr(call)
	}
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.published = append(f.published, call)
	f.mu.Unlock()
	if cb != nil {
		cb(call)
	}
	return nil
}

func (f *fakeInbox) snapshot() []capturedInboxCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]capturedInboxCall, len(f.published))
	copy(out, f.published)
	return out
}

func (f *fakeInbox) snapshotAttempts() []capturedInboxCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]capturedInboxCall, len(f.attempted))
	copy(out, f.attempted)
	return out
}

type fakeReplyBus struct {
	mu          sync.Mutex
	subscribers map[string][]func(context.Context, []byte)
}

func newFakeReplyBus() *fakeReplyBus {
	return &fakeReplyBus{subscribers: map[string][]func(context.Context, []byte){}}
}

func (b *fakeReplyBus) SubscribeChannel(
	_ context.Context,
	channel string,
	handler func(context.Context, []byte),
) (notifications.Subscription, error) {
	b.mu.Lock()
	b.subscribers[channel] = append(b.subscribers[channel], handler)
	b.mu.Unlock()
	return fakeSubscription{cancel: func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		handlers := b.subscribers[channel]
		filtered := handlers[:0]
		for _, h := range handlers {
			if &h != &handler {
				filtered = append(filtered, h)
			}
		}
		b.subscribers[channel] = filtered
	}}, nil
}

func (b *fakeReplyBus) deliver(channel string, payload []byte) {
	b.mu.Lock()
	handlers := append([]func(context.Context, []byte){}, b.subscribers[channel]...)
	b.mu.Unlock()
	for _, h := range handlers {
		h(context.Background(), payload)
	}
}

type fakeSubscription struct{ cancel func() }

func (s fakeSubscription) Unsubscribe() error {
	if s.cancel != nil {
		s.cancel()
	}
	return nil
}

const testArchiveDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

var testDownloadSigningKey = []byte("0123456789abcdef0123456789abcdef")

func newTestBroadcaster(t *testing.T, inbox *fakeInbox, bus *fakeReplyBus) *Broadcaster {
	t.Helper()
	b, err := NewBroadcaster(inbox, bus,
		machineWakerFunc(func(context.Context, uuid.UUID, uuid.UUID) (bool, error) { return true, nil }),
		testDownloadSigningKey)
	require.NoError(t, err, "new broadcaster")
	return b
}

func TestBroadcastAndAwaitRetriesWakeAcrossSleepTransition(t *testing.T) {
	inbox := &fakeInbox{}
	bus := newFakeReplyBus()
	orgID := uuid.New()
	machineID := uuid.New()
	var attempts atomic.Int64
	wakeCalls := make(chan [2]uuid.UUID, 2)
	inbox.publishErr = func(capturedInboxCall) error {
		if attempts.Add(1) <= 2 {
			return notifications.ErrDaemonOffline
		}
		return nil
	}
	inbox.publishCB = func(call capturedInboxCall) {
		bus.deliver(call.replyChannel, mustMarshalSkillReply(t, skillReportReply{
			RequestID: call.msg.SkillOffer.RequestID,
			SkillID:   call.msg.SkillOffer.SkillID,
			State:     daemonprotocol.SkillStateReady,
		}))
	}
	broadcaster, err := NewBroadcaster(
		inbox,
		bus,
		machineWakerFunc(func(_ context.Context, gotOrgID, gotMachineID uuid.UUID) (bool, error) {
			wakeCalls <- [2]uuid.UUID{gotOrgID, gotMachineID}
			return true, nil
		}),
		testDownloadSigningKey,
	)
	require.NoError(t, err, "new broadcaster")
	broadcaster.publishRetryInitial = time.Millisecond
	outcomes, err := broadcaster.BroadcastAndAwait(context.Background(), "skl_test", "skr_test", testArchiveDigest,
		[]BroadcastTarget{{OrgID: orgID, MachineID: machineID}}, time.Second)
	require.NoError(t, err, "broadcast")
	require.Len(t, outcomes, 1, "outcomes")
	require.True(t, outcomes[0].IsReady(), "outcomes")
	publishAttempts := inbox.snapshotAttempts()
	require.Equal(t, 3, len(publishAttempts), "publish attempts")
	for range 2 {
		select {
		case wakeCall := <-wakeCalls:
			if wakeCall != [2]uuid.UUID{orgID, machineID} {
				t.Fatalf("wake call = %v, want [%s %s]", wakeCall, orgID, machineID)
			}
		default:
			t.Fatal("offline target was not woken after each failed publish")
		}
	}
	firstOffer := publishAttempts[0].msg.SkillOffer
	secondOffer := publishAttempts[1].msg.SkillOffer
	if firstOffer.RequestID != secondOffer.RequestID || firstOffer.DownloadToken != secondOffer.DownloadToken {
		t.Fatalf("retried offer changed identity: first=%+v second=%+v", firstOffer, secondOffer)
	}
	require.Equal(t, publishAttempts[1].replyChannel, publishAttempts[0].replyChannel,
		"retried offer changed reply channel")
}

func TestBroadcastAndAwaitDoesNotRetryOfflineTargetWithoutWake(t *testing.T) {
	inbox := &fakeInbox{err: notifications.ErrDaemonOffline}
	bus := newFakeReplyBus()
	var wakeCalls atomic.Int64
	broadcaster, err := NewBroadcaster(
		inbox,
		bus,
		machineWakerFunc(func(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
			wakeCalls.Add(1)
			return false, nil
		}),
		testDownloadSigningKey,
	)
	require.NoError(t, err, "new broadcaster")
	outcomes, err := broadcaster.BroadcastAndAwait(context.Background(), "skl_test", "skr_test", testArchiveDigest,
		[]BroadcastTarget{{OrgID: uuid.New(), MachineID: uuid.New()}}, time.Second)
	require.NoError(t, err, "broadcast")
	require.Len(t, outcomes, 1, "outcomes")
	require.Equal(t, BroadcastStateOffline, outcomes[0].State, "outcomes")
	require.Len(t, inbox.snapshotAttempts(), 1, "publish attempts")
	require.Equal(t, int64(1), wakeCalls.Load(), "wake calls")
}

func TestBroadcastAndAwaitEmptyTargetsDoesNotPublish(t *testing.T) {
	inbox := &fakeInbox{}
	bus := newFakeReplyBus()
	outcomes, err := newTestBroadcaster(t, inbox, bus).BroadcastAndAwait(context.Background(), "skl_test", "skr_test",
		testArchiveDigest, nil, time.Second)
	require.NoError(t, err, "broadcast")
	require.Nil(t, outcomes, "outcomes")
	require.Len(t, inbox.snapshotAttempts(), 0, "publish attempts")
}

func TestPublishUntilOnlineRetriesUntilContextDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var attempts atomic.Int64
	inbox := &fakeInbox{}
	inbox.publishErr = func(capturedInboxCall) error {
		if attempts.Add(1) == 6 {
			cancel()
		}
		return notifications.ErrDaemonOffline
	}
	broadcaster := newTestBroadcaster(t, inbox, newFakeReplyBus())
	broadcaster.publishRetryInitial = time.Nanosecond

	err := broadcaster.publishUntilOnline(ctx, BroadcastTarget{OrgID: uuid.New(), MachineID: uuid.New()},
		json.RawMessage(`{"type":"skill_offer","payload":{}}`), "omnara:skillreply:test")

	require.ErrorIs(t, err, notifications.ErrDaemonOffline, "error = %v, want daemon offline", err)
	require.Equal(t, int64(6), attempts.Load(), "publish attempts")
}

func TestPublishUntilOnlineContextErrorIsNotTransport(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	inbox := &fakeInbox{}
	inbox.publishErr = func(capturedInboxCall) error {
		cancel()
		return context.Canceled
	}
	broadcaster := newTestBroadcaster(t, inbox, newFakeReplyBus())
	broadcaster.publishRetryInitial = time.Millisecond

	err := broadcaster.publishUntilOnline(ctx, BroadcastTarget{OrgID: uuid.New(), MachineID: uuid.New()},
		json.RawMessage(`{"type":"skill_offer","payload":{}}`), "omnara:skillreply:test")

	require.ErrorIs(t, err, notifications.ErrDaemonOffline, "error = %v, want daemon offline", err)
}

func TestBroadcastAndAwaitHappyPathMatchesReportsToTargets(t *testing.T) {
	inbox := &fakeInbox{}
	bus := newFakeReplyBus()
	machineA := uuid.New()
	machineB := uuid.New()
	orgID := uuid.New()
	inbox.publishCB = func(call capturedInboxCall) {
		bus.deliver(call.replyChannel, mustMarshalSkillReply(t, skillReportReply{
			RequestID: call.msg.SkillOffer.RequestID,
			SkillID:   call.msg.SkillOffer.SkillID,
			State:     daemonprotocol.SkillStateReady,
		}))
	}
	outcomes, err := newTestBroadcaster(t, inbox, bus).BroadcastAndAwait(context.Background(), "skl_test", "skr_test",
		testArchiveDigest, []BroadcastTarget{{OrgID: orgID, MachineID: machineA}, {OrgID: orgID, MachineID: machineB}},
		2*time.Second)
	require.NoError(t, err, "broadcast")
	require.Equal(t, 2, len(outcomes), "expected 2 outcomes")
	require.True(t, outcomes[0].IsReady(), "expected ready outcomes, got %+v", outcomes)
	require.True(t, outcomes[1].IsReady(), "expected ready outcomes, got %+v", outcomes)
	pubs := inbox.snapshot()
	require.Equal(t, 2, len(pubs), "expected 2 publishes")
	require.Equal(t, "skr_test", pubs[0].msg.SkillOffer.RevisionID, "offers must carry the revision public id: %+v", pubs)
	require.Equal(t, "skr_test", pubs[1].msg.SkillOffer.RevisionID, "offers must carry the revision public id: %+v", pubs)
	require.NotEqual(t, pubs[1].msg.SkillOffer.DownloadToken, pubs[0].msg.SkillOffer.DownloadToken,
		"offers for different machines must have distinct download capabilities")
	for _, pub := range pubs {
		machineID, err := publicid.Encode(publicid.KindMachine, pub.machineID)
		require.NoError(t, err, "encode machine id")
		offer := pub.msg.SkillOffer
		require.NoError(t, VerifyDownloadToken(testDownloadSigningKey, offer.DownloadToken, offer.SkillID,
			offer.RevisionID, machineID, offer.DownloadExpiresAt, time.Now()), "verify machine-bound offer")
	}
	require.Equal(t, pubs[1].replyChannel, pubs[0].replyChannel, "publishes should share the per-invocation reply channel")
}

func TestBroadcastAndAwaitPartialTimeoutFoldsUnreporters(t *testing.T) {
	inbox := &fakeInbox{}
	bus := newFakeReplyBus()
	machineA := uuid.New()
	machineB := uuid.New()
	orgID := uuid.New()
	inbox.publishCB = func(call capturedInboxCall) {
		if call.machineID == machineA {
			bus.deliver(call.replyChannel, mustMarshalSkillReply(t, skillReportReply{
				RequestID: call.msg.SkillOffer.RequestID,
				SkillID:   call.msg.SkillOffer.SkillID,
				State:     daemonprotocol.SkillStateReady,
			}))
		}
	}
	outcomes, err := newTestBroadcaster(t, inbox, bus).BroadcastAndAwait(context.Background(), "skl_test", "skr_test",
		testArchiveDigest, []BroadcastTarget{{OrgID: orgID, MachineID: machineA}, {OrgID: orgID, MachineID: machineB}},
		120*time.Millisecond)
	require.NoError(t, err, "broadcast")
	var sawReady, sawTimedOut bool
	for _, o := range outcomes {
		switch o.Target.MachineID {
		case machineA:
			require.Equal(t, BroadcastStateReady, o.State, "machineA outcome = %+v, want ready", o)
			sawReady = true
		case machineB:
			require.Equal(t, BroadcastStateTimedOut, o.State, "machineB outcome = %+v, want timed_out", o)
			sawTimedOut = true
		}
	}
	require.True(t, sawReady, "expected both ready and timed_out outcomes, got %+v", outcomes)
	require.True(t, sawTimedOut, "expected both ready and timed_out outcomes, got %+v", outcomes)
}

func TestBroadcastAndAwaitTranslatesDaemonOffline(t *testing.T) {
	inbox := &fakeInbox{err: notifications.ErrDaemonOffline}
	bus := newFakeReplyBus()
	wakeErr := errors.New("provider wake failed")
	broadcaster, err := NewBroadcaster(
		inbox,
		bus,
		machineWakerFunc(func(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
			return false, wakeErr
		}),
		testDownloadSigningKey,
	)
	require.NoError(t, err, "new broadcaster")
	outcomes, err := broadcaster.BroadcastAndAwait(context.Background(), "skl_test", "skr_test", testArchiveDigest,
		[]BroadcastTarget{{OrgID: uuid.New(), MachineID: uuid.New()}}, 200*time.Millisecond)
	require.NoError(t, err, "broadcast")
	require.Len(t, outcomes, 1, "expected single offline outcome")
	require.Equal(t, BroadcastStateOffline, outcomes[0].State, "expected single offline outcome")
	require.Contains(t, outcomes[0].Error, wakeErr.Error(), "offline outcome error")
}

func TestBroadcastAndAwaitTransportErrorBecomesPerMachineFailure(t *testing.T) {
	inbox := &fakeInbox{err: errors.New("redis down")}
	bus := newFakeReplyBus()
	outcomes, err := newTestBroadcaster(t, inbox, bus).BroadcastAndAwait(context.Background(), "skl_test", "skr_test",
		testArchiveDigest, []BroadcastTarget{{OrgID: uuid.New(), MachineID: uuid.New()}}, 200*time.Millisecond)
	require.NoError(t, err, "broadcast")
	require.Len(t, outcomes, 1, "expected single transport outcome")
	require.Equal(t, BroadcastStateTransport, outcomes[0].State, "expected single transport outcome")
	require.Contains(t, outcomes[0].Error, "redis down", "expected error to include transport detail")
}

func TestNewBroadcasterRejectsMissingConfig(t *testing.T) {
	bus := newFakeReplyBus()
	waker := machineWakerFunc(func(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
		return true, nil
	})
	_, err := NewBroadcaster(nil, bus, waker, testDownloadSigningKey)
	require.Error(t, err, "nil inbox should error")
	_, err = NewBroadcaster(&fakeInbox{}, nil, waker, testDownloadSigningKey)
	require.Error(t, err, "nil reply bus should error")
	_, err = NewBroadcaster(&fakeInbox{}, bus, nil, testDownloadSigningKey)
	require.Error(t, err, "nil machine waker should error")
	_, err = NewBroadcaster(&fakeInbox{}, bus, waker, nil)
	require.Error(t, err, "nil signing key should error")
}

func mustMarshalSkillReply(t *testing.T, r skillReportReply) []byte {
	t.Helper()
	out, err := json.Marshal(r)
	require.NoError(t, err, "marshal skill reply")
	return out
}
