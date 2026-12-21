package kernel

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/publicid"
)

type capturingStreamPublisher struct {
	mu       sync.Mutex
	payloads []json.RawMessage
	panicOn  bool
}

func (p *capturingStreamPublisher) PublishAgentStreamDelta(
	ctx context.Context,
	_ uuid.UUID,
	payload json.RawMessage,
) error {
	if p.panicOn {
		panic("publisher failure")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.payloads = append(p.payloads, payload)
	return nil
}

func (p *capturingStreamPublisher) envelopes(t *testing.T) []streamEnvelope {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	envelopes := make([]streamEnvelope, 0, len(p.payloads))
	for _, payload := range p.payloads {
		var envelope streamEnvelope
		require.NoError(t, json.Unmarshal(payload, &envelope), "decode published envelope")
		envelopes = append(envelopes, envelope)
	}
	return envelopes
}

func newTestStreamSink(publisher *capturingStreamPublisher) *harnessStreamSink {
	sink := newUnstartedTestStreamSink(publisher)
	go sink.run(context.Background())
	return sink
}

func newUnstartedTestStreamSink(publisher *capturingStreamPublisher) *harnessStreamSink {
	sink := &harnessStreamSink{
		publisher:          publisher,
		agentID:            uuid.New(),
		turnID:             "trn_test",
		modelCallContextID: "mcc_test",
		toolCalls:          make(map[string]streamToolCall),
		events:             make(chan streamEnvelope, streamSinkBufferSize),
		done:               make(chan struct{}),
	}
	return sink
}

func TestHarnessStreamSinkContainsPublisherPanic(t *testing.T) {
	sink := newTestStreamSink(&capturingStreamPublisher{panicOn: true})
	sink.Emit(context.Background(), model.StreamEvent{
		Kind:       model.StreamEventTextDelta,
		BlockIndex: 0,
		Delta:      "hello",
	})
	sink.Close()
}

func TestHarnessStreamSinkPublishesInOrderAndCloseFlushes(t *testing.T) {
	publisher := &capturingStreamPublisher{}
	sink := newTestStreamSink(publisher)
	ctx := context.Background()
	sink.Emit(ctx, model.StreamEvent{
		Kind:       model.StreamEventBlockStart,
		BlockIndex: 0,
		Block:      &model.StreamBlock{Kind: model.StreamBlockText},
	})
	sink.Emit(ctx, model.StreamEvent{Kind: model.StreamEventTextDelta, BlockIndex: 0, Delta: "hello"})
	sink.Emit(ctx, model.StreamEvent{Kind: model.StreamEventBlockStop, BlockIndex: 0})
	sink.Close()
	envelopes := publisher.envelopes(t)
	require.NotEqual(t, 0, len(envelopes), "expected published envelopes after close")
	var text string
	lastSeq := uint64(0)
	for _, envelope := range envelopes {
		require.Equal(t, "trn_test", envelope.TurnID, "envelope turn id")
		require.Greater(t, envelope.Seq, lastSeq, "sequence not increasing: %+v", envelopes)
		lastSeq = envelope.Seq
		if envelope.SourceSeqStart == 0 || envelope.SourceSeqEnd < envelope.SourceSeqStart {
			t.Fatalf("invalid source sequence range: %+v", envelope)
		}
		if envelope.Event.Kind == model.StreamEventTextDelta {
			text += envelope.Event.Delta
		}
	}
	require.Equal(t, "hello", text, "expected flushed text delta")
	if envelopes[len(envelopes)-1].Event.Kind != model.StreamEventBlockStop {
		t.Fatalf("expected block stop last, got %+v", envelopes[len(envelopes)-1])
	}
}

func TestHarnessStreamSinkIgnoresEmitAfterClose(t *testing.T) {
	publisher := &capturingStreamPublisher{}
	sink := newTestStreamSink(publisher)
	sink.Close()
	sink.Emit(context.Background(), model.StreamEvent{
		Kind:       model.StreamEventTextDelta,
		BlockIndex: 0,
		Delta:      "late",
	})
	sink.Close()
	require.Len(t, publisher.envelopes(t), 0, "published after close")
}

func TestHarnessStreamSinkPreMintsPublicToolCallIDs(t *testing.T) {
	publisher := &capturingStreamPublisher{}
	sink := newTestStreamSink(publisher)
	ctx := context.Background()
	sink.Emit(ctx, model.StreamEvent{
		Kind:       model.StreamEventBlockStart,
		BlockIndex: 0,
		Block: &model.StreamBlock{
			Kind:       model.StreamBlockToolUse,
			ToolCallID: "provider-call-1",
			ToolName:   "shell",
		},
	})
	sink.Emit(ctx, model.StreamEvent{
		Kind:       model.StreamEventBlockStart,
		BlockIndex: 0,
		Block: &model.StreamBlock{
			Kind:       model.StreamBlockToolUse,
			ToolCallID: "provider-call-1",
			ToolName:   "shell",
		},
	})
	sink.Emit(ctx, model.StreamEvent{
		Kind:       model.StreamEventBlockStart,
		BlockIndex: 1,
		Block: &model.StreamBlock{
			Kind:       model.StreamBlockToolUse,
			ToolCallID: "provider-call-2",
			ToolName:   "web_search",
		},
	})
	sink.Close()

	envelopes := publisher.envelopes(t)
	frameToolCallIDs := make([]string, 0, len(envelopes))
	for _, envelope := range envelopes {
		if envelope.Event.Block == nil || envelope.Event.Block.Kind != model.StreamBlockToolUse {
			continue
		}
		frameToolCallIDs = append(frameToolCallIDs, envelope.Event.Block.ToolCallID)
	}
	require.Len(t, frameToolCallIDs, 3, "expected 3 tool_use frames")
	require.Equal(t, frameToolCallIDs[1], frameToolCallIDs[0], "repeated provider call minted different ids")
	require.NotEqual(t, frameToolCallIDs[2], frameToolCallIDs[0], "distinct provider calls share id")

	minted := sink.ToolCallIDs()
	require.Len(t, minted, 2, "minted ids")
	for providerCallID, id := range minted {
		publicID, err := publicid.Encode(publicid.KindToolCall, id)
		require.NoError(t, err, "encode minted id")
		var want string
		if providerCallID == "provider-call-1" {
			want = frameToolCallIDs[0]
		} else {
			want = frameToolCallIDs[2]
		}
		require.Equal(t, want, publicID, "minted id for %q", providerCallID)
	}
}

func TestHarnessStreamSinkEmitNeverBlocksAndDropsWhenQueueIsFull(t *testing.T) {
	publisher := &capturingStreamPublisher{}
	sink := newUnstartedTestStreamSink(publisher)
	ctx := context.Background()
	emitted := streamSinkBufferSize * 3
	emitDone := make(chan struct{})
	go func() {
		defer close(emitDone)
		for i := range emitted {
			sink.Emit(ctx, model.StreamEvent{
				Kind:       model.StreamEventBlockStart,
				BlockIndex: i,
				Block:      &model.StreamBlock{Kind: model.StreamBlockText},
			})
		}
	}()
	select {
	case <-emitDone:
	case <-time.After(5 * time.Second):
		go sink.run(context.Background())
		<-emitDone
		sink.Close()
		t.Fatal("emit blocked while the stream queue was full")
	}
	go sink.run(context.Background())
	sink.Close()
	envelopes := publisher.envelopes(t)
	require.Equal(t, streamSinkBufferSize, len(envelopes), "published envelopes")
	lastSeq := uint64(0)
	lastSourceSeqEnd := uint64(0)
	for _, envelope := range envelopes {
		require.Greater(t, envelope.Seq, lastSeq, "sequence not increasing: %+v", envelopes)
		lastSeq = envelope.Seq
		require.Greater(t, envelope.SourceSeqEnd, lastSourceSeqEnd, "source sequence not increasing: %+v", envelopes)
		lastSourceSeqEnd = envelope.SourceSeqEnd
	}
	require.Equal(t, uint64(streamSinkBufferSize), lastSourceSeqEnd, "last published source sequence want %d",
		streamSinkBufferSize)
}

func TestHarnessStreamSinkCoalescesQueuedDeltas(t *testing.T) {
	publisher := &capturingStreamPublisher{}
	sink := newUnstartedTestStreamSink(publisher)
	ctx := context.Background()
	sink.Emit(ctx, model.StreamEvent{Kind: model.StreamEventTextDelta, BlockIndex: 0, Delta: "a"})
	sink.Emit(ctx, model.StreamEvent{Kind: model.StreamEventTextDelta, BlockIndex: 0, Delta: "b"})
	sink.Emit(ctx, model.StreamEvent{Kind: model.StreamEventTextDelta, BlockIndex: 0, Delta: "c"})
	go sink.run(ctx)
	sink.Close()
	envelopes := publisher.envelopes(t)
	var text string
	for _, envelope := range envelopes {
		if envelope.Event.Kind == model.StreamEventTextDelta {
			text += envelope.Event.Delta
		}
	}
	require.Equal(t, "abc", text, "expected coalesced deltas to preserve content")
	require.Len(t, envelopes, 1, "expected one coalesced envelope")
	require.Equal(t, uint64(3), envelopes[0].CoalescedCount, "coalesced count")
	require.Equal(t, uint64(1), envelopes[0].SourceSeqStart, "source range")
	require.Equal(t, uint64(3), envelopes[0].SourceSeqEnd, "source range")
}
