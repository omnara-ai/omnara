package geminiinteractions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
)

var errInteractionsStreamTerminal = errors.New("gemini interactions stream reached a terminal error")

func (p protocol) StreamAccept() string {
	return route.ServerSentEventsMediaType
}

func (p protocol) IsStreamingResponse(contentType string) bool {
	return route.MatchesMediaType(contentType, route.ServerSentEventsMediaType)
}

func (p protocol) BuildStreamRequest(body json.RawMessage) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return nil, errors.New("gemini-interactions request body must be a JSON object")
	}
	fields["stream"] = json.RawMessage(`true`)
	return json.Marshal(fields)
}

func (p protocol) ConsumeStream(
	ctx context.Context,
	body io.Reader,
	statusCode int,
	header http.Header,
	sink model.StreamSink,
) (model.Response, error) {
	emit := model.NewStreamEmitter(sink)
	acc := &interactionsStreamAccumulator{
		protocol:       p,
		statusCode:     statusCode,
		header:         header,
		emit:           emit,
		activeSteps:    make(map[int]*streamStepState),
		completedSteps: make(map[int]json.RawMessage),
	}
	readErr := route.ReadSSEEvents(ctx, body, func(ev route.SSEEvent) error {
		if err := acc.handle(ctx, ev); err != nil {
			acc.hadDecodeErr = true
			return err
		}
		if acc.streamErr != nil {
			return errInteractionsStreamTerminal
		}
		return nil
	})
	if readErr != nil && !errors.Is(readErr, errInteractionsStreamTerminal) {
		completedBeforeEOF := ctx.Err() == nil &&
			!errors.Is(readErr, route.ErrProviderResponseTooLarge) &&
			!acc.hadDecodeErr &&
			acc.streamErr == nil &&
			acc.terminalReceived &&
			acc.usageAtTerminal
		if !completedBeforeEOF {
			acc.abortOpenBlocks(ctx)
			emit.Error(ctx, readErr.Error())
			return acc.partialResponse(), model.AmbiguousProviderOutcome(model.ProviderError{
				Kind:       model.ErrorKindTransient,
				Source:     p.errorSource(),
				StatusCode: statusCode,
				Message:    fmt.Sprintf("read gemini interactions stream: %v", readErr),
				RequestID:  model.RequestIDFromHeader(header),
				RetryAfter: model.RetryAfterFromHeader(header),
				Cause:      readErr,
			})
		}
	}
	if acc.streamErr != nil {
		acc.abortOpenBlocks(ctx)
		emit.Error(ctx, acc.streamErr.Error())
		return acc.partialResponse(), acc.streamErr
	}
	if !acc.terminalReceived {
		err := model.AmbiguousProviderOutcome(model.ProviderError{
			Kind:       model.ErrorKindTransient,
			Source:     p.errorSource(),
			StatusCode: statusCode,
			Message:    "gemini interactions stream ended without a terminal interaction.completed event",
			RequestID:  model.RequestIDFromHeader(header),
			RetryAfter: model.RetryAfterFromHeader(header),
		})
		acc.abortOpenBlocks(ctx)
		emit.Error(ctx, err.Error())
		return acc.partialResponse(), err
	}
	if err := acc.closeRemainingSteps(ctx); err != nil {
		emit.Error(ctx, err.Error())
		return acc.partialResponse(), model.ProviderError{
			Kind:       model.ErrorKindUnknown,
			Source:     p.errorSource(),
			StatusCode: statusCode,
			Message:    err.Error(),
			RequestID:  model.RequestIDFromHeader(header),
			RetryAfter: model.RetryAfterFromHeader(header),
			Cause:      err,
		}
	}
	responseBody, err := acc.responseBody()
	if err != nil {
		emit.Error(ctx, err.Error())
		return acc.partialResponse(), model.ProviderError{
			Kind:       model.ErrorKindUnknown,
			Source:     p.errorSource(),
			StatusCode: statusCode,
			Message:    err.Error(),
			RequestID:  model.RequestIDFromHeader(header),
			RetryAfter: model.RetryAfterFromHeader(header),
			Cause:      err,
		}
	}
	out, err := p.parseResponse(route.Response{
		StatusCode: statusCode,
		Header:     header,
		Body:       responseBody,
	}, acc.syntheticCallIDs, acc.incompleteCallIndices)
	if err != nil {
		emit.Error(ctx, err.Error())
		if _, ok := model.ClassifyError(err); !ok {
			err = model.ProviderError{
				Kind:       model.ErrorKindUnknown,
				Source:     p.errorSource(),
				StatusCode: statusCode,
				Message:    err.Error(),
				RequestID:  model.RequestIDFromHeader(header),
				RetryAfter: model.RetryAfterFromHeader(header),
				Cause:      err,
			}
		}
		return out, err
	}
	emit.MessageStop(ctx, out.StopReason, out.Usage)
	return out, nil
}

