package compaction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	agentevents "github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

func compactionSourceAdjustmentError(
	events []executionstore.CompactionSourceEventRecord,
	witnessEvents []executionstore.CompactionSourceEventRecord,
	groups []executionstore.CompactionAtomicGroupRecord,
	plannedEnd int64,
) error {
	safeEnds := safeCompactionSourceEndsWithWitness(
		events,
		witnessEvents,
		atomicGroupsFromRecords(groups),
	)
	if len(safeEnds) == 0 || safeEnds[len(safeEnds)-1] < plannedEnd {
		return model.ProviderError{
			Kind:    model.ErrorKindInvalidRequest,
			Source:  "compaction",
			Code:    "compaction_source_boundary_adjustment",
			Message: "The planned compaction source does not end at a safe model-visible boundary.",
		}
	}
	return model.ProviderError{
		Kind:    model.ErrorKindContextWindow,
		Source:  "compaction",
		Code:    "compaction_source_over_budget",
		Message: "The planned compaction source exceeds the configured input budget.",
	}
}

func (r Runner) loadClosedEventRange(
	ctx context.Context,
	plan Plan,
) ([]executionstore.CompactionSourceEventRecord, error) {
	events, err := r.loadEventsThrough(ctx, plan, plan.EventSequenceStart-1, plan.EventSequenceEnd)
	if err != nil {
		return nil, err
	}
	return closedEventRange(plan.EventSequenceStart, plan.EventSequenceEnd, events)
}

// loadEventsThrough loads the compaction source events after afterSequence
// through endSequence.
func (r Runner) loadEventsThrough(
	ctx context.Context,
	plan Plan,
	afterSequence, endSequence int64,
) ([]executionstore.CompactionSourceEventRecord, error) {
	after := afterSequence
	out := make([]executionstore.CompactionSourceEventRecord, 0, max(endSequence-afterSequence, 0))
	for after < endSequence {
		pageLimit := int32(min(500, endSequence-after))
		page, err := r.Store.ListCompactionSourceEvents(ctx, plan.ProjectID, plan.AgentID, after, pageLimit)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		for _, event := range page {
			if event.Sequence > endSequence {
				after = endSequence
				break
			}
			out = append(out, event)
			after = event.Sequence
		}
		if int32(len(page)) < pageLimit {
			break
		}
	}
	return out, nil
}

// closedEventRange returns the events in start..end from parts, which must
// hold every sequence in that range exactly once.
func closedEventRange(
	start, end int64,
	parts ...[]executionstore.CompactionSourceEventRecord,
) ([]executionstore.CompactionSourceEventRecord, error) {
	out := make([]executionstore.CompactionSourceEventRecord, 0, end-start+1)
	for _, part := range parts {
		for _, event := range part {
			if event.Sequence >= start && event.Sequence <= end {
				out = append(out, event)
			}
		}
	}
	want := end - start + 1
	if int64(len(out)) != want {
		return nil, fmt.Errorf("compaction source range %d..%d is not closed", start, end)
	}
	for index, event := range out {
		wantSequence := start + int64(index)
		if event.Sequence != wantSequence {
			return nil, fmt.Errorf("compaction source range missing event sequence %d", wantSequence)
		}
	}
	return out, nil
}

func (r Runner) openingEventsRequireVerbatimRetention(
	ctx context.Context,
	input RunInput,
	prefetched *PrefetchedContext,
) (bool, error) {
	if prefetched != nil && input.OpeningEventSequence >= prefetched.EventSequenceStart-1 {
		// The prefetched events cover every event after the opening sequence
		// through the frontier.
		return OpeningEventsRequireVerbatimRetention(prefetched.SourceEvents, input.OpeningEventSequence), nil
	}
	after := input.OpeningEventSequence
	for after < input.Plan.InputEventSequence {
		page, err := r.Store.ListCompactionSourceEvents(
			ctx,
			input.Plan.ProjectID,
			input.Plan.AgentID,
			after,
			500,
		)
		if err != nil {
			return false, err
		}
		if len(page) == 0 {
			break
		}
		for _, event := range page {
			if event.Sequence > input.Plan.InputEventSequence {
				return true, nil
			}
			after = event.Sequence
			if event.Kind == string(agentevents.KindModelOutput) {
				return false, nil
			}
		}
		if len(page) < 500 {
			break
		}
	}
	return true, nil
}

