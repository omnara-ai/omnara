package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/observability/metrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakePresenceStore struct {
	records        map[uuid.UUID]DaemonPresence
	runtimeRecords map[uuid.UUID]DaemonPresence
	err            error
}

func (s fakePresenceStore) PutIfRuntime(context.Context, uuid.UUID, DaemonPresence, time.Duration) error {
	return nil
}

func (s fakePresenceStore) PutIfMissing(context.Context, uuid.UUID, DaemonPresence, time.Duration) error {
	return nil
}

func (s fakePresenceStore) Refresh(context.Context, uuid.UUID, PresenceOwner, time.Duration) error {
	return nil
}

func (s fakePresenceStore) Get(_ context.Context, machineID uuid.UUID) (DaemonPresence, bool, error) {
	if s.err != nil {
		return DaemonPresence{}, false, s.err
	}
	presence, ok := s.records[machineID]
	return presence, ok, nil
}

func (s fakePresenceStore) PutRuntime(context.Context, uuid.UUID, DaemonPresence, time.Duration) error {
	return nil
}

func (s fakePresenceStore) PutRuntimeIfMissing(context.Context, uuid.UUID, DaemonPresence, time.Duration) error {
	return nil
}

func (s fakePresenceStore) RefreshRuntime(context.Context, uuid.UUID, PresenceOwner, time.Duration) error {
	return nil
}

func (s fakePresenceStore) GetRuntime(_ context.Context, runtimeID uuid.UUID) (DaemonPresence, bool, error) {
	if s.err != nil {
		return DaemonPresence{}, false, s.err
	}
	presence, ok := s.runtimeRecords[runtimeID]
	return presence, ok, nil
}

func (s fakePresenceStore) DeleteIfOwned(context.Context, uuid.UUID, PresenceOwner) error {
	return nil
}

func (s fakePresenceStore) DeleteRuntimeIfOwned(context.Context, uuid.UUID, PresenceOwner) error {
	return nil
}

type fakeBus struct {
	mu               sync.Mutex
	daemonPublished  []WakeupMessage
	agentPublished   []uuid.UUID
	workerPublished  []WorkerControlCommitted
	toolCallUpdates  []ToolCallUpdatedCommitted
	eventWebhooks    int
	daemonPublishErr error
	agentPublishErr  error
	workerPublishErr error
	toolCallError    error
	eventWebhookErr  error
}

type closeAwareAgentWakeupPublisher struct {
	entered           chan struct{}
	firstCanceled     chan struct{}
	mu                sync.Mutex
	calls             int
	shutdownDeadlines []time.Time
}

type blockingWorkerControlPublisher struct {
	entered  chan struct{}
	canceled chan struct{}
}

type deadlineRecordingAgentWakeupPublisher struct {
	deadlines []time.Time
}

func (p *deadlineRecordingAgentWakeupPublisher) PublishAgentEventWakeup(
	ctx context.Context,
	_ uuid.UUID,
) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		return errors.New("publish context has no deadline")
	}
	p.deadlines = append(p.deadlines, deadline)
	return nil
}

func newBlockingWorkerControlPublisher() *blockingWorkerControlPublisher {
	return &blockingWorkerControlPublisher{entered: make(chan struct{}), canceled: make(chan struct{})}
}

func (p *blockingWorkerControlPublisher) PublishWorkerControl(
	ctx context.Context,
	_ uuid.UUID,
	_ WorkerControl,
) error {
	close(p.entered)
	<-ctx.Done()
	close(p.canceled)
	return ctx.Err()
}

func newCloseAwareAgentWakeupPublisher() *closeAwareAgentWakeupPublisher {
	return &closeAwareAgentWakeupPublisher{entered: make(chan struct{}), firstCanceled: make(chan struct{})}
}

func (p *closeAwareAgentWakeupPublisher) PublishAgentEventWakeup(ctx context.Context, _ uuid.UUID) error {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()
	if call == 1 {
		close(p.entered)
		<-ctx.Done()
		close(p.firstCanceled)
		return ctx.Err()
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return errors.New("publish context has no deadline")
	}
	p.mu.Lock()
	p.shutdownDeadlines = append(p.shutdownDeadlines, deadline)
	p.mu.Unlock()
	return nil
}

func (p *closeAwareAgentWakeupPublisher) deadlines() []time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]time.Time(nil), p.shutdownDeadlines...)
}

func (b *fakeBus) PublishDaemonReplicaWakeup(_ context.Context, _ uuid.UUID, msg WakeupMessage) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.daemonPublishErr != nil {
		return b.daemonPublishErr
	}
	b.daemonPublished = append(b.daemonPublished, msg)
	return nil
}

func (b *fakeBus) SubscribeDaemonReplicaWakeups(
	context.Context,
	uuid.UUID,
	func(context.Context, WakeupMessage),
) (Subscription, error) {
	return nil, errors.New("not implemented")
}

func (b *fakeBus) PublishAgentEventWakeup(_ context.Context, agentID uuid.UUID) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.agentPublishErr != nil {
		return b.agentPublishErr
	}
	b.agentPublished = append(b.agentPublished, agentID)
	return nil
}

func (b *fakeBus) PublishAgentToolCallUpdate(_ context.Context, update ToolCallUpdatedCommitted) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.toolCallError != nil {
		return b.toolCallError
	}
	b.toolCallUpdates = append(b.toolCallUpdates, update)
	return nil
}

func (b *fakeBus) PublishEventWebhookWakeup(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.eventWebhookErr != nil {
		return b.eventWebhookErr
	}
	b.eventWebhooks++
	return nil
}

func (b *fakeBus) eventWebhookCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.eventWebhooks
}

func (b *fakeBus) PublishWorkerControl(_ context.Context, workerID uuid.UUID, msg WorkerControl) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.workerPublishErr != nil {
		return b.workerPublishErr
	}
	b.workerPublished = append(b.workerPublished, WorkerControlCommitted{WorkerProcessID: workerID, Control: msg})
	return nil
}

func (b *fakeBus) SubscribeDaemonReplicaInbox(
	context.Context,
	uuid.UUID,
	func(context.Context, []byte),
) (Subscription, error) {
	return nil, errors.New("not implemented")
}

func (b *fakeBus) daemonCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.daemonPublished)
}

func (b *fakeBus) agentSnapshot() []uuid.UUID {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]uuid.UUID, len(b.agentPublished))
	copy(out, b.agentPublished)
	return out
}

