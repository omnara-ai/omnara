package geminigeneratecontent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
)

var errGeminiStreamTerminal = errors.New("gemini stream reached a terminal error")

func (p protocol) StreamAccept() string {
	return route.ServerSentEventsMediaType
}

func (p protocol) IsStreamingResponse(contentType string) bool {
	return route.MatchesMediaType(contentType, route.ServerSentEventsMediaType)
}

func (p protocol) BuildStreamRequest(body json.RawMessage) (json.RawMessage, error) {
	// Gemini selects streaming via the :streamGenerateContent?alt=sse URL rather than a body field.
	return body, nil
}

func (p protocol) ConsumeStream(
	ctx context.Context,
	body io.Reader,
	statusCode int,
	header http.Header,
	sink model.StreamSink,
) (model.Response, error) {
	emit := model.NewStreamEmitter(sink)
	acc := &geminiStreamAccumulator{
		protocol:   p,
		statusCode: statusCode,
		header:     header,
		emit:       emit,
	}
	readErr := route.ReadSSEEvents(ctx, body, func(ev route.SSEEvent) error {
		if err := acc.handle(ctx, ev); err != nil {
			acc.hadDecodeErr = true
			return err
		}
		if acc.streamErr != nil {
			return errGeminiStreamTerminal
		}
		return nil
	})
	if readErr != nil && !errors.Is(readErr, errGeminiStreamTerminal) {
		// If the server already sent a complete terminal frame along with final
		// usage metadata before an unclean connection close, preserve the
		// completed response unless the caller canceled or hit the byte limit.
		completedBeforeEOF := ctx.Err() == nil &&
			!errors.Is(readErr, route.ErrProviderResponseTooLarge) &&
			!acc.hadDecodeErr &&
			acc.streamErr == nil &&
			acc.hasCompleteTerminalOutcome() &&
			acc.usageAtTerminal
		if !completedBeforeEOF {
			acc.abortOpenBlock(ctx)
			emit.Error(ctx, readErr.Error())
			return acc.partialResponse(), model.AmbiguousProviderOutcome(model.ProviderError{
				Kind:       model.ErrorKindTransient,
				Source:     p.errorSource(),
				StatusCode: statusCode,
				Message:    fmt.Sprintf("read gemini stream: %v", readErr),
				RequestID:  model.RequestIDFromHeader(header),
				RetryAfter: model.RetryAfterFromHeader(header),
				Cause:      readErr,
			})
		}
	}
	if acc.streamErr != nil {
		acc.abortOpenBlock(ctx)
		emit.Error(ctx, acc.streamErr.Error())
		return acc.partialResponse(), acc.streamErr
	}
	if !acc.hasCompleteTerminalOutcome() {
		err := model.AmbiguousProviderOutcome(model.ProviderError{
			Kind:       model.ErrorKindTransient,
			Source:     p.errorSource(),
			StatusCode: statusCode,
			Message:    "gemini stream ended without a complete terminal outcome",
			RequestID:  model.RequestIDFromHeader(header),
			RetryAfter: model.RetryAfterFromHeader(header),
		})
		acc.abortOpenBlock(ctx)
		emit.Error(ctx, err.Error())
		return acc.partialResponse(), err
	}
	if err := acc.closeOpenBlock(ctx); err != nil {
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
	}, acc.syntheticCallIDs)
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

type geminiStreamAccumulator struct {
	protocol   protocol
	statusCode int
	header     http.Header
	emit       model.StreamEmitter

	responseID       string
	fallbackStreamID string
	modelVersion     string
	finishReason     string
	finishMessage    string
	promptBlock      *promptFeedback
	usage            *usageMetadata
	usageAtTerminal  bool

	// parts preserves exact signed part boundaries for ProviderReplay while
	// openBlock tracks the continuous UI stream block for text/thinking deltas.
	parts            []json.RawMessage
	pendingPart      *geminiPendingTextPart
	openBlock        *geminiOpenStreamBlock
	nextBlockIdx     int
	toolIndex        int
	syntheticCallIDs map[int]string
	streamErr        error
	hadDecodeErr     bool
}

type geminiOpenStreamBlock struct {
	index   int
	kind    model.StreamBlockKind
	thought bool
}

type geminiPendingTextPart struct {
	thought bool
	text    strings.Builder
}

func (a *geminiStreamAccumulator) hasCompleteTerminalOutcome() bool {
	if strings.TrimSpace(a.finishReason) != "" {
		return true
	}
	return a.promptBlock != nil && strings.TrimSpace(a.promptBlock.BlockReason) != ""
}