type preparedCompactionRequest struct {
	prepared       model.PreparedRequest
	sourceEnd      int64
	sourceText     string
	omissionNotice string
}

func largestFittingCompactionRequest(
	ctx context.Context,
	input RunInput,
	priorSummary string,
	events []executionstore.CompactionSourceEventRecord,
	witnessEvents []executionstore.CompactionSourceEventRecord,
	groups []executionstore.CompactionAtomicGroupRecord,
	client model.Client,
	policy model.RequestPolicy,
	errorSource string,
	sourceExcerptReductionCount int,
) (preparedCompactionRequest, error) {
	excerptBytes, err := sourceExcerptLimit(input, events, sourceExcerptReductionCount)
	if err != nil {
		return preparedCompactionRequest{}, err
	}
	candidates := safeCompactionSourceEndsWithWitness(
		events,
		witnessEvents,
		atomicGroupsFromRecords(groups),
	)
	if len(candidates) == 0 {
		return preparedCompactionRequest{}, nil
	}
	prepareCandidate := func(end int64, policy model.RequestPolicy) (preparedCompactionRequest, error) {
		count := int(end-input.Plan.EventSequenceStart) + 1
		if count <= 0 || count > len(events) {
			return preparedCompactionRequest{}, errors.New("compaction source candidates do not match loaded events")
		}
		source, err := renderCompactionSource(input, events[:count], excerptBytes)
		if err != nil {
			return preparedCompactionRequest{}, err
		}
		bundle, err := compactionRequestBundle(input, priorSummary, source.sourceText)
		if err != nil {
			return preparedCompactionRequest{}, err
		}
		prepared, err := model.PrepareForSend(
			ctx,
			client,
			model.PrepareForSendInput{
				Context:                    bundle,
				Policy:                     policy,
				ReserveFullOutputAllowance: true,
				ErrorSource:                errorSource,
			},
		)
		if err != nil {
			return preparedCompactionRequest{}, err
		}
		return preparedCompactionRequest{
			prepared:       prepared,
			sourceEnd:      end,
			sourceText:     source.sourceText,
			omissionNotice: source.omissionNotice,
		}, nil
	}
	var bestRequest preparedCompactionRequest
	low, high := 0, len(candidates)-1
	for low <= high {
		mid := low + (high-low)/2
		candidate, err := prepareCandidate(candidates[mid], policy)
		if err != nil {
			return preparedCompactionRequest{}, err
		}
		if candidate.prepared.InputBudget.OverBudget() {
			high = mid - 1
			continue
		}
		bestRequest = candidate
		low = mid + 1
	}

	targets := []int64{candidates[0]}
	if turns := completeTurnSourceEnds(events, witnessEvents, candidates); len(turns) > 0 && turns[0] != targets[0] {
		targets = []int64{turns[0], targets[0]}
	}
	limits, err := model.OutputTokenLimitsForClient(client, errorSource)
	if err != nil {
		return preparedCompactionRequest{}, err
	}
	for _, end := range targets {
		if end <= bestRequest.sourceEnd {
			continue
		}
		candidate, err := prepareCandidate(end, policy)
		if err != nil {
			return preparedCompactionRequest{}, err
		}
		if candidate.prepared.InputBudget.OverBudget() {
			fittedPolicy := policy
			budget := candidate.prepared.InputBudget
			fittedPolicy.MaxOutputTokens -= budget.EstimatedInputTokens - budget.UsableInputTokens
			if fittedPolicy.MaxOutputTokens < max(1, limits.Minimum) {
				continue
			}
			candidate, err = prepareCandidate(end, fittedPolicy)
			if err != nil {
				return preparedCompactionRequest{}, err
			}
		}
		if candidate.prepared.InputBudget.Fits() {
			return candidate, nil
		}
	}
	if bestRequest.sourceEnd > 0 {
		return bestRequest, nil
	}
	// An estimate alone cannot establish that the smallest safe source is unusable.
	return prepareCandidate(candidates[0], policy)
}

