package httpapi

import (
	"context"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/observability/metrics"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

func WithProgramToolCallMetrics(set *metrics.Set) Option {
	return func(s *Server) { s.programToolMetricSet = set }
}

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

func programToolLogName(name string, accepted bool) string {
	if accepted || programToolBuiltIn(name) {
		return name
	}
	return ""
}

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
