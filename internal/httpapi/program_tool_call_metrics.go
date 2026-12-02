package httpapi

import (
	"context"
	"encoding/json"
	"regexp"
	"time"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/observability/metrics"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

// WithProgramToolCallMetrics measures code-mode tool calls served by this API.
func WithProgramToolCallMetrics(set *metrics.Set) Option {
	return func(s *Server) { s.programToolMetricSet = set }
}

const programToolResultReadTimeout = 5 * time.Second

var programToolErrorCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// programToolMetricName names a tool for metric labels: a built-in tool by its name, and other
// tools, whose names come from agent configuration, by their kind.
func programToolMetricName(name string) string {
	switch {
	case toolcatalog.IsMCPRuntimeToolName(name):
		return "mcp"
	case toolcatalog.UsesIntegrationToolNamespace(name):
		return "integration"
	}
	if catalog, err := toolcatalog.Default(); err == nil {
		if _, ok := catalog.Lookup(name); ok {
			return name
		}
	}
	return "other"
}

func programToolPhaseName(phase executionstore.ProgramToolCallPhase) string {
	switch phase {
	case executionstore.ProgramToolCallPhaseAuthorize:
		return "authorize"
	case executionstore.ProgramToolCallPhaseExecute:
		return "execute"
	}
	return "unknown"
}

func (s *Server) recordProgramToolOffer(
	ctx context.Context, authority executionstore.DaemonRuntimeAuthority, offer daemonprotocol.ToolCallOffer,
	answer string, ref executionstore.ProgramToolCallRef, err error,
) {
	s.programToolMetrics.RecordOffer(programToolMetricName(offer.Name), answer)
	logent.ProgramToolCallOffer(logpkg.WithLogger(context.WithoutCancel(ctx), s.log), authority.OrgID,
		authority.MachineID, offer.ProcessID, offer.Name, answer, ref, err)
}

// finishProgramToolExecution records what one claimed phase left the call as. A phase that kept
// its claim to the end reads the call back, since the tool's outcome is saved by its handler.
func (s *Server) finishProgramToolExecution(
	ctx context.Context, claim executionstore.ProgramToolCallClaim, phase string, started time.Time,
	runErr error, lost, interrupted bool,
) {
	result := "error"
	var record executionstore.ToolCallRecord
	var errorCode string
	switch {
	case lost:
		result = "claim_lost"
	case interrupted:
		result = "interrupted"
	case runErr != nil:
	default:
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), programToolResultReadTimeout)
		saved, found, err := s.store.Execution().GetProgramToolCall(
			readCtx, claim.ProjectID, claim.AgentID, claim.ProcessID, claim.ID)
		cancel()
		if err != nil || !found {
			runErr = err
			break
		}
		record = saved.ToolCallRecord
		result, errorCode = programToolExecutionResult(record)
		if record.State == executionstore.ToolCallStateCompleted && record.CompletedAt != nil {
			s.programToolMetrics.RecordCallCompleted(record.Type, string(record.Outcome),
				record.CompletedAt.Sub(record.CreatedAt))
		}
	}
	s.programToolMetrics.RecordExecution(programToolMetricName(claim.Name), claim.Type, phase, result,
		s.timer.Since(started))
	logent.ProgramToolCallExecutionResult(ctx, result, record, errorCode, runErr)
}

// programToolExecutionResult names the call's state after a phase: its outcome once completed,
// with outcome_unknown split out of failed because it covers timeouts and interrupted calls,
// or what it is waiting for next.
func programToolExecutionResult(record executionstore.ToolCallRecord) (result, errorCode string) {
	switch record.State {
	case executionstore.ToolCallStateCompleted:
		if record.Outcome != executionstore.ToolResultOutcomeSucceeded {
			errorCode = programToolErrorCode(record.ResultContentParts)
		}
		if record.Outcome == executionstore.ToolResultOutcomeFailed && errorCode == "outcome_unknown" {
			return errorCode, errorCode
		}
		return string(record.Outcome), errorCode
	case executionstore.ToolCallStateAwaitingPermission:
		return "awaiting_approval", ""
	case executionstore.ToolCallStateReady:
		if record.Type == toolcatalog.ToolTypeCustom {
			return "awaiting_result", ""
		}
		return "requeued", ""
	case executionstore.ToolCallStateAwaitingAuthorization:
		return "requeued", ""
	case executionstore.ToolCallStateRunning, executionstore.ToolCallStateWaiting:
	}
	return string(record.State), ""
}

// programToolErrorCode reads the error_code Omnara puts in a failed result's structured content.
func programToolErrorCode(parts json.RawMessage) string {
	if len(parts) == 0 {
		return ""
	}
	content, err := programToolCallContent(parts)
	if err != nil || len(content) == 0 || content[0].Type != daemonprotocol.ProgramToolCallContentStructuredData {
		return ""
	}
	var failure struct {
		ErrorCode string `json:"error_code"`
	}
	if json.Unmarshal(content[0].Value, &failure) != nil || !programToolErrorCodePattern.MatchString(failure.ErrorCode) {
		return ""
	}
	return failure.ErrorCode
}