type interactionsStreamAccumulator struct {
	protocol   protocol
	statusCode int
	header     http.Header
	emit       model.StreamEmitter

	interactionID    string
	fallbackStreamID string
	modelSlug        string
	status           string
	serviceTier      string
	usage            *interactionUsage
	usageAtTerminal  bool
	terminalReceived bool
	finalError       *geminiErrorBody
	finalErrors      []geminiErrorBody

	activeSteps           map[int]*streamStepState
	completedSteps        map[int]json.RawMessage
	nextBlockIdx          int
	toolIndex             int
	syntheticCallIDs      map[int]string
	incompleteCallIndices map[int]bool
	streamErr             error
	hadDecodeErr          bool
}

type streamStepState struct {
	index        int
	stepType     string
	rawStart     json.RawMessage
	blockIdx     int
	blockStarted bool

	thoughtText      strings.Builder
	thoughtSignature string

	outputBlocks []responseContentBlock
	outputText   strings.Builder

	toolIndex        int
	callID           string
	toolName         string
	toolSignature    string
	initialArgs      json.RawMessage
	argsDelta        strings.Builder
	argsDeltaEmitted bool
}

func (a *interactionsStreamAccumulator) partialResponse() model.Response {
	out := interactionResponseEvidence(interactionResponse{
		ID:          a.interactionID,
		Model:       a.modelSlug,
		ServiceTier: a.serviceTier,
		Usage:       a.usage,
	})
	out.Usage.Incomplete = out.Usage != (model.Usage{})
	return out
}

type sseEventEnvelope struct {
	EventType     string               `json:"event_type"`
	Type          string               `json:"type"`
	Index         int                  `json:"index"`
	InteractionID string               `json:"interaction_id"`
	Status        string               `json:"status"`
	Interaction   *interactionResponse `json:"interaction"`
	Step          json.RawMessage      `json:"step"`
	Delta         *sseStepDelta        `json:"delta"`
	Usage         *interactionUsage    `json:"usage"`
	Error         *geminiErrorBody     `json:"error"`
}

type sseStepDelta struct {
	Type      string                `json:"type"`
	Text      string                `json:"text"`
	Signature string                `json:"signature"`
	Arguments string                `json:"arguments"`
	MIMEType  string                `json:"mime_type"`
	Data      string                `json:"data"`
	Content   *responseContentBlock `json:"content"`
}

func (a *interactionsStreamAccumulator) handle(ctx context.Context, ev route.SSEEvent) error {
	data := strings.TrimSpace(ev.Data)
	if data == "" || data == "[DONE]" {
		return nil
	}
	if err := model.ValidateProviderJSON([]byte(data)); err != nil {
		return fmt.Errorf("validate gemini interactions stream event: %w", err)
	}
	var payload sseEventEnvelope
	if err := json.Unmarshal([]byte(data), &payload); err != nil {
		return fmt.Errorf("decode gemini interactions stream event: %w", err)
	}
	eventType := firstNonEmpty(payload.EventType, payload.Type, ev.Event)
	switch eventType {
	case "interaction.created":
		if payload.Interaction != nil {
			a.captureInteractionMeta(payload.Interaction)
		}
	case "interaction.status_update", "interaction.in_progress":
		if payload.Interaction != nil {
			a.captureInteractionMeta(payload.Interaction)
		}
		if payload.InteractionID != "" && a.interactionID == "" {
			a.interactionID = payload.InteractionID
		}
		if payload.Status != "" {
			a.status = payload.Status
		}
		if payload.Usage != nil {
			a.usage = mergeInteractionUsage(a.usage, payload.Usage)
			if a.terminalReceived {
				a.usageAtTerminal = true
			}
		}
	case "step.start":
		return a.handleStepStart(ctx, payload.Index, payload.Step)
	case "step.delta":
		return a.handleStepDelta(ctx, payload.Index, payload.Delta)
	case "step.stop":
		if payload.Usage != nil {
			a.usage = mergeInteractionUsage(a.usage, payload.Usage)
		}
		return a.handleStepStop(ctx, payload.Index)
	case "interaction.completed":
		a.terminalReceived = true
		if payload.Interaction != nil {
			a.captureInteractionMeta(payload.Interaction)
			if payload.Interaction.Usage != nil {
				a.usageAtTerminal = true
			}
			if payload.Interaction.Error.present() {
				a.finalError = payload.Interaction.Error
			}
			if len(payload.Interaction.Errors) > 0 {
				a.finalErrors = payload.Interaction.Errors
			}
		}
		if payload.Usage != nil {
			a.usage = mergeInteractionUsage(a.usage, payload.Usage)
			a.usageAtTerminal = true
		}
	case "error":
		a.streamErr = interactionsProviderError(
			a.protocol.errorSource(),
			a.statusCode,
			a.header,
			payload.Error,
			"gemini interactions stream failed",
		)
	case "done":
	default:
		if payload.Error.present() {
			a.streamErr = interactionsProviderError(
				a.protocol.errorSource(),
				a.statusCode,
				a.header,
				payload.Error,
				"gemini interactions stream failed",
			)
		}
	}
	return nil
}