func compactionRequestBundle(
	input RunInput,
	priorSummary, sourceText string,
) (modelcontext.Bundle, error) {
	bundle, err := compactionBundle(input, priorSummary, sourceText)
	if err != nil {
		return modelcontext.Bundle{}, err
	}
	if err := (modelcontext.ProjectionNormalizer{}).Normalize(bundle); err != nil {
		return modelcontext.Bundle{}, fmt.Errorf("normalize compaction model context: %w", err)
	}
	return bundle, nil
}

func (r Runner) nextSmallerSourceEnd(
	ctx context.Context, plan Plan, prefetched *PrefetchedContext,
) (int64, error) {
	window, err := r.loadCompactionBoundaryWindow(ctx, plan, prefetched)
	if err != nil {
		return 0, err
	}
	return nextSmallerSourceEndFromWindow(plan, window)
}

func nextSmallerSourceEndFromWindow(plan Plan, window compactionBoundaryWindow) (int64, error) {
	events := window.sourceEvents
	candidates := safeCompactionSourceEndsWithWitness(
		events,
		window.witnessEvents,
		atomicGroupsFromRecords(window.atomicGroups),
	)
	if len(candidates) == 0 {
		return 0, nil
	}
	if candidates[len(candidates)-1] == plan.EventSequenceEnd {
		candidates = candidates[:len(candidates)-1]
		if len(candidates) == 0 {
			return 0, nil
		}
	}
	prefixBytes := make([]int, len(events))
	totalBytes := 0
	for index := range events {
		rendered, err := renderEventSource(events[index : index+1])
		if err != nil {
			return 0, err
		}
		totalBytes += len(rendered)
		prefixBytes[index] = totalBytes
	}
	targetBytes := totalBytes / 2
	completeTurnEnds := completeTurnSourceEnds(events, window.witnessEvents, candidates)
	before, after := boundariesAroundTarget(completeTurnEnds, func(end int64) bool {
		count := int(end-plan.EventSequenceStart) + 1
		return prefixBytes[count-1] <= targetBytes
	})
	if before > 0 {
		return before, nil
	}
	if after > 0 {
		return after, nil
	}
	chosen := candidates[0]
	for _, candidate := range candidates {
		count := int(candidate-plan.EventSequenceStart) + 1
		if prefixBytes[count-1] > targetBytes {
			break
		}
		chosen = candidate
	}
	return chosen, nil
}

type compactionBoundaryWindow struct {
	sourceEvents  []executionstore.CompactionSourceEventRecord
	witnessEvents []executionstore.CompactionSourceEventRecord
	atomicGroups  []executionstore.CompactionAtomicGroupRecord
}

