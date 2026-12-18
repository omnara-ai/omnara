package agentexecution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprice"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type ModelEvidence struct {
	APIFormat        modelprotocol.APIFormat
	APIVariant       modelprotocol.APIVariant
	BaseURL          string
	RequestID        string
	ResponseID       string
	InputFingerprint string
	ServedModel      string
	Usage            modelenvelope.Usage
	Cost             modelenvelope.ProviderReportedCostUSD
	Metadata         modelenvelope.ProviderMetadata
}

type ModelFailure struct {
	ContextID     uuid.UUID
	RuntimeLockID uuid.UUID
	Recovery      RecoveryKind
	RetryDelay    time.Duration
	ErrorKind     modelprotocol.ErrorKind
	ErrorCode     string
	ErrorMessage  string
	ErrorDetails  json.RawMessage
	ServedModel   string
	Evidence      ModelEvidence
}

func normalizedUsage(usage modelenvelope.Usage) modelenvelope.Usage {
	usage = modelenvelope.NormalizeUsage(usage)
	for _, n := range []modelenvelope.ReportedCount{usage.InputTokens,
		usage.UncachedInputTokens,
		usage.CacheReadTokens,
		usage.CacheWriteTokens,
		usage.OutputTokens,
		usage.ReasoningTokens} {
		if n.Count > math.MaxInt32 {
			return modelenvelope.Usage{}
		}
	}
	return usage
}

func tokenCount(n modelenvelope.ReportedCount) *int32 {
	if !n.Reported {
		return nil
	}
	value := int32(n.Count)
	return &value
}

func evidenceParams(e ModelEvidence) (executiondb.FinishExecutionAttemptParams, error) {
	if err := modelenvelope.ValidateProviderReportedCostUSD(e.Cost); err != nil {
		return executiondb.FinishExecutionAttemptParams{}, err
	}
	if (e.APIFormat == "") != (e.APIVariant == "") ||
		e.APIFormat == "" &&
			(e.RequestID != "" || e.ResponseID != "" || e.Cost != "" || e.Usage != (modelenvelope.Usage{})) {
		return executiondb.FinishExecutionAttemptParams{}, errors.New(
			"provider evidence requires API identity",
		)
	}
	metadata, err := json.Marshal(e.Metadata)
	if err != nil {
		return executiondb.FinishExecutionAttemptParams{}, err
	}
	usage := normalizedUsage(e.Usage)
	return executiondb.FinishExecutionAttemptParams{
		ApiFormat:        string(e.APIFormat),
		ApiVariant:       string(e.APIVariant),
		RequestID:        e.RequestID,
		ResponseID:       e.ResponseID,
		InputFingerprint: storeutil.TextFromEmpty(e.InputFingerprint),
		InputTokens:      tokenCount(usage.InputTokens),
		UncachedTokens:   tokenCount(usage.UncachedInputTokens),
		CacheReadTokens: tokenCount(
			usage.CacheReadTokens,
		),
		CacheWriteTokens: tokenCount(usage.CacheWriteTokens),
		OutputTokens:     tokenCount(usage.OutputTokens),
		ReasoningTokens:  tokenCount(usage.ReasoningTokens),
		Cost:             storeutil.TextFromEmpty(string(e.Cost)),
		ProviderMetadata: metadata,
		ErrorDetails:     json.RawMessage(`{}`),
	}, nil
}

