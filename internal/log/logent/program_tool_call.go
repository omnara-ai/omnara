package logent

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	log "github.com/omnara-ai/omnara/observability/wideevent"
)

// ProgramToolCallOfferFields describes how the API answered a daemon's offer of a tool call a
// command made through omnarad call. Name and ProcessID are empty unless well formed.
type ProgramToolCallOfferFields struct {
	OrgID, MachineID  uuid.UUID
	ProcessID, Name   string
	NameBytes         int
	Result, ErrorCode string
	Ref               executionstore.ProgramToolCallRef
}

// ProgramToolCallOffer logs an offer's answer. It carries no rejection message or tool input:
// those can quote what the command sent or what a remote MCP server reported.
func ProgramToolCallOffer(ctx context.Context, offer ProgramToolCallOfferFields) {
	fields := log.Fields{
		"org.id":                   offer.OrgID,
		"machine.id":               offer.MachineID,
		"tool_call.caller":         "program",
		"program_tool_call.result": offer.Result,
	}
	if offer.Name != "" {
		fields["tool_call.name"] = offer.Name
	} else {
		fields["tool_call.name_bytes"] = offer.NameBytes
	}
	if offer.ProcessID != "" {
		fields["process.id"] = offer.ProcessID
	}
	if offer.ErrorCode != "" {
		fields["program_tool_call.error_code"] = offer.ErrorCode
	}
	if offer.Ref.ToolCallID != uuid.Nil {
		fields["project.id"] = offer.Ref.ProjectID
		fields["agent.id"] = offer.Ref.AgentID
		fields["tool_call.id"] = offer.Ref.ToolCallID
	}
	event := log.NewEvent(ctx, "program_tool_call.offer", fields)
	switch offer.Result {
	case "created", "resumed", "listed":
		event.Level(log.DebugLevel)
	case "machine_limit", "server_limit", "agent_limit", "shutting_down", "storage_error":
		// A storage failure's error is logged once, where the rejection is built.
		event.Level(log.WarnLevel)
	default:
		// Other rejections answer the command's request, not an Omnara failure.
		event.Level(log.InfoLevel)
	}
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
		"tool_call.created_at":    claim.CreatedAt,
		"program_tool_call.phase": phase,
		"program_tool_call.claim": claim.ClaimID,
	}
	if startDelay > 0 {
		fields["program_tool_call.start_delay_seconds"] = startDelay.Seconds()
	}
	event := log.NewEvent(ctx, "program_tool_call.execution", fields)
	return log.WithEvent(ctx, event), event
}

// ProgramToolCallExecutionResult records how the phase ended: the call's outcome once the
// phase completed it, what it waits for next, or why the phase stopped.
func ProgramToolCallExecutionResult(ctx context.Context, result string, err error) {
	log.Attach(ctx, log.Fields{"program_tool_call.result": result})
	log.Error(ctx, err)
	switch result {
	case "error":
		log.Level(ctx, log.ErrorLevel)
	case "claim_lost", "outcome_unknown", "interrupted":
		log.Level(ctx, log.WarnLevel)
	}
}