func (b *fakeBus) workerSnapshot() []WorkerControlCommitted {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]WorkerControlCommitted, len(b.workerPublished))
	copy(out, b.workerPublished)
	return out
}

func (b *fakeBus) toolCallSnapshot() []ToolCallUpdatedCommitted {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]ToolCallUpdatedCommitted(nil), b.toolCallUpdates...)
}

func newTestRoutedPublisher(
	t *testing.T,
	ports RoutedPublisherPorts,
	presence DaemonPresenceStore,
	recorder Recorder,
) *RoutedPublisher {
	t.Helper()
	fallback := &fakeBus{}
	if ports.DaemonWakeups == nil {
		ports.DaemonWakeups = fallback
	}
	if ports.AgentEventWakeups == nil {
		ports.AgentEventWakeups = fallback
	}
	if ports.ToolCallUpdates == nil {
		ports.ToolCallUpdates = fallback
	}
	if ports.WorkerControls == nil {
		ports.WorkerControls = fallback
	}
	if ports.EventWebhookWakeups == nil {
		ports.EventWebhookWakeups = fallback
	}
	if presence == nil {
		presence = fakePresenceStore{}
	}
	publisher, err := NewRoutedPublisher(ports, presence, nil, recorder)
	require.NoError(t, err, "create routed publisher")
	t.Cleanup(publisher.Close)
	return publisher
}

func TestNewRoutedPublisherRejectsMissingDependencies(t *testing.T) {
	bus := &fakeBus{}
	validPorts := RoutedPublisherPorts{
		DaemonWakeups:       bus,
		AgentEventWakeups:   bus,
		ToolCallUpdates:     bus,
		WorkerControls:      bus,
		EventWebhookWakeups: bus,
	}
	without := func(remove func(*RoutedPublisherPorts)) RoutedPublisherPorts {
		ports := validPorts
		remove(&ports)
		return ports
	}
	for _, tc := range []struct {
		name     string
		ports    RoutedPublisherPorts
		presence DaemonPresenceStore
	}{
		{
			name:     "daemon wakeups",
			ports:    without(func(p *RoutedPublisherPorts) { p.DaemonWakeups = nil }),
			presence: fakePresenceStore{},
		},
		{
			name:     "agent event wakeups",
			ports:    without(func(p *RoutedPublisherPorts) { p.AgentEventWakeups = nil }),
			presence: fakePresenceStore{},
		},
		{
			name:     "worker controls",
			ports:    without(func(p *RoutedPublisherPorts) { p.WorkerControls = nil }),
			presence: fakePresenceStore{},
		},
		{
			name:     "tool call updates",
			ports:    without(func(p *RoutedPublisherPorts) { p.ToolCallUpdates = nil }),
			presence: fakePresenceStore{},
		},
		{
			name:     "event webhook wakeups",
			ports:    without(func(p *RoutedPublisherPorts) { p.EventWebhookWakeups = nil }),
			presence: fakePresenceStore{},
		},
		{name: "presence", ports: validPorts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			publisher, err := NewRoutedPublisher(tc.ports, tc.presence, nil, nil)
			if err == nil {
				publisher.Close()
				t.Fatal("NewRoutedPublisher accepted missing dependency")
			}
		})
	}
}

func TestNotificationChannelsUseCanonicalUUIDs(t *testing.T) {
	id := uuid.MustParse("00112233-4455-6677-8899-aabbccddeeff")
	for _, tc := range []struct {
		name string
		got  string
		want string
	}{
		{
			name: "daemon replica",
			got:  daemonReplicaWakeupChannel(id),
			want: "omnara:wakeup:api:00112233-4455-6677-8899-aabbccddeeff",
		},
		{
			name: "agent event",
			got:  agentEventWakeupChannel(id),
			want: "omnara:agent_event_wakeups:00112233-4455-6677-8899-aabbccddeeff",
		},
		{
			name: "agent stream delta",
			got:  agentStreamDeltaChannel(id),
			want: "omnara:agent_stream_deltas:00112233-4455-6677-8899-aabbccddeeff",
		},
		{
			name: "agent tool call update",
			got:  agentToolCallUpdateChannel(id),
			want: "omnara:agent_tool_call_updates:00112233-4455-6677-8899-aabbccddeeff",
		},
		{
			name: "event webhook",
			got:  eventWebhookWakeupChannel(),
			want: "omnara:event_webhook_wakeups",
		},
		{
			name: "worker control",
			got:  workerControlChannel(id),
			want: "omnara:worker_control:00112233-4455-6677-8899-aabbccddeeff",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.got, "channel")
		})
	}
}

func TestWakeupMessageValidate(t *testing.T) {
	machineID := uuid.New()
	runtimeID := uuid.New()
	processID := uuid.New()
	for _, tc := range []struct {
		name    string
		message WakeupMessage
		wantErr bool
	}{
		{name: "daemon work", message: WakeupMessage{Type: WakeupTypeDaemonWork, MachineID: machineID}},
		{
			name: "runtime ended",
			message: WakeupMessage{
				Type:            WakeupTypeDaemonRuntimeEnded,
				MachineID:       machineID,
				RuntimeID:       &runtimeID,
				RuntimeEndCause: DaemonRuntimeEndReconnect,
			},
		},
		{
			name: "process terminate",
			message: WakeupMessage{
				Type:       WakeupTypeDaemonProcessTerminate,
				MachineID:  machineID,
				ProcessIDs: []uuid.UUID{processID},
			},
		},
		{name: "missing machine", message: WakeupMessage{Type: WakeupTypeDaemonWork}, wantErr: true},
		{name: "missing type", message: WakeupMessage{MachineID: machineID}, wantErr: true},
		{
			name:    "missing runtime",
			message: WakeupMessage{Type: WakeupTypeDaemonRuntimeEnded, MachineID: machineID},
			wantErr: true,
		},
		{
			name:    "missing processes",
			message: WakeupMessage{Type: WakeupTypeDaemonProcessTerminate, MachineID: machineID},
			wantErr: true,
		},
		{
			name:    "work with runtime",
			message: WakeupMessage{Type: WakeupTypeDaemonWork, MachineID: machineID, RuntimeID: &runtimeID},
			wantErr: true,
		},
		{
			name: "runtime with processes",
			message: WakeupMessage{
				Type:            WakeupTypeDaemonRuntimeEnded,
				MachineID:       machineID,
				RuntimeID:       &runtimeID,
				RuntimeEndCause: DaemonRuntimeEndReconnect,
				ProcessIDs:      []uuid.UUID{processID},
			},
			wantErr: true,
		},
		{
			name: "processes with runtime",
			message: WakeupMessage{
				Type:       WakeupTypeDaemonProcessTerminate,
				MachineID:  machineID,
				RuntimeID:  &runtimeID,
				ProcessIDs: []uuid.UUID{processID},
			},
			wantErr: true,
		},
		{
			name: "nil process id",
			message: WakeupMessage{
				Type:       WakeupTypeDaemonProcessTerminate,
				MachineID:  machineID,
				ProcessIDs: []uuid.UUID{uuid.Nil},
			},
			wantErr: true,
		},
		{name: "unknown type", message: WakeupMessage{Type: "unknown", MachineID: machineID}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.message.Validate()
			require.Equal(t, tc.wantErr, err != nil, "Validate() error = %v", err)
		})
	}
}

