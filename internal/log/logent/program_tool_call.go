package logent

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	log "github.com/omnara-ai/omnara/observability/wideevent"
)

// ProgramToolCallOffer logs how the API answered a daemon's offer of a tool call that a
// command made through omnarad call. The tool's input is never logged.
func ProgramToolCallOffer(
	ctx context.Context, orgID, machineID uuid.UUID, processID, name, result string, ref executionstore.ProgramToolCallRef,
	err error,
) {
	fields := log.Fields{
		"org.id":                   orgID,
		"machine.id":               machineID,
		"process.id":               processID,
		"tool_call.name":           name,
		"tool_call.caller":         "program",
		"program_tool_call.result": result,
	}
	if ref.ToolCallID != uuid.Nil {
		fields["project.id"] = ref.ProjectID
		fields["agent.id"] = ref.AgentID
		fields["tool_call.id"] = ref.ToolCallID
	}
	event := log.NewEvent(ctx, "program_tool_call.offer", fields)
	switch result {
	case "created", "resumed", "listed":
		event.Level(log.DebugLevel)
	case "machine_limit", "server_limit", "agent_limit", "shutting_down":
		event.Level(log.WarnLevel)
	case "storage_error":
		event.Level(log.ErrorLevel)
	default:
		// Other rejections answer the command's request, not an Omnara failure.
		event.Level(log.InfoLevel)
	}
	event.Error(err)
	event.Done(ctx)
}

// ProgramToolCallExecution opens the event for one claimed phase of a program tool call.
func ProgramToolCallExecution(
	ctx context.Context, claim executionstore.ProgramToolCallClaim, phase string, startDelay time.Duration,
) (context.Context, *log.Event) {
	fields := log.Fields{
		"project.id":              claim.ProjectID,
		"agent.id":                claim.AgentID,
		"process.tool_call_id":    claim.ParentToolCallID,
		"tool_call.id":            claim.ID,
		"tool_call.name":          claim.Name,
		"tool_call.type":          claim.Type,
		"tool_call.caller":        "program",
		"program_tool_call.phase": phase,
		"program_tool_call.claim": claim.ClaimID,
		"tool_call.created_at":    claim.CreatedAt,
	}
	if startDelay > 0 {
		fields["program_tool_call.start_delay_seconds"] = startDelay.Seconds()
	}
	event := log.NewEvent(ctx, "program_tool_call.execution", fields)
	return log.WithEvent(ctx, event), event
}

// ProgramToolCallExecutionResult records the call's state after the phase. result is the
// metric result: the call's outcome once completed, or what it waits for next.
func ProgramToolCallExecutionResult(
	ctx context.Context, result string, record executionstore.ToolCallRecord, errorCode string, err error,
) {
	fields := log.Fields{"program_tool_call.result": result}
	if record.State != "" {
		fields["tool_call.state"] = string(record.State)
	}
	if record.Outcome != "" {
		fields["tool_call.outcome"] = string(record.Outcome)
	}
	if record.CompletedAt != nil {
		fields["program_tool_call.call_duration_seconds"] = max(record.CompletedAt.Sub(record.CreatedAt), 0).Seconds()
	}
	if errorCode != "" {
		fields["tool_call.error_code"] = errorCode
	}
	log.Attach(ctx, fields)
	log.Error(ctx, err)
	switch result {
	case "error":
		log.Level(ctx, log.ErrorLevel)
	case "claim_lost", "outcome_unknown", "interrupted":
		log.Level(ctx, log.WarnLevel)
	}
}