func (h *Handle) finishAttempt(
	ctx context.Context,
	m *executionMutation,
	row executiondb.ReadExecutionAttemptRow,
	state ContextState,
	failure ModelFailure,
	evidence ModelEvidence,
) (bool, error) {
	args, pending, err := h.finishParams(ctx, row, state, failure, evidence)
	if !pending || err != nil {
		return false, err
	}
	p := newPipeline(h.unit.DB())
	h.queueFinish(ctx, p, m, args)
	if err := p.send(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// finishParams prepares finishing a model attempt. It reports false when the
// attempt already finished in the requested state.
func (h *Handle) finishParams(
	ctx context.Context,
	row executiondb.ReadExecutionAttemptRow,
	state ContextState,
	failure ModelFailure,
	evidence ModelEvidence,
) (executiondb.FinishExecutionAttemptParams, bool, error) {
	var none executiondb.FinishExecutionAttemptParams
	if row.RuntimeLockID != failure.RuntimeLockID {
		return none, false, storeerr.ErrRuntimeLockInactive
	}
	if row.State != "started" {
		if row.State != string(state) || storeutil.ValueOrZero(row.RecoveryKind) != string(failure.Recovery) {
			return none, false, storeerr.ErrIdempotencyConflict
		}
		return none, false, nil
	}
	if state == ContextFailed && evidence.APIVariant == modelprotocol.APIVariantOpenRouter &&
		evidence.Usage.Incomplete && evidence.Cost == "" && (row.ProviderResponseID != "" || evidence.ResponseID != "") {
		evidence.Usage = modelenvelope.Usage{}
	}
	args, err := evidenceParams(evidence)
	if err != nil {
		return none, false, err
	}
	args.EffectiveCost, args.EffectiveCostKind = h.costColumns(ctx, row, evidence)
	details, err := objectJSON(failure.ErrorDetails)
	if err != nil {
		return none, false, err
	}
	if failure.Recovery == RecoveryRetry {
		count, err := dbsqlc.New(h.unit.DB()).CountModelCallRetries(ctx, dbsqlc.CountModelCallRetriesParams{
			ProjectID: h.route.ProjectID, AgentID: h.route.AgentID, ModelCallContextID: row.ID,
		})
		if err != nil {
			return none, false, err
		}
		if count >= executionpolicy.MaxModelCallRetriesPerOperation || failure.RetryDelay < 0 {
			return none, false, storeerr.ErrStateTransitionConflict
		}
		delay := failure.RetryDelay.Microseconds()
		args.RetryMicroseconds = &delay
	}
	args.State = string(state)
	args.Recovery = storeutil.TextFromEmpty(string(failure.Recovery))
	args.ErrorKind = string(failure.ErrorKind)
	args.ErrorCode = failure.ErrorCode
	args.ErrorMessage = failure.ErrorMessage
	args.ErrorDetails = details
	args.AgentID = h.route.AgentID
	args.ID = row.ID
	args.RuntimeID = failure.RuntimeLockID
	return args, true, nil
}

// queueFinish queues finishing a model attempt prepared by finishParams.
func (h *Handle) queueFinish(
	ctx context.Context, p *pipeline, m *executionMutation, args executiondb.FinishExecutionAttemptParams,
) {
	queueRows(p, executiondb.New().FinishExecutionAttempt(ctx, p, []executiondb.FinishExecutionAttemptParams{args}),
		func(_ int, n int64) error {
			if n != 1 {
				return storeerr.ErrRuntimeLockInactive
			}
			m.changed()
			return nil
		})
}

func (h *Handle) RecordRecoveredUsage(ctx context.Context, contextID uuid.UUID, evidence ModelEvidence) (bool, error) {
	if _, err := h.Route(); err != nil {
		return false, err
	}
	if evidence.ResponseID == "" || evidence.Cost == "" {
		return false, errors.New("recovered model call usage requires a provider response ID and a cost")
	}
	usage := normalizedUsage(evidence.Usage)
	if err := modelenvelope.ValidateProviderReportedCostUSD(evidence.Cost); err != nil {
		return false, err
	}
	q := executiondb.New()
	row, err := q.ReadExecutionAttempt(ctx, h.unit.DB(), executiondb.ReadExecutionAttemptParams{
		AgentID: h.route.AgentID, ID: contextID,
	})
	if err != nil {
		return false, err
	}
	evidence.APIFormat = modelprotocol.APIFormat(row.ApiFormat)
	evidence.APIVariant = modelprotocol.APIVariant(row.ApiVariant)
	effectiveCost, effectiveCostKind := h.costColumns(ctx, row, evidence)
	n, err := q.WriteExecutionRecoveredUsage(ctx, h.unit.DB(), executiondb.WriteExecutionRecoveredUsageParams{
		Cost:              storeutil.TextFromEmpty(string(evidence.Cost)),
		InputTokens:       tokenCount(usage.InputTokens),
		UncachedTokens:    tokenCount(usage.UncachedInputTokens),
		CacheReadTokens:   tokenCount(usage.CacheReadTokens),
		CacheWriteTokens:  tokenCount(usage.CacheWriteTokens),
		OutputTokens:      tokenCount(usage.OutputTokens),
		ReasoningTokens:   tokenCount(usage.ReasoningTokens),
		EffectiveCost:     effectiveCost,
		EffectiveCostKind: effectiveCostKind,
		AgentID:           h.route.AgentID,
		ID:                contextID,
		ResponseID:        evidence.ResponseID,
	})
	return n > 0, err
}

func (h *Handle) costColumns(
	ctx context.Context,
	row executiondb.ReadExecutionAttemptRow,
	evidence ModelEvidence,
) (*string, *string) {
	cost, kind := modelprice.EffectiveCost(ctx, h.unit.cell.costEstimator, row.Pricing, evidence.Cost, modelprice.Input{
		BaseURL:         evidence.BaseURL,
		APIFormat:       evidence.APIFormat,
		APIVariant:      evidence.APIVariant,
		ConfiguredModel: row.ProviderModelSlug,
		ServedModel:     evidence.ServedModel,
		Usage:           normalizedUsage(evidence.Usage),
		Metadata:        evidence.Metadata,
		CreatedAt:       row.CreatedAt,
	})
	return storeutil.TextFromEmpty(string(cost)), storeutil.TextFromEmpty(kind)
}

func (h *Handle) FailModel(ctx context.Context, input ModelFailure) (bool, error) {
	return executeCommand(ctx, h, func(m *executionMutation) (bool, error) {
		if input.ErrorKind == "" || input.ErrorMessage == "" ||
			input.Recovery != RecoveryRetry && input.Recovery != RecoveryNone {
			return false, errors.New("model failure requires error and retry or terminal disposition")
		}
		if err := h.FenceRuntime(ctx, input.RuntimeLockID); err != nil {
			return false, err
		}
		if input.Recovery == RecoveryNone {
			return h.terminalFailure(ctx, m, input)
		}
		row, err := executiondb.New().
			ReadExecutionAttempt(ctx,
				h.unit.DB(),
				executiondb.ReadExecutionAttemptParams{AgentID: h.route.AgentID,
					ID: input.ContextID})
		if err != nil {
			return false, err
		}
		return h.finishAttempt(ctx, m, row, ContextFailed, input, input.Evidence)
	})
}

func (h *Handle) terminalFailure(
	ctx context.Context,
	m *executionMutation,
	input ModelFailure,
) (bool, error) {
	q := executiondb.New()
	row, err := q.ReadExecutionAttempt(
		ctx,
		h.unit.DB(),
		executiondb.ReadExecutionAttemptParams{AgentID: h.route.AgentID, ID: input.ContextID},
	)
	if err != nil {
		return false, err
	}
	snapshot, err := h.LoadExecution(ctx)
	if err != nil {
		return false, err
	}
	changed, err := h.finishAttempt(ctx, m, row, ContextFailed, input, input.Evidence)
	if err != nil {
		return false, err
	}
	return h.publishTerminalFailure(ctx, m, input, row, snapshot, changed)
}

func (h *Handle) publishTerminalFailure(ctx context.Context, m *executionMutation, input ModelFailure,
	row executiondb.ReadExecutionAttemptRow, snapshot ExecutionSnapshot, changed bool) (bool, error) {
	q := executiondb.New()
	if !changed {
		return false, nil
	}
	text := input.ErrorMessage
	if input.ErrorKind == modelprotocol.ErrorKindBillingAccount {
		provider, err := q.ReadExecutionModelProvider(ctx, h.unit.DB(), executiondb.ReadExecutionModelProviderParams{
			AgentID: h.route.AgentID, ID: input.ContextID})
		if err != nil {
			return false, err
		}
		text = fmt.Sprintf("Model provider %q returned a billing error: %s", provider.Name, input.ErrorMessage)
		if provider.OmnaraCredits {
			text = storeerr.InsufficientOmnaraCreditsMessage
		}
	}
	parts := []Content{{Kind: "error", Text: text}}
	output, err := q.CreateExecutionOutput(ctx, h.unit.DB(), executiondb.CreateExecutionOutputParams{
		AgentID: h.route.AgentID, ContextID: input.ContextID, StopReason: "error", ServedModel: input.ServedModel})
	if err != nil {
		return false, err
	}
	event, err := h.appendEvent(ctx, row.TurnID, "model_output", uuid.Nil, output.ID, uuid.Nil, false)
	if err != nil {
		return false, err
	}
	if err = h.writeContent(ctx, "model_output", output.ID, parts); err != nil {
		return false, err
	}
	if err = h.advanceTurn(ctx, event, true); err != nil {
		return false, err
	}
	sourceContext := attemptRecord(row).Context
	sourceContext.State = ContextFailed
	sourceContext.Recovery = RecoveryNone
	finished, err := applyAcceptedOutput(m,
		snapshot,
		sourceContext,
		output.ID,
		event,
		false,
		false)
	if err != nil {
		return false, err
	}
	if finished {
		h.exportTurn(event.TurnID)
	}
	if err = h.parentEffect(ctx,
		"failed",
		text,
		"model_output:"+output.ID.String(),
		uuid.Nil,
		output.ID); err != nil {
		return false, err
	}
	return true, nil
}
