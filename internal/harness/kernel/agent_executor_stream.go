package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/publicid"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

func (e AgentExecutor) streamSinkForCall(
	ctx context.Context,
	agentID, turnID, modelCallContextID uuid.UUID,
) *harnessStreamSink {
	if e.StreamPublisher == nil {
		return nil
	}
	publicID, err := publicid.Encode(publicid.KindModelCallContext, modelCallContextID)
	if err != nil {
		if e.StreamLog != nil {
			e.StreamLog.Warn(
				"skip stream sink: encode public id failed",
				"model_call_context_id", modelCallContextID,
				"error", err,
			)
		}
		return nil
	}
	publicTurnID, err := publicid.Encode(publicid.KindAgentTurn, turnID)
	if err != nil {
		if e.StreamLog != nil {
			e.StreamLog.Warn(
				"skip stream sink: encode public turn id failed",
				"turn_id", turnID,
				"error", err,
			)
		}
		return nil
	}
	sink := &harnessStreamSink{
		publisher:          e.StreamPublisher,
		log:                e.StreamLog,
		agentID:            agentID,
		turnID:             publicTurnID,
		modelCallContextID: publicID,
		toolCalls:          make(map[string]streamToolCall),
		events:             make(chan streamEnvelope, streamSinkBufferSize),
		done:               make(chan struct{}),
	}
	go sink.run(ctx)
	return sink
}

const (
	streamSinkBufferSize       = 256
	streamSinkCoalesceInterval = 100 * time.Millisecond
	streamSinkPublishTimeout   = 250 * time.Millisecond
	streamSinkCloseTimeout     = 2 * time.Second
)

type harnessStreamSink struct {
	publisher          notifications.AgentStreamDeltaPublisher
	log                *slog.Logger
	agentID            uuid.UUID
	turnID             string
	modelCallContextID string
	frameSeq           atomic.Uint64
	sourceSeq          atomic.Uint64
	toolCallMu         sync.Mutex
	toolCalls          map[string]streamToolCall
	eventsMu           sync.RWMutex
	events             chan streamEnvelope
	done               chan struct{}
	closed             bool
}

type streamToolCall struct {
	id       uuid.UUID
	publicID string
}

type streamEnvelope struct {
	TurnID             string            `json:"turn_id"`
	ModelCallContextID string            `json:"model_call_context_id"`
	Seq                uint64            `json:"seq"`
	SourceSeqStart     uint64            `json:"source_seq_start"`
	SourceSeqEnd       uint64            `json:"source_seq_end"`
	CoalescedCount     uint64            `json:"coalesced_count"`
	Event              model.StreamEvent `json:"event"`
}

func (s *harnessStreamSink) Emit(ctx context.Context, event model.StreamEvent) {
	_ = ctx
	if s == nil || s.publisher == nil {
		return
	}
	s.eventsMu.RLock()
	defer s.eventsMu.RUnlock()
	if s.closed {
		return
	}
	if event.Kind == model.StreamEventBlockStart {
		if event.Block == nil {
			return
		}
		switch event.Block.Kind {
		case model.StreamBlockText, model.StreamBlockThinking:
			event.Block = &model.StreamBlock{Kind: event.Block.Kind}
		case model.StreamBlockToolUse:
			if strings.TrimSpace(event.Block.ToolCallID) == "" {
				return
			}
			publicID, ok := s.mintToolCallID(event.Block.ToolCallID)
			if !ok {
				return
			}
			block := *event.Block
			block.ToolCallID = publicID
			if strings.TrimSpace(block.ToolName) == "" {
				block.ToolName = model.UnparseableToolCallName
			}
			event.Block = &block
		default:
			return
		}
	}
	sourceSeq := s.sourceSeq.Add(1)
	envelope := streamEnvelope{
		TurnID:             s.turnID,
		ModelCallContextID: s.modelCallContextID,
		SourceSeqStart:     sourceSeq,
		SourceSeqEnd:       sourceSeq,
		CoalescedCount:     1,
		Event:              event,
	}
	select {
	case s.events <- envelope:
	default:
		if s.log != nil {
			s.log.Debug(
				"drop stream delta: publish buffer full",
				"agent_id", s.agentID,
				"model_call_context_id", s.modelCallContextID,
				"source_seq", envelope.SourceSeqStart,
			)
		}
	}
}

func (s *harnessStreamSink) mintToolCallID(providerCallID string) (string, bool) {
	s.toolCallMu.Lock()
	defer s.toolCallMu.Unlock()
	if existing, ok := s.toolCalls[providerCallID]; ok {
		return existing.publicID, true
	}
	id, err := uuid.NewV7()
	if err != nil {
		if s.log != nil {
			s.log.Warn("mint streamed tool call id failed", "error", err)
		}
		return "", false
	}
	publicID, err := publicid.Encode(publicid.KindToolCall, id)
	if err != nil {
		if s.log != nil {
			s.log.Warn("encode streamed tool call id failed", "error", err)
		}
		return "", false
	}
	s.toolCalls[providerCallID] = streamToolCall{id: id, publicID: publicID}
	return publicID, true
}