func (a *interactionsStreamAccumulator) captureInteractionMeta(interaction *interactionResponse) {
	if interaction.ID != "" {
		a.interactionID = interaction.ID
	}
	if interaction.Model != "" {
		a.modelSlug = interaction.Model
	}
	if interaction.Status != "" {
		a.status = interaction.Status
	}
	if interaction.ServiceTier != "" {
		a.serviceTier = interaction.ServiceTier
	}
	if interaction.Usage != nil {
		a.usage = mergeInteractionUsage(a.usage, interaction.Usage)
	}
}

func (a *interactionsStreamAccumulator) handleStepStart(
	ctx context.Context,
	index int,
	rawStep json.RawMessage,
) error {
	var step responseStep
	if len(bytes.TrimSpace(rawStep)) > 0 {
		if err := json.Unmarshal(rawStep, &step); err != nil {
			return fmt.Errorf("decode gemini interactions step.start: %w", err)
		}
	}
	state := &streamStepState{
		index:    index,
		stepType: step.Type,
		rawStart: rawStep,
	}
	switch step.Type {
	case "function_call":
		callID := strings.TrimSpace(step.ID)
		if callID == "" {
			idSource := strings.TrimSpace(a.interactionID)
			if idSource == "" {
				if a.fallbackStreamID == "" {
					a.fallbackStreamID = uuid.NewString()
				}
				idSource = a.fallbackStreamID
			}
			callID = syntheticToolCallID(idSource, a.toolIndex)
			if a.syntheticCallIDs == nil {
				a.syntheticCallIDs = make(map[int]string)
			}
			a.syntheticCallIDs[a.toolIndex] = callID
		}
		state.toolIndex = a.toolIndex
		a.toolIndex++
		state.callID = callID
		state.toolName = step.Name
		state.toolSignature = step.Signature
		state.initialArgs = bytes.TrimSpace(step.Arguments)
		blockIdx := a.nextBlockIdx
		a.nextBlockIdx++
		state.blockIdx = blockIdx
		state.blockStarted = true
		a.emit.BlockStart(ctx, blockIdx, model.StreamBlock{
			Kind:       model.StreamBlockToolUse,
			ToolCallID: callID,
			ToolName:   step.Name,
		})
	case "thought":
		if step.Signature != "" {
			state.thoughtSignature = step.Signature
		}
		if summary := thoughtSummaryText(step.Summary); summary != "" {
			state.thoughtText.WriteString(summary)
			blockIdx := a.nextBlockIdx
			a.nextBlockIdx++
			state.blockIdx = blockIdx
			state.blockStarted = true
			a.emit.BlockStart(ctx, blockIdx, model.StreamBlock{Kind: model.StreamBlockThinking})
			a.emit.ThinkingDelta(ctx, blockIdx, summary)
		}
	}
	a.activeSteps[index] = state
	return nil
}