func (r Runner) loadCompactionBoundaryWindow(
	ctx context.Context,
	plan Plan,
	prefetched *PrefetchedContext,
) (compactionBoundaryWindow, error) {
	var sourceEvents []executionstore.CompactionSourceEventRecord
	var err error
	if prefetched != nil {
		sourceEvents, err = closedEventRange(plan.EventSequenceStart, plan.EventSequenceEnd, prefetched.SourceEvents)
	} else {
		sourceEvents, err = r.loadClosedEventRange(ctx, plan)
	}
	if err != nil {
		return compactionBoundaryWindow{}, err
	}
	witnessEvents := sourceEvents
	if plan.EventSequenceEnd < plan.InputEventSequence &&
		compactionSourceNeedsLaterModelWitness(sourceEvents) {
		if prefetched != nil {
			witnessEvents, err = closedEventRange(
				plan.EventSequenceStart, plan.InputEventSequence, prefetched.SourceEvents,
			)
		} else {
			// The source range is already loaded; only the later witness
			// events remain.
			var tail []executionstore.CompactionSourceEventRecord
			tail, err = r.loadEventsThrough(ctx, plan, plan.EventSequenceEnd, plan.InputEventSequence)
			if err == nil {
				witnessEvents, err = closedEventRange(
					plan.EventSequenceStart, plan.InputEventSequence, sourceEvents, tail,
				)
			}
		}
		if err != nil {
			return compactionBoundaryWindow{}, err
		}
	}
	var atomicGroups []executionstore.CompactionAtomicGroupRecord
	if prefetched != nil && plan.EventSequenceEnd == plan.InputEventSequence {
		// The planner loaded the groups through the frontier, which is this
		// plan's source end.
		atomicGroups = prefetched.AtomicGroups
	} else {
		atomicGroups, err = r.Store.ListCompactionAtomicGroups(
			ctx,
			plan.ProjectID,
			plan.AgentID,
			plan.EventSequenceStart-1,
			plan.EventSequenceEnd,
		)
		if err != nil {
			return compactionBoundaryWindow{}, err
		}
	}
	return compactionBoundaryWindow{
		sourceEvents:  sourceEvents,
		witnessEvents: witnessEvents,
		atomicGroups:  atomicGroups,
	}, nil
}

func compactionSourceNeedsLaterModelWitness(
	events []executionstore.CompactionSourceEventRecord,
) bool {
	latestModelOutputByTurn := make(map[uuid.UUID]int64)
	for _, event := range events {
		if event.Kind == string(agentevents.KindModelOutput) {
			latestModelOutputByTurn[event.TurnID] = event.Sequence
		}
	}
	for _, event := range events {
		if event.Kind == string(agentevents.KindAgentInput) &&
			compactionEventHasModelSemantics(event) &&
			latestModelOutputByTurn[event.TurnID] <= event.Sequence {
			return true
		}
	}
	return false
}

func compactionBundle(input RunInput, priorSummary, sourceText string) (modelcontext.Bundle, error) {
	prompt := SummaryPrompt(priorSummary, sourceText)
	content, err := marshalJSON([]map[string]string{{"type": "text", "text": prompt}})
	if err != nil {
		return modelcontext.Bundle{}, err
	}
	return modelcontext.Bundle{
		ProjectID:          input.Plan.ProjectID,
		AgentID:            input.Plan.AgentID,
		TurnID:             input.TurnID,
		OpeningInputIDs:    input.OpeningInputIDs,
		InputEventSequence: input.Plan.InputEventSequence,
		SafetyIdentifier:   input.SafetyIdentifier,
		SystemPrompt: "You compact a closed Omnara event prefix into a cumulative continuation checkpoint. " +
			"Return only the requested concise summary and never call tools.",
		Messages: []modelcontext.Message{{
			ID:       fmt.Sprintf("compaction_source_%d_%d", input.Plan.EventSequenceStart, input.Plan.EventSequenceEnd),
			Role:     modelprotocol.RoleUser,
			Sequence: input.Plan.EventSequenceEnd,
			Content:  content,
		}},
	}, nil
}

func renderEventSource(events []executionstore.CompactionSourceEventRecord) (string, error) {
	return renderEventSourceWithExcerpt(events, nil)
}

func renderEventSourceWithExcerpt(
	events []executionstore.CompactionSourceEventRecord,
	excerptBytes *int,
) (string, error) {
	text, _, err := renderEventSourceProjection(events, excerptBytes)
	return text, err
}