type recordingRecorder struct {
	mu      sync.Mutex
	entries []recordingEntry
}

type recordingEntry struct {
	Intent string
	Result string
	Reason string
}

func (r *recordingRecorder) RecordPublisherQueue(int, func() int) {}

func (r *recordingRecorder) RecordNotification(intent, result, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, recordingEntry{Intent: intent, Result: result, Reason: reason})
}

func (r *recordingRecorder) snapshot() []recordingEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordingEntry, len(r.entries))
	copy(out, r.entries)
	return out
}

func TestRoutedPublisherCoalescesDaemonWorkIntents(t *testing.T) {
	machineA := uuid.New()
	machineB := uuid.New()
	bus := &fakeBus{}
	publisher := &RoutedPublisher{
		daemonWakeupPublisher:     bus,
		agentEventWakeupPublisher: bus,
		presence: fakePresenceStore{records: map[uuid.UUID]DaemonPresence{
			machineA: {
				PresenceOwner: PresenceOwner{ReplicaID: uuid.New(), RuntimeID: uuid.New(), ConnectionID: uuid.New()},
			},
			machineB: {
				PresenceOwner: PresenceOwner{ReplicaID: uuid.New(), RuntimeID: uuid.New(), ConnectionID: uuid.New()},
			},
		}},
		queue: make(chan PostCommitIntent, 4),
	}
	publisher.queue <- DaemonWorkCommitted{MachineID: machineA}
	publisher.queue <- DaemonWorkCommitted{MachineID: machineB}
	publisher.queue <- DaemonWorkCommitted{MachineID: machineA}

	publisher.publishCoalesced(context.Background(), DaemonWorkCommitted{MachineID: machineA})

	require.Equal(t, 2, bus.daemonCount(), "published daemon work wakeups")
}

func TestRoutedPublisherCoalescesAgentEventIntents(t *testing.T) {
	agentA := uuid.New()
	agentB := uuid.New()
	bus := &fakeBus{}
	publisher := &RoutedPublisher{
		daemonWakeupPublisher:     bus,
		agentEventWakeupPublisher: bus,
		queue:                     make(chan PostCommitIntent, 8),
	}
	publisher.queue <- AgentEventCommitted{AgentID: agentA}
	publisher.queue <- AgentEventCommitted{AgentID: agentB}
	publisher.queue <- AgentEventCommitted{AgentID: agentA}
	publisher.queue <- AgentEventCommitted{AgentID: agentA}

	publisher.publishCoalesced(context.Background(), AgentEventCommitted{AgentID: agentA})

	got := bus.agentSnapshot()
	require.Equal(t, 2, len(got), "published agent-event wakeups")
	seen := map[uuid.UUID]struct{}{}
	for _, id := range got {
		seen[id] = struct{}{}
	}
	_, ok := seen[agentA]
	require.True(t, ok, "missing publish for agentA")
	_, ok = seen[agentB]
	require.True(t, ok, "missing publish for agentB")
}

func TestRoutedPublisherCoalescesEventWebhookWakeups(t *testing.T) {
	agentID := uuid.New()
	bus := &fakeBus{}
	recorder := &recordingRecorder{}
	publisher := &RoutedPublisher{
		agentEventWakeupPublisher:   bus,
		eventWebhookWakeupPublisher: bus,
		recorder:                    recorder,
		queue:                       make(chan PostCommitIntent, 8),
	}
	publisher.queue <- EventWebhookDeliveriesCommitted{}
	publisher.queue <- AgentEventCommitted{AgentID: agentID}
	publisher.queue <- EventWebhookDeliveriesCommitted{}

	publisher.publishCoalesced(context.Background(), EventWebhookDeliveriesCommitted{})

	require.Equal(t, 1, bus.eventWebhookCount(), "one wakeup covers every queued webhook commit")
	require.Equal(t, []uuid.UUID{agentID}, bus.agentSnapshot())
	require.Contains(t, recorder.snapshot(),
		recordingEntry{Intent: "event_webhook", Result: "published", Reason: "none"})
}

func TestRoutedPublisherQueuesEventWebhookWakeups(t *testing.T) {
	bus := &fakeBus{}
	recorder := &recordingRecorder{}
	publisher := newTestRoutedPublisher(t, RoutedPublisherPorts{EventWebhookWakeups: bus}, nil, recorder)

	publisher.PublishPostCommit(context.Background(), EventWebhookDeliveriesCommitted{})
	publisher.Close()

	require.Equal(t, 1, bus.eventWebhookCount())
	require.ElementsMatch(t, []recordingEntry{
		{Intent: "event_webhook", Result: "queued", Reason: "none"},
		{Intent: "event_webhook", Result: "published", Reason: "none"},
	}, recorder.snapshot())
}

func TestRoutedPublisherKeepsOneEventWebhookWakeupQueued(t *testing.T) {
	bus := &fakeBus{}
	recorder := &recordingRecorder{}
	publisher := &RoutedPublisher{
		eventWebhookWakeupPublisher: bus,
		recorder:                    recorder,
		queue:                       make(chan PostCommitIntent, 2),
	}
	termination := DaemonProcessTerminationCommitted{MachineID: uuid.New(), ProcessIDs: []uuid.UUID{uuid.New()}}

	for range 3 {
		publisher.PublishPostCommit(t.Context(), EventWebhookDeliveriesCommitted{})
	}
	publisher.PublishPostCommit(t.Context(), termination)

	require.Equal(t, []recordingEntry{
		{Intent: "event_webhook", Result: "queued", Reason: "none"},
		{Intent: "event_webhook", Result: "skipped", Reason: "already_queued"},
		{Intent: "event_webhook", Result: "skipped", Reason: "already_queued"},
		{Intent: "daemon_process_terminate", Result: "queued", Reason: "none"},
	}, recorder.snapshot())
	require.Equal(t, EventWebhookDeliveriesCommitted{}, <-publisher.queue)
	require.Equal(t, termination, <-publisher.queue)
}

