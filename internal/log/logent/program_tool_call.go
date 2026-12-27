package logent

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	log "github.com/omnara-ai/omnara/observability/wideevent"
)

type ProgramToolCallOfferFields struct {
	OrgID, MachineID  uuid.UUID
	ProcessID, Name   string
	NameBytes         int
	Result, ErrorCode string
	Ref               executionstore.ProgramToolCallRef
}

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
		event.Level(log.WarnLevel)
	default:
		event.Level(log.InfoLevel)
	}
	event.Done(ctx)
}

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