func (a *geminiStreamAccumulator) partialResponse() model.Response {
	out := geminiResponseEvidence(generateContentResponse{
		ResponseID:    a.responseID,
		ModelVersion:  a.modelVersion,
		UsageMetadata: a.usage,
	})
	out.Usage.Incomplete = out.Usage != (model.Usage{})
	return out
}

func (a *geminiStreamAccumulator) handle(ctx context.Context, ev route.SSEEvent) error {
	data := strings.TrimSpace(ev.Data)
	if data == "" {
		return nil
	}
	if err := model.ValidateProviderJSON([]byte(data)); err != nil {
		return fmt.Errorf("validate gemini stream event: %w", err)
	}
	var chunk generateContentResponse
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return fmt.Errorf("decode gemini stream chunk: %w", err)
	}
	if chunk.Error.present() {
		a.streamErr = geminiProviderError(
			a.protocol.errorSource(),
			a.statusCode,
			a.header,
			chunk.Error,
			"gemini stream failed",
		)
		return nil
	}
	if chunk.ResponseID != "" {
		a.responseID = chunk.ResponseID
	}
	if chunk.ModelVersion != "" {
		a.modelVersion = chunk.ModelVersion
	}
	if chunk.UsageMetadata != nil {
		a.usage = mergeGeminiUsage(a.usage, chunk.UsageMetadata)
		if a.hasCompleteTerminalOutcome() {
			a.usageAtTerminal = true
		}
	}
	if chunk.PromptFeedback != nil && strings.TrimSpace(chunk.PromptFeedback.BlockReason) != "" {
		a.promptBlock = chunk.PromptFeedback
		if chunk.UsageMetadata != nil {
			a.usageAtTerminal = true
		}
	}
	if len(chunk.Candidates) == 0 {
		return nil
	}
	cand, err := selectPrimaryCandidate(chunk.Candidates)
	if err != nil {
		return err
	}
	for _, rawPart := range cand.Content.Parts {
		if err := a.handlePart(ctx, rawPart); err != nil {
			return err
		}
	}
	if strings.TrimSpace(cand.FinishReason) != "" {
		a.finishReason = cand.FinishReason
		a.finishMessage = cand.FinishMessage
		if chunk.UsageMetadata != nil {
			a.usageAtTerminal = true
		}
	}
	return nil
}