type hookedEventWebhookWakeupPublisher func()

func (p hookedEventWebhookWakeupPublisher) PublishEventWebhookWakeup(context.Context) error {
	p()
	return nil
}

func TestRoutedPublisherRequeuesEventWebhookWakeupDuringPublish(t *testing.T) {
	for name, publishNext := range map[string]func(*RoutedPublisher){
		"running": func(p *RoutedPublisher) { p.publishCoalesced(context.Background(), <-p.queue) },
		"closing": func(p *RoutedPublisher) { p.drainOnClose(context.Background(), time.Now().Add(time.Minute)) },
	} {
		t.Run(name, func(t *testing.T) {
			publishes := 0
			publisher := &RoutedPublisher{queue: make(chan PostCommitIntent, 2)}
			publisher.eventWebhookWakeupPublisher = hookedEventWebhookWakeupPublisher(func() {
				publishes++
				if publishes == 1 {
					publisher.PublishPostCommit(context.Background(), EventWebhookDeliveriesCommitted{})
					require.Len(t, publisher.queue, 1, "a commit during a publish needs its own wakeup")
				}
			})
			publisher.PublishPostCommit(t.Context(), EventWebhookDeliveriesCommitted{})

			publishNext(publisher)
			if len(publisher.queue) > 0 {
				publishNext(publisher)
			}
			require.Equal(t, 2, publishes)
		})
	}
}

type hookedRecorder struct {
	recordingRecorder
	onDrop func()
}

func (r *hookedRecorder) RecordNotification(intent, result, reason string) {
	r.recordingRecorder.RecordNotification(intent, result, reason)
	if result == "dropped" {
		r.onDrop()
	}
}

func TestRoutedPublisherQueuesEventWebhookWakeupAfterDrop(t *testing.T) {
	recorder := &hookedRecorder{}
	publisher := &RoutedPublisher{recorder: recorder, queue: make(chan PostCommitIntent, 1)}
	recorder.onDrop = func() {
		<-publisher.queue
		publisher.PublishPostCommit(context.Background(), EventWebhookDeliveriesCommitted{})
	}
	publisher.queue <- AgentEventCommitted{AgentID: uuid.New()}

	publisher.PublishPostCommit(t.Context(), EventWebhookDeliveriesCommitted{})

	require.Len(t, publisher.queue, 1, "a dropped wakeup must not suppress one committed while the drop is recorded")
	require.Equal(t, []recordingEntry{
		{Intent: "event_webhook", Result: "dropped", Reason: "queue_full"},
		{Intent: "event_webhook", Result: "queued", Reason: "none"},
	}, recorder.snapshot())
}

func TestRoutedPublisherRecordsEventWebhookPublishFailure(t *testing.T) {
	bus := &fakeBus{eventWebhookErr: errors.New("redis down")}
	recorder := &recordingRecorder{}
	publisher := &RoutedPublisher{eventWebhookWakeupPublisher: bus, recorder: recorder}

	publisher.publish(context.Background(), EventWebhookDeliveriesCommitted{})

	require.Equal(t, []recordingEntry{{Intent: "event_webhook", Result: "error", Reason: "publish_failed"}},
		recorder.snapshot())
}

func TestRoutedPublisherPublishesWorkerControlDirectly(t *testing.T) {
	workerID := uuid.New()
	agentID := uuid.New()
	runtimeID := uuid.New()
	bus := &fakeBus{}
	publisher := newTestRoutedPublisher(t, RoutedPublisherPorts{WorkerControls: bus}, nil, nil)

	publisher.PublishPostCommit(context.Background(), WorkerControlCommitted{
		WorkerProcessID: workerID,
		Control:         NewWorkerControlCancel(agentID, runtimeID),
	})

	got := bus.workerSnapshot()
	require.Equal(t, 1, len(got), "worker-control publishes")
	if got[0].WorkerProcessID != workerID ||
		got[0].Control.Kind != WorkerControlKindCancel ||
		got[0].Control.Cancel == nil ||
		got[0].Control.Cancel.AgentID != agentID ||
		got[0].Control.Cancel.RuntimeLockID != runtimeID {
		t.Fatalf("worker-control publish = %+v, want worker/runtime cancel", got[0])
	}
	require.Equal(t, 0, len(publisher.queue), "worker-control intent should bypass queue, queue length")
}

func TestRoutedPublisherPreservesToolCallUpdates(t *testing.T) {
	agentID := uuid.New()
	toolCallID := uuid.New()
	bus := &fakeBus{}
	publisher := newTestRoutedPublisher(t, RoutedPublisherPorts{ToolCallUpdates: bus}, nil, nil)

	publisher.PublishPostCommit(context.Background(), ToolCallUpdatedCommitted{
		AgentID:    agentID,
		ToolCallID: toolCallID,
		State:      "awaiting_authorization",
	})
	publisher.PublishPostCommit(context.Background(), ToolCallUpdatedCommitted{
		AgentID:    agentID,
		ToolCallID: toolCallID,
		State:      "ready",
	})
	publisher.Close()

	want := []ToolCallUpdatedCommitted{
		{AgentID: agentID, ToolCallID: toolCallID, State: "awaiting_authorization"},
		{AgentID: agentID, ToolCallID: toolCallID, State: "ready"},
	}
	got := bus.toolCallSnapshot()
	require.True(t, reflect.DeepEqual(got, want), "tool call updates = %+v, want %+v", got, want)
}