func (s *harnessStreamSink) ToolCallIDs() map[string]uuid.UUID {
	if s == nil {
		return nil
	}
	s.toolCallMu.Lock()
	defer s.toolCallMu.Unlock()
	ids := make(map[string]uuid.UUID, len(s.toolCalls))
	for providerCallID, call := range s.toolCalls {
		ids[providerCallID] = call.id
	}
	return ids
}

func (s *harnessStreamSink) Close() {
	if s == nil {
		return
	}
	s.eventsMu.Lock()
	if !s.closed {
		s.closed = true
		close(s.events)
	}
	s.eventsMu.Unlock()
	select {
	case <-s.done:
	case <-time.After(streamSinkCloseTimeout):
	}
}

func (s *harnessStreamSink) run(ctx context.Context) {
	defer close(s.done)
	timer := time.NewTimer(streamSinkCoalesceInterval)
	defer timer.Stop()
	timer.Stop()
	var tick <-chan time.Time
	var pending streamEnvelope
	var delta strings.Builder
	flush := func() {
		if pending.CoalescedCount == 0 {
			return
		}
		pending.Event.Delta = delta.String()
		s.publish(ctx, pending)
		pending = streamEnvelope{}
		delta.Reset()
		timer.Stop()
		tick = nil
	}
	for {
		select {
		case envelope, ok := <-s.events:
			if !ok {
				flush()
				return
			}
			if !coalescableStreamEvent(envelope.Event.Kind) {
				flush()
				s.publish(ctx, envelope)
				continue
			}
			if pending.CoalescedCount != 0 &&
				(pending.Event.Kind != envelope.Event.Kind || pending.Event.BlockIndex != envelope.Event.BlockIndex ||
					pending.SourceSeqEnd+1 != envelope.SourceSeqStart) {
				flush()
			}
			if pending.CoalescedCount == 0 {
				pending = envelope
				delta.WriteString(envelope.Event.Delta)
				timer.Reset(streamSinkCoalesceInterval)
				tick = timer.C
			} else {
				delta.WriteString(envelope.Event.Delta)
				pending.SourceSeqEnd = envelope.SourceSeqEnd
				pending.CoalescedCount += envelope.CoalescedCount
			}
		case <-tick:
			flush()
		}
	}
}

func coalescableStreamEvent(kind model.StreamEventKind) bool {
	switch kind {
	case model.StreamEventTextDelta, model.StreamEventThinkingDelta, model.StreamEventToolArgsDelta:
		return true
	default:
		return false
	}
}

func (s *harnessStreamSink) publish(ctx context.Context, envelope streamEnvelope) {
	envelope.Seq = s.frameSeq.Add(1)
	event, err := publicStreamDelta(envelope.Event)
	if err != nil {
		s.logDroppedFrame(ctx, envelope, err)
		return
	}
	payload, err := json.Marshal(streamDeltaEnvelope{
		TurnID:             envelope.TurnID,
		ModelCallContextID: envelope.ModelCallContextID,
		Seq:                envelope.Seq,
		SourceSeqStart:     envelope.SourceSeqStart,
		SourceSeqEnd:       envelope.SourceSeqEnd,
		CoalescedCount:     envelope.CoalescedCount,
		Event:              event,
	})
	if err != nil {
		s.logDroppedFrame(ctx, envelope, err)
		return
	}
	publishCtx, cancel := context.WithTimeout(ctx, streamSinkPublishTimeout)
	defer cancel()
	err = publishStreamDelta(publishCtx, s.publisher, s.agentID, payload)
	if err != nil && s.log != nil {
		s.log.Debug(
			"publish stream delta failed",
			"agent_id", s.agentID,
			"model_call_context_id", s.modelCallContextID,
			"seq", envelope.Seq,
			"source_seq_start", envelope.SourceSeqStart,
			"source_seq_end", envelope.SourceSeqEnd,
			"error", err,
		)
	}
}

func (s *harnessStreamSink) logDroppedFrame(ctx context.Context, envelope streamEnvelope, err error) {
	event := logpkg.NewEvent(ctx, "agent.stream_delta.dropped", logpkg.Fields{
		"agent.id":                s.agentID,
		"turn.id":                 envelope.TurnID,
		"model_call_context.id":   envelope.ModelCallContextID,
		"stream.seq":              envelope.Seq,
		"stream.source_seq_start": envelope.SourceSeqStart,
		"stream.source_seq_end":   envelope.SourceSeqEnd,
		"stream.event_kind":       string(envelope.Event.Kind),
	})
	event.Error(err)
	event.Done(ctx)
}

func publishStreamDelta(
	ctx context.Context,
	publisher notifications.AgentStreamDeltaPublisher,
	agentID uuid.UUID,
	payload json.RawMessage,
) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("stream publisher panic: %v", recovered)
		}
	}()
	return publisher.PublishAgentStreamDelta(ctx, agentID, payload)
}

type heldStreamErrors struct {
	next   model.StreamSink
	event  *model.StreamEvent
	output bool
}

func (s *heldStreamErrors) Emit(ctx context.Context, event model.StreamEvent) {
	if event.Kind == model.StreamEventError {
		s.event = &event
		return
	}
	s.output = true
	s.next.Emit(ctx, event)
}

func (s *heldStreamErrors) release(ctx context.Context) {
	if s == nil || s.event == nil {
		return
	}
	s.next.Emit(ctx, *s.event)
	s.event = nil
}