func renderEventSourceProjection(
	events []executionstore.CompactionSourceEventRecord,
	excerptBytes *int,
) (string, bool, error) {
	const completedToolOutputProjectionBytes = 32_768
	reducer := modelcontext.ToolOutputReducer{PreviewBytes: completedToolOutputProjectionBytes}
	var builder strings.Builder
	omitted := false
	for _, event := range events {
		if !compactionEventHasModelSemantics(event) {
			continue
		}
		label := event.Kind
		if event.InputKind != "" {
			label += "." + event.InputKind
		}
		fmt.Fprintf(&builder, "Event %d (%s) at %s\n", event.Sequence, label, event.CreatedAt.UTC().Format(time.RFC3339Nano))
		if excerptBytes != nil {
			fmt.Fprintf(&builder, "Stored event ID: %s\n", event.ID)
			var identities []struct {
				Type   string `json:"type"`
				Name   string `json:"name"`
				CallID string `json:"provider_call_id"`
			}
			if err := json.Unmarshal(event.ContentParts, &identities); err == nil {
				for _, part := range identities {
					if part.Type == "tool_call" {
						fmt.Fprintf(&builder, "Tool call identity: %s call_id=%s\n", part.Name, part.CallID)
					}
				}
			}
		}
		if event.ToolName != "" {
			fmt.Fprintf(&builder, "Tool: %s call_id=%s", event.ToolName, event.ProviderCallID)
			if event.ToolOutcome != "" {
				fmt.Fprintf(&builder, " outcome=%s", event.ToolOutcome)
			}
			builder.WriteString("\n")
		}
		parts := event.ContentParts
		if event.ToolName != "" {
			reduced, err := reducer.Reduce(parts)
			if err != nil {
				return "", false, fmt.Errorf("reduce tool output for event %d: %w", event.Sequence, err)
			}
			parts = reduced
		}
		if content := renderContentParts(parts); content != "" {
			if excerptBytes != nil {
				omitted = omitted || len(content) > *excerptBytes
				content = excerptClosedEvent(content, *excerptBytes)
			}
			builder.WriteString(content)
			if !strings.HasSuffix(content, "\n") {
				builder.WriteString("\n")
			}
		}
	}
	return builder.String(), omitted, nil
}

func renderContentParts(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var parts []map[string]any
	if err := json.Unmarshal(raw, &parts); err != nil {
		return strings.TrimSpace(string(raw))
	}
	var builder strings.Builder
	for _, part := range parts {
		switch part["type"] {
		case "text", "error":
			if text, ok := part["text"].(string); ok && strings.TrimSpace(text) != "" {
				label := "Text: "
				if part["type"] == "error" {
					label = "Error: "
				}
				builder.WriteString(label)
				builder.WriteString(strings.TrimSpace(text))
				builder.WriteString("\n")
			}
		case "reasoning":
			// Hidden reasoning is excluded from summaries.
		case "tool_call":
			builder.WriteString("Tool call: ")
			if name, ok := part["name"].(string); ok {
				builder.WriteString(name)
			}
			if toolInput, ok := part["input"]; ok {
				builder.WriteString(" input=")
				builder.WriteString(compactJSONValue(toolInput))
			}
			builder.WriteString("\n")
		case "media_ref":
			builder.WriteString("Artifact: ")
			if id, ok := part["artifact_id"].(string); ok {
				part["path"] = toolcatalog.ArtifactVFSRoot + "/" + modelcontext.ArtifactPublicID(id)
				delete(part, "artifact_id")
			}
			builder.WriteString(compactJSONValue(part))
			builder.WriteString("\n")
		case "structured_data":
			if value, ok := part["value"]; ok {
				builder.WriteString("Structured data: ")
				builder.WriteString(compactJSONValue(value))
				builder.WriteString("\n")
			}
		default:
			builder.WriteString("Content: ")
			builder.WriteString(compactJSONValue(part))
			builder.WriteString("\n")
		}
	}
	return strings.TrimRight(builder.String(), "\n")
}

func compactJSONValue(value any) string {
	body, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(body)
}

func estimateTokens(value string) int {
	if value == "" {
		return 0
	}
	return len(value)/4 + 1
}