func TestAddReadyCustomToolCallUpdateCarriesEncodedInputWithinLimit(t *testing.T) {
	agentID, toolCallID := uuid.New(), uuid.New()
	ones := MaxToolCallUpdateInputBytes/2 - 1
	for _, tc := range []struct {
		name  string
		input json.RawMessage
		want  json.RawMessage
	}{
		{"small", json.RawMessage(`{"email": "ada@example.com"}`), json.RawMessage(`{"email":"ada@example.com"}`)},
		{
			"spaced",
			json.RawMessage("[" + strings.Repeat("1, ", ones-1) + "1]"),
			json.RawMessage("[" + strings.Repeat("1,", ones-1) + "1]"),
		},
		{"escaped", json.RawMessage(`"` + strings.Repeat("<", MaxToolCallUpdateInputBytes/4) + `"`), nil},
	} {
		tx := NewTxNotifications()
		tx.AddReadyCustomToolCallUpdate(agentID, toolCallID, uuid.Nil, "lookup_customer", tc.input, nil)
		want := ToolCallUpdatedCommitted{
			AgentID: agentID, ToolCallID: toolCallID, State: "ready", Name: "lookup_customer", Input: tc.want,
		}
		if got := tx.ToolCallUpdates(); len(got) != 1 || !reflect.DeepEqual(got[0], want) {
			t.Fatalf("%s update = %+v, want %+v", tc.name, got, want)
		}
	}
}

func TestRoutedPublisherCoalescesMixedIntents(t *testing.T) {
	machineID := uuid.New()
	agentID := uuid.New()
	runtimeID := uuid.New()
	bus := &fakeBus{}
	publisher := &RoutedPublisher{
		daemonWakeupPublisher:     bus,
		agentEventWakeupPublisher: bus,
		presence: fakePresenceStore{
			records: map[uuid.UUID]DaemonPresence{
				machineID: {
					PresenceOwner: PresenceOwner{ReplicaID: uuid.New(), RuntimeID: uuid.New(), ConnectionID: uuid.New()},
				},
			},
			runtimeRecords: map[uuid.UUID]DaemonPresence{
				runtimeID: {
					PresenceOwner: PresenceOwner{ReplicaID: uuid.New(), RuntimeID: runtimeID, ConnectionID: uuid.New()},
				},
			},
		},
		queue: make(chan PostCommitIntent, 8),
	}
	publisher.queue <- AgentEventCommitted{AgentID: agentID}
	publisher.queue <- DaemonRuntimeEndedCommitted{
		MachineID: machineID,
		RuntimeID: runtimeID,
		Cause:     DaemonRuntimeEndReconnect,
	}
	publisher.queue <- DaemonWorkCommitted{MachineID: machineID}

	publisher.publishCoalesced(context.Background(), DaemonWorkCommitted{MachineID: machineID})

	require.Equal(t, 2, bus.daemonCount(), "daemon publishes")
	if got := bus.agentSnapshot(); len(got) != 1 || got[0] != agentID {
		t.Fatalf("agent publishes = %v, want [%s]", got, agentID)
	}
}

func TestRoutedPublisherEncodesRuntimeEndedIntent(t *testing.T) {
	machineID := uuid.New()
	runtimeID := uuid.New()
	wantReplicaID := uuid.New()
	publisher := &RoutedPublisher{presence: fakePresenceStore{runtimeRecords: map[uuid.UUID]DaemonPresence{
		runtimeID: {PresenceOwner: PresenceOwner{ReplicaID: wantReplicaID, RuntimeID: runtimeID, ConnectionID: uuid.New()}},
	}}}

	replicaID, msg, ok, err := publisher.encodeDaemonIntent(context.Background(),
		DaemonRuntimeEndedCommitted{MachineID: machineID, RuntimeID: runtimeID, Cause: DaemonRuntimeEndReconnect})
	require.NoError(t, err, "encode intent")
	require.True(t, ok, "runtime-ended intent was not routed")
	require.Equal(t, wantReplicaID, replicaID, "replica id")
	if msg.Type != WakeupTypeDaemonRuntimeEnded || msg.MachineID != machineID || msg.RuntimeID == nil ||
		*msg.RuntimeID != runtimeID ||
		msg.RuntimeEndCause != DaemonRuntimeEndReconnect {
		t.Fatalf("wakeup = %+v, want runtime-ended machine/runtime wakeup", msg)
	}
}

func TestRoutedPublisherEncodesProcessTerminationIntent(t *testing.T) {
	machineID := uuid.New()
	processID := uuid.New()
	wantReplicaID := uuid.New()
	publisher := &RoutedPublisher{presence: fakePresenceStore{records: map[uuid.UUID]DaemonPresence{
		machineID: {PresenceOwner: PresenceOwner{ReplicaID: wantReplicaID, RuntimeID: uuid.New(), ConnectionID: uuid.New()}},
	}}}

	replicaID, msg, ok, err := publisher.encodeDaemonIntent(context.Background(),
		DaemonProcessTerminationCommitted{MachineID: machineID, ProcessIDs: []uuid.UUID{processID}})
	require.NoError(t, err, "encode intent")
	require.True(t, ok, "process termination intent was not routed")
	require.Equal(t, wantReplicaID, replicaID, "replica id")
	if msg.Type != WakeupTypeDaemonProcessTerminate || msg.MachineID != machineID ||
		len(msg.ProcessIDs) != 1 || msg.ProcessIDs[0] != processID {
		t.Fatalf("wakeup = %+v, want process termination wakeup", msg)
	}
}

func TestRoutedPublisherSkipsAbsentPresence(t *testing.T) {
	publisher := &RoutedPublisher{presence: fakePresenceStore{records: map[uuid.UUID]DaemonPresence{}}}

	replicaID, msg, ok, err := publisher.encodeDaemonIntent(context.Background(),
		DaemonWorkCommitted{MachineID: uuid.New()})
	require.NoError(t, err, "encode absent presence")
	if ok || replicaID != uuid.Nil || msg.Type != "" {
		t.Fatalf("encode absent presence replica_id=%q ok=%v msg=%+v, want skipped", replicaID, ok, msg)
	}
}

func TestRoutedPublisherReturnsPresenceError(t *testing.T) {
	presenceErr := errors.New("presence unavailable")
	publisher := &RoutedPublisher{presence: fakePresenceStore{err: presenceErr}}

	_, _, _, err := publisher.encodeDaemonIntent(context.Background(), DaemonWorkCommitted{MachineID: uuid.New()})
	require.ErrorIs(t, err, presenceErr, "encode error = %v, want presence error", err)
}

func TestRoutedPublisherSkipsInvalidPresence(t *testing.T) {
	machineID := uuid.New()
	bus := &fakeBus{}
	recorder := &recordingRecorder{}
	publisher := &RoutedPublisher{
		daemonWakeupPublisher: bus,
		presence:              fakePresenceStore{records: map[uuid.UUID]DaemonPresence{machineID: {}}},
		recorder:              recorder,
	}

	publisher.publishDaemon(context.Background(), DaemonWorkCommitted{MachineID: machineID})

	require.Equal(t, 0, bus.daemonCount(), "daemon publishes for invalid presence")
	entries := recorder.snapshot()
	require.Equal(t, 1, len(entries), "recorder entries")
	want := recordingEntry{Intent: "daemon_work", Result: "skipped", Reason: "invalid_presence"}
	if entries[0] != want {
		t.Fatalf("recorder entry = %+v, want %+v", entries[0], want)
	}
}