func (a *interactionsStreamAccumulator) handleStepDelta(
	ctx context.Context,
	index int,
	delta *sseStepDelta,
) error {
	if delta == nil {
		return nil
	}
	state, ok := a.activeSteps[index]
	if !ok {
		stepType := "model_output"
		if delta.Type == "thought_summary" || delta.Type == "thought_signature" || delta.Type == "thought" {
			stepType = "thought"
		} else if delta.Type == "arguments_delta" {
			stepType = "function_call"
		}
		state = &streamStepState{index: index, stepType: stepType}
		a.activeSteps[index] = state
	}
	switch delta.Type {
	case "text":
		if delta.Text == "" {
			return nil
		}
		state.outputText.WriteString(delta.Text)
		if !state.blockStarted {
			state.blockIdx = a.nextBlockIdx
			a.nextBlockIdx++
			state.blockStarted = true
			a.emit.BlockStart(ctx, state.blockIdx, model.StreamBlock{Kind: model.StreamBlockText})
		}
		a.emit.TextDelta(ctx, state.blockIdx, delta.Text)
	case "thought_summary", "thought":
		text := delta.Text
		if text == "" && delta.Content != nil {
			text = delta.Content.Text
		}
		if text == "" {
			return nil
		}
		state.thoughtText.WriteString(text)
		if !state.blockStarted {
			state.blockIdx = a.nextBlockIdx
			a.nextBlockIdx++
			state.blockStarted = true
			a.emit.BlockStart(ctx, state.blockIdx, model.StreamBlock{Kind: model.StreamBlockThinking})
		}
		a.emit.ThinkingDelta(ctx, state.blockIdx, text)
	case "thought_signature":
		if delta.Signature != "" {
			if state.stepType == "function_call" {
				state.toolSignature = delta.Signature
			} else {
				state.thoughtSignature = delta.Signature
			}
		}
	case "arguments_delta":
		if delta.Arguments == "" {
			return nil
		}
		state.argsDelta.WriteString(delta.Arguments)
		if state.blockStarted {
			state.argsDeltaEmitted = true
			a.emit.ToolArgsDelta(ctx, state.blockIdx, delta.Arguments)
		}
	case "image", "audio", "video":
		if state.outputText.Len() > 0 {
			state.outputBlocks = append(state.outputBlocks, responseContentBlock{
				Type: "text",
				Text: state.outputText.String(),
			})
			state.outputText.Reset()
		}
		state.outputBlocks = append(state.outputBlocks, responseContentBlock{
			Type:     delta.Type,
			MIMEType: delta.MIMEType,
			Data:     delta.Data,
		})
	}
	return nil
}

func (a *interactionsStreamAccumulator) handleStepStop(ctx context.Context, index int) error {
	state, ok := a.activeSteps[index]
	if !ok {
		return nil
	}
	delete(a.activeSteps, index)
	return a.finalizeStep(ctx, state)
}

func (a *interactionsStreamAccumulator) finalizeStep(ctx context.Context, state *streamStepState) error {
	defer func() {
		if state.blockStarted {
			a.emit.BlockStop(ctx, state.blockIdx)
			state.blockStarted = false
		}
	}()
	switch state.stepType {
	case "thought":
		step := map[string]any{"type": "thought"}
		if state.thoughtSignature != "" {
			step["signature"] = state.thoughtSignature
		}
		if state.thoughtText.Len() > 0 {
			step["summary"] = []responseContentBlock{{
				Type: "text",
				Text: state.thoughtText.String(),
			}}
		}
		raw, err := json.Marshal(step)
		if err != nil {
			return fmt.Errorf("encode accumulated thought step: %w", err)
		}
		a.completedSteps[state.index] = raw
	case "model_output":
		blocks := state.outputBlocks
		if state.outputText.Len() > 0 {
			blocks = append(blocks, responseContentBlock{
				Type: "text",
				Text: state.outputText.String(),
			})
		}
		step := map[string]any{
			"type":    "model_output",
			"content": blocks,
		}
		raw, err := json.Marshal(step)
		if err != nil {
			return fmt.Errorf("encode accumulated model_output step: %w", err)
		}
		a.completedSteps[state.index] = raw
	case "function_call":
		var args json.RawMessage
		streamedArgs := strings.TrimSpace(state.argsDelta.String())
		switch {
		case streamedArgs != "":
			if modelenvelope.ValidateToolInput(json.RawMessage(streamedArgs)) != nil {
				if a.incompleteCallIndices == nil {
					a.incompleteCallIndices = make(map[int]bool)
				}
				a.incompleteCallIndices[state.toolIndex] = true
				args = json.RawMessage(`{}`)
			} else {
				args = json.RawMessage(streamedArgs)
			}
		case len(state.initialArgs) > 0 && modelenvelope.ValidateToolInput(state.initialArgs) == nil:
			args = state.initialArgs
			if state.blockStarted && !state.argsDeltaEmitted && string(args) != "{}" {
				a.emit.ToolArgsDelta(ctx, state.blockIdx, string(args))
			}
		default:
			args = json.RawMessage(`{}`)
		}
		step := functionCallStep{
			Type:      "function_call",
			ID:        state.callID,
			Name:      state.toolName,
			Arguments: args,
			Signature: state.toolSignature,
		}
		raw, err := json.Marshal(step)
		if err != nil {
			return fmt.Errorf("encode accumulated function_call step: %w", err)
		}
		a.completedSteps[state.index] = raw
	default:
		if len(bytes.TrimSpace(state.rawStart)) > 0 {
			a.completedSteps[state.index] = state.rawStart
		}
	}
	return nil
}

