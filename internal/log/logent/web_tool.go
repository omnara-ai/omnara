package logent

import (
	"context"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/webaccess"
	log "github.com/omnara-ai/omnara/observability/wideevent"
)

type webToolKey struct{}

type webToolCall struct {
	event *log.Event
	stats webaccess.Observation
}

func WebToolCall(ctx context.Context, orgID, projectID, agentID, id uuid.UUID, name, caller string) context.Context {
	ctx, event := log.Start(ctx, "web_tool.result", log.Fields{
		"org.id": orgID, "project.id": projectID, "agent.id": agentID,
		"tool_call.id": id, "tool_call.name": name, "tool_call.caller": caller,
	})
	return context.WithValue(ctx, webToolKey{}, &webToolCall{event: event})
}

func WebToolRetrieved(ctx context.Context, stats webaccess.Observation) {
	if call, _ := ctx.Value(webToolKey{}).(*webToolCall); call != nil {
		call.stats = stats
	}
}

func WebToolResult(ctx context.Context, outcome, failure string) {
	call, _ := ctx.Value(webToolKey{}).(*webToolCall)
	if call == nil {
		return
	}
	o := &call.stats
	fields := log.Fields{"web.outcome": outcome, "web.attempts": o.Attempts}
	if o.Provider != "" {
		fields["web.provider"] = o.Provider
	}
	if o.Status != 0 {
		fields["web.status_code"] = o.Status
	}
	if o.Bytes > 0 {
		fields["web.bytes"] = o.Bytes
	}
	if o.Method != "" {
		fields["web.method"] = o.Method
	}
	if o.RetryReason != "" {
		fields["web.retry_reason"] = o.RetryReason
		if o.RetryStatus != 0 {
			fields["web.retry_status_code"] = o.RetryStatus
		}
	}
	if o.RecoveryMethod != "" {
		fields["web.recovery_method"] = o.RecoveryMethod
	}
	if o.Attempts > 0 && o.Stage == "" {
		fields["web.truncated"] = o.Truncated
		if o.Provider == "direct" {
			fields["web.extracted_bytes"] = o.ExtractedBytes
		} else {
			fields["web.result_count"] = o.ResultCount
			fields["web.snippet_count"] = o.SnippetCount
		}
	}
	stage, reason := o.Stage, o.Reason
	switch failure {
	case "tool_result_persistence_failed", "tool_result_invalid":
		if reason != "" {
			fields["web.retrieval_reason"] = reason
		}
		stage, reason = "persistence", failure
	case "malformed", "unsupported":
		stage, reason = "validation", failure
	case "tool_authorization_invalidated":
		stage, reason = "permission", failure
	}
	if reason == "" && outcome == "failed" {
		stage, reason = "internal", "tool_error"
	}
	if reason != "" {
		fields["web.failure_stage"] = stage
		fields["web.reason"] = reason
	}
	if stage == "internal" || stage == "persistence" {
		call.event.Level(log.ErrorLevel)
	}
	call.event.Attach(fields)
	call.event.Done(ctx)
}