func TestRoutedPublisherSkipsInvalidDaemonIntent(t *testing.T) {
	machineID := uuid.New()
	bus := &fakeBus{}
	recorder := &recordingRecorder{}
	publisher := &RoutedPublisher{
		daemonWakeupPublisher: bus,
		presence: fakePresenceStore{records: map[uuid.UUID]DaemonPresence{
			machineID: {
				PresenceOwner: PresenceOwner{
					RuntimeID:    uuid.New(),
					ReplicaID:    uuid.New(),
					ConnectionID: uuid.New(),
				},
			},
		}},
		recorder: recorder,
	}

	publisher.publishDaemon(context.Background(), DaemonProcessTerminationCommitted{MachineID: machineID})

	require.Equal(t, 0, bus.daemonCount(), "daemon publishes for invalid intent")
	entries := recorder.snapshot()
	want := []recordingEntry{{Intent: "daemon_process_terminate", Result: "skipped", Reason: "invalid_intent"}}
	require.True(t, slices.Equal(entries, want), "recorder entries = %+v, want %+v", entries, want)
}

func TestRoutedPublisherClassifiesMissingDaemonIDAsInvalidIntent(t *testing.T) {
	bus := &fakeBus{}
	recorder := &recordingRecorder{}
	publisher := &RoutedPublisher{
		daemonWakeupPublisher: bus,
		presence:              fakePresenceStore{},
		recorder:              recorder,
	}

	publisher.publishDaemon(context.Background(), DaemonWorkCommitted{})

	require.Equal(t, 0, bus.daemonCount(), "daemon publishes for invalid intent")
	want := []recordingEntry{{Intent: "daemon_work", Result: "skipped", Reason: "invalid_intent"}}
	entries := recorder.snapshot()
	require.True(t, slices.Equal(entries, want), "recorder entries = %+v, want %+v", entries, want)
}

func TestRoutedPublisherClassifiesMissingAgentIDAsInvalidIntent(t *testing.T) {
	bus := &fakeBus{}
	recorder := &recordingRecorder{}
	publisher := &RoutedPublisher{agentEventWakeupPublisher: bus, recorder: recorder}

	publisher.publishAgentEvent(context.Background(), AgentEventCommitted{})

	require.Len(t, bus.agentSnapshot(), 0, "agent publishes for invalid intent")
	want := []recordingEntry{{Intent: "agent_event", Result: "skipped", Reason: "invalid_intent"}}
	entries := recorder.snapshot()
	require.True(t, slices.Equal(entries, want), "recorder entries = %+v, want %+v", entries, want)
}

func TestRoutedPublisherCloseDrainsQueuedIntents(t *testing.T) {
	machineID := uuid.New()
	agentID := uuid.New()
	bus := &fakeBus{}
	publisher := newTestRoutedPublisher(t, RoutedPublisherPorts{
		DaemonWakeups:     bus,
		AgentEventWakeups: bus,
	}, fakePresenceStore{records: map[uuid.UUID]DaemonPresence{
		machineID: {
			PresenceOwner: PresenceOwner{ReplicaID: uuid.New(), RuntimeID: uuid.New(), ConnectionID: uuid.New()},
		},
	}}, nil)
	publisher.PublishPostCommit(context.Background(), DaemonWorkCommitted{MachineID: machineID})
	publisher.PublishPostCommit(context.Background(), AgentEventCommitted{AgentID: agentID})

	publisher.Close()

	require.Equal(t, 1, bus.daemonCount(), "daemon publishes after close")
	if got := bus.agentSnapshot(); len(got) != 1 || got[0] != agentID {
		t.Fatalf("agent publishes after close = %v, want [%s]", got, agentID)
	}
}

func TestRoutedPublisherCloseCancelsInFlightPublishAndSharesDrainDeadline(t *testing.T) {
	publishPort := newCloseAwareAgentWakeupPublisher()
	publisher := newTestRoutedPublisher(t, RoutedPublisherPorts{AgentEventWakeups: publishPort}, nil, nil)
	publisher.PublishPostCommit(context.Background(), AgentEventCommitted{AgentID: uuid.New()})
	select {
	case <-publishPort.entered:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first publish to start")
	}
	publisher.PublishPostCommit(context.Background(), AgentEventCommitted{AgentID: uuid.New()})
	publisher.PublishPostCommit(context.Background(), AgentEventCommitted{AgentID: uuid.New()})

	closed := make(chan struct{})
	go func() {
		publisher.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Close did not cancel the in-flight publish promptly")
	}
	select {
	case <-publishPort.firstCanceled:
	default:
		t.Fatal("in-flight publish context was not canceled")
	}

	deadlines := publishPort.deadlines()
	require.Equal(t, 2, len(deadlines), "close drain publishes")
	require.True(t, deadlines[0].Equal(deadlines[1]), "close drain deadlines = %v, want one shared shutdown budget",
		deadlines)
}

func TestRoutedPublisherCloseWaitsOnlyForWorkerControlPublishTimeout(t *testing.T) {
	publishPort := newBlockingWorkerControlPublisher()
	publisher := newTestRoutedPublisher(t, RoutedPublisherPorts{WorkerControls: publishPort}, nil, nil)
	callerCtx, cancelCaller := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelCaller()
	publishDone := make(chan struct{})
	go func() {
		publisher.PublishPostCommit(callerCtx, WorkerControlCommitted{
			WorkerProcessID: uuid.New(),
			Control:         NewWorkerControlCancel(uuid.New(), uuid.New()),
		})
		close(publishDone)
	}()
	select {
	case <-publishPort.entered:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for worker-control publish to start")
	}

	closed := make(chan struct{})
	go func() {
		publisher.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close remained blocked by a worker-control publish past its timeout")
	}
	select {
	case <-publishPort.canceled:
	default:
		t.Fatal("worker-control publish context was not canceled")
	}
	select {
	case <-publishDone:
	case <-time.After(time.Second):
		t.Fatal("worker-control publish did not return after its context was canceled")
	}
}