func (a *interactionsStreamAccumulator) closeRemainingSteps(ctx context.Context) error {
	indices := make([]int, 0, len(a.activeSteps))
	for idx := range a.activeSteps {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	for _, idx := range indices {
		if err := a.handleStepStop(ctx, idx); err != nil {
			return err
		}
	}
	return nil
}

func (a *interactionsStreamAccumulator) abortOpenBlocks(ctx context.Context) {
	indices := make([]int, 0, len(a.activeSteps))
	for idx := range a.activeSteps {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	for _, idx := range indices {
		state := a.activeSteps[idx]
		if state.blockStarted {
			a.emit.BlockStop(ctx, state.blockIdx)
			state.blockStarted = false
		}
	}
	clear(a.activeSteps)
}

func (a *interactionsStreamAccumulator) responseBody() (json.RawMessage, error) {
	indices := make([]int, 0, len(a.completedSteps))
	for idx := range a.completedSteps {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	steps := make([]json.RawMessage, 0, len(indices))
	for _, idx := range indices {
		steps = append(steps, a.completedSteps[idx])
	}
	response := interactionResponse{
		ID:          a.interactionID,
		Object:      "interaction",
		Model:       a.modelSlug,
		Status:      a.status,
		ServiceTier: a.serviceTier,
		Steps:       steps,
		Usage:       a.usage,
		Error:       a.finalError,
		Errors:      a.finalErrors,
	}
	body, err := json.Marshal(response)
	if err != nil {
		return nil, fmt.Errorf("assemble gemini interactions streamed response: %w", err)
	}
	return body, nil
}

func mergeInteractionUsage(into, delta *interactionUsage) *interactionUsage {
	if delta == nil {
		return into
	}
	if into == nil {
		copied := *delta
		copied.InputTokensByModality = append([]modalityTokens(nil), delta.InputTokensByModality...)
		copied.CachedTokensByModality = append([]modalityTokens(nil), delta.CachedTokensByModality...)
		return &copied
	}
	mergeReportedMax := func(dst, src *modelenvelope.ReportedCount) {
		if !src.Reported {
			return
		}
		if !dst.Reported || src.Count > dst.Count {
			dst.Count = src.Count
		}
		dst.Reported = true
	}
	mergeReportedMax(&into.TotalInputTokens, &delta.TotalInputTokens)
	mergeReportedMax(&into.TotalCachedTokens, &delta.TotalCachedTokens)
	mergeReportedMax(&into.TotalOutputTokens, &delta.TotalOutputTokens)
	mergeReportedMax(&into.TotalThoughtTokens, &delta.TotalThoughtTokens)
	mergeReportedMax(&into.TotalToolUseTokens, &delta.TotalToolUseTokens)
	mergeReportedMax(&into.TotalTokens, &delta.TotalTokens)
	if len(delta.InputTokensByModality) > 0 {
		into.InputTokensByModality = append([]modalityTokens(nil), delta.InputTokensByModality...)
	}
	if len(delta.CachedTokensByModality) > 0 {
		into.CachedTokensByModality = append([]modalityTokens(nil), delta.CachedTokensByModality...)
	}
	return into
}