func (a *geminiStreamAccumulator) handlePart(ctx context.Context, rawPart json.RawMessage) error {
	var part responsePart
	if err := json.Unmarshal(rawPart, &part); err != nil {
		return fmt.Errorf("decode gemini stream part: %w", err)
	}
	switch {
	case part.FunctionCall != nil:
		if err := a.closeOpenBlock(ctx); err != nil {
			return err
		}
		callID := strings.TrimSpace(part.FunctionCall.ID)
		if callID == "" {
			idSource := strings.TrimSpace(a.responseID)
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
		a.toolIndex++
		args := bytes.TrimSpace(part.FunctionCall.Args)
		if len(args) == 0 {
			args = json.RawMessage(`{}`)
		}
		toolName, toolArgs, _ := unwrapDeferredToolCall(part.FunctionCall.Name, args)
		blockIdx := a.nextBlockIdx
		a.nextBlockIdx++
		a.emit.BlockStart(ctx, blockIdx, model.StreamBlock{
			Kind:       model.StreamBlockToolUse,
			ToolCallID: callID,
			ToolName:   toolName,
		})
		if len(toolArgs) > 0 {
			a.emit.ToolArgsDelta(ctx, blockIdx, string(toolArgs))
		}
		a.emit.BlockStop(ctx, blockIdx)
		a.parts = append(a.parts, rawPart)
		return nil

	case part.Text != nil:
		delta := *part.Text
		wantKind := model.StreamBlockText
		if part.Thought {
			wantKind = model.StreamBlockThinking
		}
		// Never merge a signed part into an unsigned part or merge across thought boundaries.
		if a.pendingPart != nil && (a.pendingPart.thought != part.Thought || part.ThoughtSignature != "") {
			if err := a.flushPendingPart(); err != nil {
				return err
			}
		}
		if part.ThoughtSignature != "" {
			a.parts = append(a.parts, rawPart)
		} else if delta != "" {
			if a.pendingPart == nil {
				a.pendingPart = &geminiPendingTextPart{thought: part.Thought}
			}
			a.pendingPart.text.WriteString(delta)
		}
		if delta == "" {
			return nil
		}
		if a.openBlock != nil && a.openBlock.thought != part.Thought {
			a.emit.BlockStop(ctx, a.openBlock.index)
			a.openBlock = nil
		}
		if a.openBlock == nil {
			blockIdx := a.nextBlockIdx
			a.nextBlockIdx++
			a.openBlock = &geminiOpenStreamBlock{
				index:   blockIdx,
				kind:    wantKind,
				thought: part.Thought,
			}
			a.emit.BlockStart(ctx, blockIdx, model.StreamBlock{Kind: wantKind})
		}
		if part.Thought {
			a.emit.ThinkingDelta(ctx, a.openBlock.index, delta)
		} else {
			a.emit.TextDelta(ctx, a.openBlock.index, delta)
		}
		return nil

	default:
		if err := a.closeOpenBlock(ctx); err != nil {
			return err
		}
		a.parts = append(a.parts, rawPart)
		return nil
	}
}

func (a *geminiStreamAccumulator) flushPendingPart() error {
	if a.pendingPart == nil {
		return nil
	}
	pending := a.pendingPart
	a.pendingPart = nil
	part := map[string]any{"text": pending.text.String()}
	if pending.thought {
		part["thought"] = true
	}
	raw, err := json.Marshal(part)
	if err != nil {
		return fmt.Errorf("encode accumulated gemini text part: %w", err)
	}
	a.parts = append(a.parts, raw)
	return nil
}

func (a *geminiStreamAccumulator) closeOpenBlock(ctx context.Context) error {
	if err := a.flushPendingPart(); err != nil {
		return err
	}
	if a.openBlock == nil {
		return nil
	}
	block := a.openBlock
	a.openBlock = nil
	a.emit.BlockStop(ctx, block.index)
	return nil
}

func (a *geminiStreamAccumulator) abortOpenBlock(ctx context.Context) {
	a.pendingPart = nil
	if a.openBlock != nil {
		a.emit.BlockStop(ctx, a.openBlock.index)
		a.openBlock = nil
	}
}

func (a *geminiStreamAccumulator) responseBody() (json.RawMessage, error) {
	response := generateContentResponse{
		ResponseID:     a.responseID,
		ModelVersion:   a.modelVersion,
		PromptFeedback: a.promptBlock,
		UsageMetadata:  a.usage,
	}
	if strings.TrimSpace(a.finishReason) != "" || len(a.parts) > 0 {
		parts := a.parts
		if parts == nil {
			parts = []json.RawMessage{}
		}
		response.Candidates = []candidate{{
			Content: candidateContent{
				Role:  string(geminiRoleModel),
				Parts: parts,
			},
			FinishReason:  a.finishReason,
			FinishMessage: a.finishMessage,
		}}
	}
	body, err := json.Marshal(response)
	if err != nil {
		return nil, fmt.Errorf("assemble gemini streamed response body: %w", err)
	}
	return body, nil
}

func mergeGeminiUsage(into, delta *usageMetadata) *usageMetadata {
	if delta == nil {
		return into
	}
	if into == nil {
		copied := *delta
		copied.PromptTokensDetails = append([]modalityTokenCount(nil), delta.PromptTokensDetails...)
		copied.CacheTokensDetails = append([]modalityTokenCount(nil), delta.CacheTokensDetails...)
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
	mergeReportedMax(&into.PromptTokenCount, &delta.PromptTokenCount)
	mergeReportedMax(&into.CachedContentTokenCount, &delta.CachedContentTokenCount)
	mergeReportedMax(&into.CandidatesTokenCount, &delta.CandidatesTokenCount)
	mergeReportedMax(&into.ThoughtsTokenCount, &delta.ThoughtsTokenCount)
	mergeReportedMax(&into.ToolUsePromptTokenCount, &delta.ToolUsePromptTokenCount)
	mergeReportedMax(&into.TotalTokenCount, &delta.TotalTokenCount)
	if len(delta.PromptTokensDetails) > 0 {
		into.PromptTokensDetails = append([]modalityTokenCount(nil), delta.PromptTokensDetails...)
	}
	if len(delta.CacheTokensDetails) > 0 {
		into.CacheTokensDetails = append([]modalityTokenCount(nil), delta.CacheTokensDetails...)
	}
	if strings.TrimSpace(delta.ServiceTier) != "" {
		into.ServiceTier = delta.ServiceTier
	}
	return into
}