func TestRoutedPublisherCoalescedShutdownHonorsHardDeadline(t *testing.T) {
	publishPort := &deadlineRecordingAgentWakeupPublisher{}
	publisher := &RoutedPublisher{agentEventWakeupPublisher: publishPort}
	runCtx, cancelRun := context.WithCancel(context.Background())
	cancelRun()

	shutdownBy := time.Now().Add(time.Second)
	publisher.shutdownBy = shutdownBy
	publisher.flushCoalesced(runCtx, nil, map[uuid.UUID]struct{}{uuid.New(): {}, uuid.New(): {}}, false, nil)
	require.Equal(t, 2, len(publishPort.deadlines), "coalesced shutdown publishes")
	for i, deadline := range publishPort.deadlines {
		require.True(t, deadline.Equal(shutdownBy), "coalesced shutdown deadline %d = %v, want %v", i, deadline, shutdownBy)
	}

	publisher.shutdownBy = time.Now().Add(-time.Second)
	publisher.flushCoalesced(runCtx, nil, map[uuid.UUID]struct{}{uuid.New(): {}}, false, nil)
	require.Equal(t, 2, len(publishPort.deadlines), "publish attempted after shutdown deadline, total publishes")
}

func TestRoutedPublisherDropsPostCommitIntentAfterClose(t *testing.T) {
	bus := &fakeBus{}
	recorder := &recordingRecorder{}
	publisher := newTestRoutedPublisher(t, RoutedPublisherPorts{
		AgentEventWakeups:   bus,
		WorkerControls:      bus,
		EventWebhookWakeups: bus,
	}, nil, recorder)

	publisher.Close()
	publisher.PublishPostCommit(context.Background(), AgentEventCommitted{AgentID: uuid.New()})
	publisher.PublishPostCommit(context.Background(), WorkerControlCommitted{
		WorkerProcessID: uuid.New(),
		Control:         NewWorkerControlCancel(uuid.New(), uuid.New()),
	})

	require.Equal(t, 0, len(publisher.queue), "queue length after publish on closed publisher")
	require.Len(t, bus.agentSnapshot(), 0, "agent publishes after closed publish")
	require.Len(t, bus.workerSnapshot(), 0, "worker-control publishes after closed publish")
	entries := recorder.snapshot()
	require.Equal(t, 2, len(entries), "recorder entries")
	want := []recordingEntry{
		{Intent: "agent_event", Result: "dropped", Reason: "closed"},
		{Intent: "worker_control", Result: "dropped", Reason: "closed"},
	}
	for i := range want {
		if entries[i] != want[i] {
			t.Fatalf("recorder entry %d = %+v, want %+v", i, entries[i], want[i])
		}
	}
}

func TestRoutedPublisherRecordsAgentPublishFailure(t *testing.T) {
	bus := &fakeBus{agentPublishErr: errors.New("redis down")}
	recorder := &recordingRecorder{}
	publisher := &RoutedPublisher{agentEventWakeupPublisher: bus, recorder: recorder}

	publisher.publishAgentEvent(context.Background(), AgentEventCommitted{AgentID: uuid.New()})

	entries := recorder.snapshot()
	require.Equal(t, 1, len(entries), "recorder entries")
	want := recordingEntry{Intent: "agent_event", Result: "error", Reason: "publish_failed"}
	if entries[0] != want {
		t.Fatalf("recorder entry = %+v, want %+v", entries[0], want)
	}
}

func TestNotificationIntentLabels(t *testing.T) {
	set := metrics.New()
	metrics.NewNotificationRecorder(set)
	response := httptest.NewRecorder()
	set.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, metrics.ScrapePath, nil))
	initial := response.Body.String()
	cases := []struct {
		intent PostCommitIntent
		want   string
	}{
		{DaemonWorkCommitted{}, "daemon_work"},
		{DaemonRuntimeEndedCommitted{}, "daemon_runtime_ended"},
		{DaemonProcessTerminationCommitted{}, "daemon_process_terminate"},
		{AgentEventCommitted{}, "agent_event"},
		{ToolCallUpdatedCommitted{}, "tool_call_update"},
		{WorkerControlCommitted{}, "worker_control"},
		{EventWebhookDeliveriesCommitted{}, "event_webhook"},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, notificationIntentLabel(tc.intent), "notificationIntentLabel(%T)", tc.intent)
		series := `omnara_notifications_total{intent="` + tc.want + `",reason="queue_full",result="dropped"} 0`
		_, direct := tc.intent.(WorkerControlCommitted)
		if present := strings.Contains(initial, series); present == direct {
			t.Errorf("initial overflow metric for %T: present=%t, want %t", tc.intent, present, !direct)
		}
	}
}

func TestSubscribeAgentFanoutWaitsForClosedFanoutRemoval(t *testing.T) {
	bus := &RedisBus{}
	closedFanout := newAgentFanout(bus, func(context.Context, []byte) (struct{}, bool) { return struct{}{}, true }, nil)
	close(closedFanout.ready)
	closedFanout.mu.Lock()
	closedFanout.closed = true
	closedFanout.mu.Unlock()

	liveFanout := newAgentFanout(bus, func(context.Context, []byte) (struct{}, bool) { return struct{}{}, true }, nil)
	close(liveFanout.ready)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	attempts := make(chan int, 4)
	done := make(chan error, 1)
	var sub Subscription
	go func() {
		attempt := 0
		var err error
		sub, err = subscribeAgentFanout(
			ctx,
			bus,
			"unused",
			func(context.Context, struct{}) {},
			func() (*agentFanout[struct{}], bool) {
				attempt++
				attempts <- attempt
				if attempt == 1 {
					return closedFanout, false
				}
				return liveFanout, false
			},
		)
		done <- err
	}()

	require.Equal(t, 1, <-attempts, "first fanout lookup attempt")
	select {
	case got := <-attempts:
		t.Fatalf("subscribe retried closed fanout before removal, attempt=%d", got)
	case err := <-done:
		t.Fatalf("subscribe returned before closed fanout removal: %v", err)
	case <-time.After(25 * time.Millisecond):
	}

	closedFanout.markRemoved()
	select {
	case err := <-done:
		require.NoError(t, err, "subscribe after closed fanout removal")
	case <-ctx.Done():
		t.Fatalf("timed out waiting for subscribe after closed fanout removal: %v", ctx.Err())
	}
	if sub == nil {
		t.Fatal("subscribe returned nil subscription")
	}
	require.NoError(t, sub.Unsubscribe(), "unsubscribe live fanout")
}

