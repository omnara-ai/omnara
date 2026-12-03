package httpapi

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/observability/metrics"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

// WithProgramToolCallMetrics measures code-mode tool calls served by this API.
func WithProgramToolCallMetrics(set *metrics.Set) Option {
	return func(s *Server) { s.programToolMetricSet = set }
}

// programToolMetricName names a tool for metric labels: a built-in tool by its name, and other
// tools, whose names come from agent configuration, by their kind.
func programToolMetricName(name string) string {
	switch {
	case toolcatalog.IsMCPRuntimeToolName(name):
		return "mcp"
	case toolcatalog.UsesIntegrationToolNamespace(name):
		return "integration"
	case programToolBuiltIn(name):
		return name
	}
	return "other"
}

func programToolBuiltIn(name string) bool {
	catalog, err := toolcatalog.Default()
	if err != nil {
		return false
	}
	_, ok := catalog.Lookup(name)
	return ok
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

// recordProgramToolOffer counts and logs how an offer was answered. Its log carries only the
// bounded answer and wire error code, never the rejection's message, which can quote the
// tool's input or a remote MCP server's diagnostic; that goes to the daemon alone. A daemon
// sends the tool name and process ID, so the name is logged only once it names a built-in
// tool or a call the agent accepted, and the process ID only once it is well formed.
func (s *Server) recordProgramToolOffer(
	ctx context.Context, authority executionstore.DaemonRuntimeAuthority, offer daemonprotocol.ToolCallOffer,
	answer, errorCode string, ref executionstore.ProgramToolCallRef,
) {
	s.programToolMetrics.RecordOffer(programToolMetricName(offer.Name), answer)
	name := programToolLogName(offer.Name, ref.ToolCallID != uuid.Nil)
	processID := offer.ProcessID
	if _, err := publicid.Decode(publicid.KindProcess, processID); err != nil {
		processID = ""
	}
	logent.ProgramToolCallOffer(logpkg.WithLogger(context.WithoutCancel(ctx), s.log), logent.ProgramToolCallOfferFields{
		OrgID: authority.OrgID, MachineID: authority.MachineID, ProcessID: processID, Name: name,
		NameBytes: len(offer.Name), Result: answer, ErrorCode: errorCode, Ref: ref,
	})
}

// programToolLogName is a tool name a daemon sent, as it may be logged: a built-in tool's name,
// or the name of a call the agent accepted, which its configuration resolved. Any other name is
// left out, since it is whatever a command passed and could be anything.
func programToolLogName(name string, accepted bool) string {
	if accepted || programToolBuiltIn(name) {
		return name
	}
	return ""
}

// programToolAuthorityLost reports whether a phase stopped because its claim, or the process
// that made the call, was no longer its to act on.
func programToolAuthorityLost(err error) bool {
	return errors.Is(err, storeerr.ErrProgramToolCallClaimLost) || errors.Is(err, storeerr.ErrProcessTerminal) ||
		errors.Is(err, storeerr.ErrRuntimeLockInactive)
}

// programToolExecutionResult names how a claimed phase ended. A phase that committed a
// transition reports it, even if its claim was lost afterwards: the call's outcome once
// completed, or what it waits for next. Omnara's own failure is reported as error, whatever
// the phase recorded for the call in its place.
func programToolExecutionResult(committed string, ok bool, failure error, lost, interrupted bool) string {
	switch {
	case failure != nil:
		return "error"
	case ok:
		return committed
	case lost:
		return "claim_lost"
	case interrupted:
		return "interrupted"
	}
	return "unchanged"
}
