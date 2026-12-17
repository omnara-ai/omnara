package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type stubPresenceStore struct {
	mu      sync.Mutex
	records map[uuid.UUID]DaemonPresence
}

func (s *stubPresenceStore) PutIfRuntime(context.Context, uuid.UUID, DaemonPresence, time.Duration) error {
	return errors.New("not implemented")
}
func (s *stubPresenceStore) PutIfMissing(context.Context, uuid.UUID, DaemonPresence, time.Duration) error {
	return errors.New("not implemented")
}
func (s *stubPresenceStore) Refresh(context.Context, uuid.UUID, PresenceOwner, time.Duration) error {
	return errors.New("not implemented")
}
func (s *stubPresenceStore) Get(_ context.Context, machineID uuid.UUID) (DaemonPresence, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.records[machineID]
	return p, ok, nil
}
func (s *stubPresenceStore) PutRuntime(context.Context, uuid.UUID, DaemonPresence, time.Duration) error {
	return errors.New("not implemented")
}
func (s *stubPresenceStore) PutRuntimeIfMissing(context.Context, uuid.UUID, DaemonPresence, time.Duration) error {
	return errors.New("not implemented")
}
func (s *stubPresenceStore) RefreshRuntime(context.Context, uuid.UUID, PresenceOwner, time.Duration) error {
	return errors.New("not implemented")
}
func (s *stubPresenceStore) GetRuntime(context.Context, uuid.UUID) (DaemonPresence, bool, error) {
	return DaemonPresence{}, false, nil
}
func (s *stubPresenceStore) DeleteIfOwned(context.Context, uuid.UUID, PresenceOwner) error {
	return nil
}
func (s *stubPresenceStore) DeleteRuntimeIfOwned(context.Context, uuid.UUID, PresenceOwner) error {
	return nil
}

type stubInboxBus struct {
	mu         sync.Mutex
	published  []DaemonInboxMessage
	replicaID  uuid.UUID
	publishErr error
}

func (b *stubInboxBus) PublishDaemonReplicaInbox(_ context.Context, replicaID uuid.UUID, msg DaemonInboxMessage) error {
	if b.publishErr != nil {
		return b.publishErr
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.replicaID = replicaID
	b.published = append(b.published, msg)
	return nil
}

func TestDaemonInboxPublishRoutesToOwningReplica(t *testing.T) {
	machineID := uuid.New()
	replicaID := uuid.New()
	presence := &stubPresenceStore{records: map[uuid.UUID]DaemonPresence{
		machineID: {PresenceOwner: PresenceOwner{
			RuntimeID:    uuid.New(),
			ReplicaID:    replicaID,
			ConnectionID: uuid.New(),
		}},
	}}
	bus := &stubInboxBus{}
	inbox := NewDaemonInbox(bus, presence)
	require.NotNil(t, inbox, "NewDaemonInbox returned nil")
	payload := json.RawMessage(`{"hello":"world"}`)
	require.NoError(t, inbox.Publish(context.Background(), machineID, "skill_offer", payload,
		PublishOptions{ReplyChannel: "omnara:skillreply:abc"}), "publish")
	require.Equal(t, replicaID, bus.replicaID, "publish replica")
	require.Equal(t, 1, len(bus.published), "publish count")
	envelope := bus.published[0]
	require.Equal(t, machineID, envelope.MachineID, "envelope machine ID")
	if envelope.Kind != "skill_offer" {
		t.Fatalf("envelope kind = %q, want skill_offer", envelope.Kind)
	}
	require.Equal(t, string(payload), string(envelope.Payload), "envelope payload = %s, want %s", envelope.Payload,
		payload)
	require.Equal(t, "omnara:skillreply:abc", envelope.ReplyChannel, "envelope reply_channel")
}

func TestDaemonInboxPublishReturnsErrDaemonOfflineOnMissingPresence(t *testing.T) {
	bus := &stubInboxBus{}
	presence := &stubPresenceStore{records: map[uuid.UUID]DaemonPresence{}}
	inbox := NewDaemonInbox(bus, presence)
	err := inbox.Publish(context.Background(), uuid.New(), "skill_offer", json.RawMessage(`{}`), PublishOptions{})
	require.ErrorIs(t, err, ErrDaemonOffline, "error = %v, want ErrDaemonOffline", err)
	require.Equal(t, 0, len(bus.published), "expected no publish on offline daemon")
}

func TestDaemonInboxPublishRejectsZeroMachineIDAndEmptyKind(t *testing.T) {
	inbox := NewDaemonInbox(&stubInboxBus{}, &stubPresenceStore{records: map[uuid.UUID]DaemonPresence{}})
	require.Error(t, inbox.Publish(context.Background(), uuid.Nil, "skill_offer", json.RawMessage(`{}`), PublishOptions{}),
		"zero machineID should error")
	require.Error(t, inbox.Publish(context.Background(), uuid.New(), "", json.RawMessage(`{}`), PublishOptions{}),
		"empty kind should error")
}