func TestAgentFanoutContainsSubscriberPanic(t *testing.T) {
	fanout := newAgentFanout(&RedisBus{}, func(context.Context, []byte) (struct{}, bool) { return struct{}{}, true },
		nil)
	fanout.subscribers[1] = func(context.Context, struct{}) {
		panic("subscriber failure")
	}
	called := false
	fanout.subscribers[2] = func(context.Context, struct{}) {
		called = true
	}

	fanout.dispatch(context.Background(), nil)

	require.True(t, called, "healthy subscriber was skipped after sibling panic")
}

func TestSubscribeAgentFanoutReturnsCancellationDuringSetup(t *testing.T) {
	bus := &RedisBus{}
	fanout := newAgentFanout(bus, func(context.Context, []byte) (struct{}, bool) { return struct{}{}, true }, nil)
	close(fanout.ready)
	ctx, cancel := context.WithCancel(context.Background())

	sub, err := subscribeAgentFanout(
		ctx,
		bus,
		"unused",
		func(context.Context, struct{}) {},
		func() (*agentFanout[struct{}], bool) {
			cancel()
			return fanout, false
		},
	)
	if !errors.Is(err, context.Canceled) || sub != nil {
		t.Fatalf("subscribe result = (%v, %v), want nil, context.Canceled", sub, err)
	}
	fanout.mu.Lock()
	defer fanout.mu.Unlock()
	require.Equal(t, 0, len(fanout.subscribers), "subscribers after canceled setup")
}

func TestTxNotificationsFlushIncludesAgentEvents(t *testing.T) {
	tx := NewTxNotifications()
	machineID := uuid.New()
	runtimeID := uuid.New()
	processID := uuid.New()
	agentA := uuid.New()
	agentB := uuid.New()
	workerID := uuid.New()
	workerAgentID := uuid.New()
	workerRuntimeID := uuid.New()
	toolCallID := uuid.New()
	tx.AddDaemonWork(machineID)
	tx.AddDaemonRuntimeEnded(runtimeID, machineID, DaemonRuntimeEndReconnect)
	tx.AddDaemonProcessTermination(machineID, processID)
	tx.AddDaemonProcessTermination(machineID, processID)
	tx.AddAgentEvent(agentA, 7, "agent_input")
	tx.AddAgentEvent(agentA, 8, "agent_input")
	tx.AddAgentEvent(agentB, 1, "agent_input")
	wantEvents := []AgentEventReference{{Sequence: 7, Kind: "agent_input"}, {Sequence: 8, Kind: "agent_input"}}
	got := tx.AgentEvents()[agentA]
	require.True(t, slices.Equal(got, wantEvents), "agent A collected sequences = %v, want [7 8]", got)
	if got := tx.AgentEvents()[agentB]; !slices.Equal(got, []AgentEventReference{{Sequence: 1, Kind: "agent_input"}}) {
		t.Fatalf("agent B collected sequences = %v, want [1]", got)
	}
	tx.AddToolCallUpdate(agentA, toolCallID, "awaiting_authorization", nil)
	tx.AddToolCallUpdate(agentA, toolCallID, "ready", nil)
	tx.AddWorkerControlCancel(workerID, workerAgentID, workerRuntimeID)

	publisher := &capturingPublisher{}
	tx.Flush(context.Background(), publisher)
	require.NotContains(t, publisher.intents, PostCommitIntent(EventWebhookDeliveriesCommitted{}),
		"queued agent events alone do not prove a webhook delivery was inserted")

	var sawDaemonWork, sawRuntimeEnded, sawProcessTermination bool
	var sawWorkerControl bool
	agentSeen := map[uuid.UUID]int{}
	toolCallStates := []string{}
	for _, intent := range publisher.intents {
		switch v := intent.(type) {
		case DaemonWorkCommitted:
			sawDaemonWork = true
		case DaemonRuntimeEndedCommitted:
			sawRuntimeEnded = true
		case DaemonProcessTerminationCommitted:
			sawProcessTermination = true
			if v.MachineID != machineID || len(v.ProcessIDs) != 1 || v.ProcessIDs[0] != processID {
				t.Fatalf("process termination intent = %+v, want machine/process", v)
			}
		case AgentEventCommitted:
			agentSeen[v.AgentID]++
		case ToolCallUpdatedCommitted:
			require.Equal(t, agentA, v.AgentID, "tool call update = %+v, want agent/tool call", v)
			require.Equal(t, toolCallID, v.ToolCallID, "tool call update = %+v, want agent/tool call", v)
			toolCallStates = append(toolCallStates, v.State)
		case WorkerControlCommitted:
			sawWorkerControl = true
			if v.WorkerProcessID != workerID ||
				v.Control.Kind != WorkerControlKindCancel ||
				v.Control.Cancel == nil ||
				v.Control.Cancel.AgentID != workerAgentID ||
				v.Control.Cancel.RuntimeLockID != workerRuntimeID {
				t.Fatalf("worker control intent = %+v, want worker/runtime cancel", v)
			}
		}
	}
	require.True(t, sawDaemonWork, "flush missing intents")
	require.True(t, sawRuntimeEnded, "flush missing intents")
	require.True(t, sawProcessTermination, "flush missing intents")
	require.True(t, sawWorkerControl, "flush missing intents")
	require.Equal(t, 1, agentSeen[agentA], "agent dedup failed: %+v", agentSeen)
	require.Equal(t, 1, agentSeen[agentB], "agent dedup failed: %+v", agentSeen)
	require.True(t, slices.Equal(toolCallStates, []string{"awaiting_authorization", "ready"}),
		"tool call states = %v, want both transitions in order", toolCallStates)
}

type capturingPublisher struct {
	mu      sync.Mutex
	intents []PostCommitIntent
}

func (p *capturingPublisher) PublishPostCommit(_ context.Context, intent PostCommitIntent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.intents = append(p.intents, intent)
}

func TestTxNotificationsFlushWakesEventWebhooksOnce(t *testing.T) {
	tx := NewTxNotifications()
	tx.AddEventWebhookDeliveries()
	tx.AddEventWebhookDeliveries()
	publisher := &capturingPublisher{}
	tx.Flush(context.Background(), publisher)
	require.Equal(t, []PostCommitIntent{EventWebhookDeliveriesCommitted{}}, publisher.intents)

	var absent *TxNotifications
	absent.AddEventWebhookDeliveries()
	absent.Flush(context.Background(), publisher)
	require.Len(t, publisher.intents, 1)
}
