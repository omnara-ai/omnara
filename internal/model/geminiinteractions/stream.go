package geminiinteractions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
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
	sawStepEvent          bool
}

type streamStepState struct {
	index        int
	stepType     string
	rawStart     json.RawMessage
	blockIdx     int
	blockStarted bool

	thoughtSignature string
	thoughtSummary   []json.RawMessage
	thoughtText      strings.Builder

	outputBlocks []json.RawMessage
	outputText   strings.Builder

	toolIndex        int
	callID           string
	toolName         string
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
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Signature string          `json:"signature"`
	Arguments string          `json:"arguments"`
	MIMEType  string          `json:"mime_type"`
	Data      string          `json:"data"`
	Content   json.RawMessage `json:"content"`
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
	case "interaction.status_update":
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
		a.sawStepEvent = true
		if payload.Usage != nil {
			a.usage = mergeInteractionUsage(a.usage, payload.Usage)
		}
		return a.handleStepStop(ctx, payload.Index, true)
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
			if !a.sawStepEvent {
				if err := a.replayTerminalSteps(ctx, payload.Interaction.Steps); err != nil {
					return err
				}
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

func (a *interactionsStreamAccumulator) replayTerminalSteps(ctx context.Context, steps []json.RawMessage) error {
	for index, raw := range steps {
		if err := a.handleStepStart(ctx, index, raw); err != nil {
			return err
		}
		if err := a.handleStepStop(ctx, index, true); err != nil {
			return err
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
	a.sawStepEvent = true
	var step responseStep
	var blocks struct {
		Summary []json.RawMessage `json:"summary"`
		Content []json.RawMessage `json:"content"`
	}
	if len(bytes.TrimSpace(rawStep)) > 0 {
		if err := json.Unmarshal(rawStep, &step); err != nil {
			return fmt.Errorf("decode gemini interactions step.start: %w", err)
		}
		if err := json.Unmarshal(rawStep, &blocks); err != nil {
			return fmt.Errorf("decode gemini interactions step.start: %w", err)
		}
	}
	state := &streamStepState{
		index:    index,
		stepType: step.Type,
		rawStart: rawStep,
	}
	a.activeSteps[index] = state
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
		state.initialArgs = bytes.TrimSpace(step.Arguments)
		state.blockIdx = a.nextBlockIdx
		a.nextBlockIdx++
		state.blockStarted = true
		a.emit.BlockStart(ctx, state.blockIdx, model.StreamBlock{
			Kind:       model.StreamBlockToolUse,
			ToolCallID: callID,
			ToolName:   step.Name,
		})
	case "thought":
		state.thoughtSignature = step.Signature
		for i, raw := range blocks.Summary {
			if err := flushTextBlock(&state.thoughtSummary, &state.thoughtText); err != nil {
				return err
			}
			if step.Summary[i].Type == "text" {
				a.appendThoughtText(ctx, state, step.Summary[i].Text)
				continue
			}
			state.thoughtSummary = append(state.thoughtSummary, raw)
		}
	case "model_output":
		for i, raw := range blocks.Content {
			if err := flushTextBlock(&state.outputBlocks, &state.outputText); err != nil {
				return err
			}
			if step.Content[i].Type == "text" {
				a.appendOutputText(ctx, state, step.Content[i].Text)
				continue
			}
			state.outputBlocks = append(state.outputBlocks, raw)
		}
	}
	return nil
}

func (a *interactionsStreamAccumulator) startBlock(
	ctx context.Context,
	state *streamStepState,
	kind model.StreamBlockKind,
) {
	if state.blockStarted {
		return
	}
	state.blockIdx = a.nextBlockIdx
	a.nextBlockIdx++
	state.blockStarted = true
	a.emit.BlockStart(ctx, state.blockIdx, model.StreamBlock{Kind: kind})
}

func (a *interactionsStreamAccumulator) appendOutputText(ctx context.Context, state *streamStepState, text string) {
	if text == "" {
		return
	}
	state.outputText.WriteString(text)
	a.startBlock(ctx, state, model.StreamBlockText)
	a.emit.TextDelta(ctx, state.blockIdx, text)
}

func (a *interactionsStreamAccumulator) appendThoughtText(ctx context.Context, state *streamStepState, text string) {
	if text == "" {
		return
	}
	state.thoughtText.WriteString(text)
	a.startBlock(ctx, state, model.StreamBlockThinking)
	a.emit.ThinkingDelta(ctx, state.blockIdx, text)
}

func flushTextBlock(blocks *[]json.RawMessage, text *strings.Builder) error {
	if text.Len() == 0 {
		return nil
	}
	raw, err := json.Marshal(responseContentBlock{Type: "text", Text: text.String()})
	if err != nil {
		return fmt.Errorf("encode accumulated text block: %w", err)
	}
	*blocks = append(*blocks, raw)
	text.Reset()
	return nil
}

func (a *interactionsStreamAccumulator) handleStepDelta(
	ctx context.Context,
	index int,
	delta *sseStepDelta,
) error {
	a.sawStepEvent = true
	if delta == nil {
		return nil
	}
	state, ok := a.activeSteps[index]
	if !ok {
		stepType := "model_output"
		switch delta.Type {
		case "thought_summary", "thought_signature", "thought":
			stepType = "thought"
		case "arguments_delta":
			stepType = "function_call"
		}
		if err := a.handleStepStart(ctx, index, json.RawMessage(`{"type":"`+stepType+`"}`)); err != nil {
			return err
		}
		state = a.activeSteps[index]
	}
	switch delta.Type {
	case "text":
		a.appendOutputText(ctx, state, delta.Text)
	case "thought_summary", "thought":
		if delta.Text != "" {
			a.appendThoughtText(ctx, state, delta.Text)
			return nil
		}
		if len(bytes.TrimSpace(delta.Content)) == 0 {
			return nil
		}
		var block responseContentBlock
		if err := json.Unmarshal(delta.Content, &block); err != nil {
			return fmt.Errorf("decode gemini interactions thought summary delta: %w", err)
		}
		if block.Type == "text" {
			a.appendThoughtText(ctx, state, block.Text)
			return nil
		}
		if err := flushTextBlock(&state.thoughtSummary, &state.thoughtText); err != nil {
			return err
		}
		state.thoughtSummary = append(state.thoughtSummary, delta.Content)
	case "thought_signature":
		if delta.Signature != "" {
			state.thoughtSignature = delta.Signature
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
		if err := flushTextBlock(&state.outputBlocks, &state.outputText); err != nil {
			return err
		}
		raw, err := json.Marshal(responseContentBlock{
			Type:     delta.Type,
			MIMEType: delta.MIMEType,
			Data:     delta.Data,
		})
		if err != nil {
			return fmt.Errorf("encode gemini interactions media delta: %w", err)
		}
		state.outputBlocks = append(state.outputBlocks, raw)
	}
	return nil
}

func (a *interactionsStreamAccumulator) handleStepStop(ctx context.Context, index int, stopped bool) error {
	state, ok := a.activeSteps[index]
	if !ok {
		return nil
	}
	delete(a.activeSteps, index)
	return a.finalizeStep(ctx, state, stopped)
}

func (a *interactionsStreamAccumulator) finalizeStep(
	ctx context.Context,
	state *streamStepState,
	stopped bool,
) error {
	defer func() {
		if state.blockStarted {
			a.emit.BlockStop(ctx, state.blockIdx)
			state.blockStarted = false
		}
	}()
	var step any
	switch state.stepType {
	case "thought":
		if err := flushTextBlock(&state.thoughtSummary, &state.thoughtText); err != nil {
			return err
		}
		thought := map[string]any{"type": "thought"}
		if state.thoughtSignature != "" {
			thought["signature"] = state.thoughtSignature
		}
		if len(state.thoughtSummary) > 0 {
			thought["summary"] = state.thoughtSummary
		}
		step = thought
	case "model_output":
		if err := flushTextBlock(&state.outputBlocks, &state.outputText); err != nil {
			return err
		}
		content := state.outputBlocks
		if content == nil {
			content = []json.RawMessage{}
		}
		step = map[string]any{
			"type":    "model_output",
			"content": content,
		}
	case "function_call":
		args, complete := a.finalFunctionCallArgs(ctx, state)
		if !complete || !stopped {
			if a.incompleteCallIndices == nil {
				a.incompleteCallIndices = make(map[int]bool)
			}
			a.incompleteCallIndices[state.toolIndex] = true
		}
		step = functionCallStep{
			Type:      "function_call",
			ID:        state.callID,
			Name:      state.toolName,
			Arguments: args,
		}
	default:
		if len(bytes.TrimSpace(state.rawStart)) > 0 {
			a.completedSteps[state.index] = state.rawStart
		}
		return nil
	}
	raw, err := json.Marshal(step)
	if err != nil {
		return fmt.Errorf("encode accumulated %s step: %w", state.stepType, err)
	}
	a.completedSteps[state.index] = raw
	return nil
}

func (a *interactionsStreamAccumulator) finalFunctionCallArgs(
	ctx context.Context,
	state *streamStepState,
) (json.RawMessage, bool) {
	if streamed := json.RawMessage(strings.TrimSpace(state.argsDelta.String())); len(streamed) > 0 {
		if modelenvelope.ValidateToolInput(streamed) != nil {
			return json.RawMessage(`{}`), false
		}
		return streamed, true
	}
	if modelenvelope.ValidateToolInput(state.initialArgs) != nil {
		return json.RawMessage(`{}`), false
	}
	if state.blockStarted && !state.argsDeltaEmitted && string(state.initialArgs) != "{}" {
		a.emit.ToolArgsDelta(ctx, state.blockIdx, string(state.initialArgs))
	}
	return state.initialArgs, true
}

func (a *interactionsStreamAccumulator) closeRemainingSteps(ctx context.Context) error {
	indices := make([]int, 0, len(a.activeSteps))
	for idx := range a.activeSteps {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	for _, idx := range indices {
		if err := a.handleStepStop(ctx, idx, false); err != nil {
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
		copied.InputTokensByModality = slices.Clone(delta.InputTokensByModality)
		copied.CachedTokensByModality = slices.Clone(delta.CachedTokensByModality)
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
		into.InputTokensByModality = slices.Clone(delta.InputTokensByModality)
	}
	if len(delta.CachedTokensByModality) > 0 || into.CachedTokensByModality == nil {
		into.CachedTokensByModality = slices.Clone(delta.CachedTokensByModality)
	}
	return into
}
