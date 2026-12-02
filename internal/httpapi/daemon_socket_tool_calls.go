package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/httpapi/publicevents"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

const (
	daemonToolCallLimit         = 128
	programToolCallLease        = time.Minute
	programToolCallPoll         = 2 * time.Second
	programToolCallFallbackPoll = 250 * time.Millisecond
)

type ProgramToolExecutor interface {
	RunProgramToolCall(
		context.Context, executionstore.ProgramToolCallClaim, time.Duration,
	) (*tools.ProgramPhaseReport, error)
	PrepareProgramMCPConnections(
		ctx context.Context, orgID, projectID, agentID, agentConfigID uuid.UUID, serverKey string,
	) (tools.ProgramMCPReadiness, error)
}

func WithProgramToolExecutor(executor ProgramToolExecutor) Option {
	return func(s *Server) {
		s.programToolExecutor = executor
	}
}

func WithProgramToolCapacity(capacity int) Option {
	return func(s *Server) {
		if capacity > 0 {
			s.programToolRuns.slots = make(chan struct{}, capacity)
		}
	}
}

func WithProgramToolPendingLimit(limit int) Option {
	return func(s *Server) {
		if limit > 0 {
			s.programToolRuns.pending = make(chan struct{}, limit)
		}
	}
}

type toolCallRejectedError struct {
	status  daemonprotocol.AckStatus
	code    string
	message string
	// reason is a bounded label for metrics and logs; code alone does not tell apart, say,
	// a tool code mode cannot call from one the agent does not have.
	reason string
}

func (r toolCallRejectedError) Error() string { return r.message }

func rejectToolCall(reason, code, format string, args ...any) error {
	return toolCallRejectedError{status: daemonprotocol.AckStatusPermanentReject, code: code,
		message: fmt.Sprintf(format, args...), reason: reason}
}

// programMCPNotReady refuses a call, before recording it, while MCP servers it depends on are
// still connecting or cooling down after a failed connection, so the caller retries instead of
// treating their tools as gone. Messages carry only the servers' public diagnostics.
func programMCPNotReady(unready map[string]tools.ProgramMCPServerFailure) error {
	return toolCallRejectedError{status: daemonprotocol.AckStatusTransientError,
		code: daemonprotocol.ErrorCodeToolCallNotReady, reason: "mcp_not_ready",
		message: "MCP servers are not ready yet, try again shortly: " + programMCPDiagnostics(unready)}
}

func programMCPDiagnostics(unready map[string]tools.ProgramMCPServerFailure) string {
	parts := make([]string, 0, len(unready))
	for _, key := range slices.Sorted(maps.Keys(unready)) {
		parts = append(parts, fmt.Sprintf("%q: %s", key, unready[key].Diagnostic))
	}
	return strings.Join(parts, "; ")
}

// programMCPSettling returns the servers whose tools are likely to appear soon: those still
// connecting or whose connection just failed in a way that may pass. Servers cooling down
// after a failure, or needing a configuration fix, would not be ready within a retry.
func programMCPSettling(readiness tools.ProgramMCPReadiness) map[string]tools.ProgramMCPServerFailure {
	settling := map[string]tools.ProgramMCPServerFailure{}
	for key, failure := range readiness.Unready {
		if failure.Retryable && !failure.CoolingDown {
			settling[key] = failure
		}
	}
	return settling
}

type programMCPServerStatus struct {
	ServerKey string `json:"server_key"`
	Error     string `json:"error"`
	Retryable bool   `json:"retryable"`
}

// programToolSearchListing is a tool search result for commands, which also names the MCP
// servers whose tools are missing because they could not connect.
type programToolSearchListing struct {
	modelcontext.ProgramToolSearchResult
	UnavailableMCPServers []programMCPServerStatus `json:"unavailable_mcp_servers,omitempty"`
}

type servedToolCall struct {
	detached  chan struct{}
	done      chan struct{}
	reoffered chan struct{}
	offerID   string
	next      *daemonprotocol.ToolCallOffer

	adopting     string
	left         bool
	adoptingLeft bool
}

func newServedToolCall(offer daemonprotocol.ToolCallOffer) *servedToolCall {
	return &servedToolCall{detached: make(chan struct{}),
		done: make(chan struct{}), reoffered: make(chan struct{}, 1), offerID: offer.OfferID}
}

func (s *daemonSocket) handleToolCallOffer(ctx context.Context, msg daemonprotocol.Message) error {
	if msg.ToolCallOffer == nil {
		return errors.New("tool_call_offer payload is required")
	}
	offer := *msg.ToolCallOffer
	if offer.ProcessID == "" || offer.Key == "" {
		return errors.New("tool_call_offer process_id and key are required")
	}
	id := offer.ProcessID + "\x00" + offer.Key
	s.workMu.Lock()
	if serving, ok := s.toolCalls[id]; ok {
		if serving.offerID != offer.OfferID {
			serving.next = &offer
			select {
			case serving.reoffered <- struct{}{}:
			default:
			}
		}
		s.workMu.Unlock()
		return nil
	}
	if s.toolCallsActive >= daemonToolCallLimit {
		s.workMu.Unlock()
		s.server.recordProgramToolOffer(ctx, s.authority(), offer, "machine_limit",
			daemonprotocol.ErrorCodeToolCallLimitReached, executionstore.ProgramToolCallRef{})
		s.replyToolCall(ctx, offer, daemonprotocol.ToolCallReport{
			AckStatus: daemonprotocol.AckStatusTransientError, ErrorCode: daemonprotocol.ErrorCodeToolCallLimitReached,
			Error: "this machine has too many tool calls in flight; wait for one to finish"})
		return nil
	}
	runs := &s.server.programToolRuns
	if runs.closed() {
		s.workMu.Unlock()
		s.server.recordProgramToolOffer(ctx, s.authority(), offer, "shutting_down",
			daemonprotocol.ErrorCodeToolCallNotReady, executionstore.ProgramToolCallRef{})
		s.replyToolCall(ctx, offer, daemonprotocol.ToolCallReport{
			AckStatus: daemonprotocol.AckStatusTransientError, ErrorCode: daemonprotocol.ErrorCodeToolCallNotReady,
			Error: "the server is shutting down; try again"})
		return nil
	}
	if !runs.admit() {
		s.workMu.Unlock()
		s.server.recordProgramToolOffer(ctx, s.authority(), offer, "server_limit",
			daemonprotocol.ErrorCodeToolCallLimitReached, executionstore.ProgramToolCallRef{})
		s.replyToolCall(ctx, offer, daemonprotocol.ToolCallReport{
			AckStatus: daemonprotocol.AckStatusTransientError, ErrorCode: daemonprotocol.ErrorCodeToolCallLimitReached,
			Error: "the server has too many tool calls in flight; wait for one to finish"})
		return nil
	}
	call := newServedToolCall(offer)
	s.toolCalls[id] = call
	s.toolCallsActive++
	s.toolCallsDone.Add(1)
	s.workMu.Unlock()
	go func() {
		defer s.toolCallsDone.Done()
		defer func() {
			runs.leave()
			s.workMu.Lock()
			if s.toolCalls[id] == call {
				delete(s.toolCalls, id)
			}
			s.toolCallsActive--
			next := call.next
			call.next = nil
			s.workMu.Unlock()
			close(call.done)
			if next != nil && ctx.Err() == nil {
				_ = s.handleToolCallOffer(ctx, daemonprotocol.Message{ToolCallOffer: next})
			}
		}()
		s.serveToolCall(ctx, offer, call)
	}()
	return nil
}

func (s *daemonSocket) handleToolCallCancel(ctx context.Context, msg daemonprotocol.Message) error {
	if msg.ToolCallCancel == nil {
		return errors.New("tool_call_cancel payload is required")
	}
	cancel := *msg.ToolCallCancel
	id := cancel.ProcessID + "\x00" + cancel.Key
	s.workMu.Lock()
	call, serving := s.toolCalls[id]
	switch {
	case serving && call.next != nil && call.next.OfferID == cancel.OfferID:
		call.next = nil
	case serving && call.adopting != "" && cancel.OfferID == call.adopting:
		call.adoptingLeft = true
	case serving && call.adopting != "" && (cancel.OfferID == "" || cancel.OfferID == call.offerID):
		call.left = true
	case serving && (cancel.OfferID == "" || cancel.OfferID == call.offerID):
		close(call.detached)
		delete(s.toolCalls, id)
	}
	s.workMu.Unlock()
	return nil
}

func (s *daemonSocket) replyToolCall(
	ctx context.Context, offer daemonprotocol.ToolCallOffer, report daemonprotocol.ToolCallReport,
) {
	select {
	case s.toolCallReplies <- struct{}{}:
	case <-s.done:
		return
	case <-ctx.Done():
		return
	}
	s.toolCallsDone.Add(1)
	go func() {
		defer s.toolCallsDone.Done()
		defer func() { <-s.toolCallReplies }()
		s.reportToolCall(ctx, offer, report)
	}()
}

func (s *daemonSocket) reportToolCall(
	ctx context.Context, offer daemonprotocol.ToolCallOffer, report daemonprotocol.ToolCallReport,
) {
	report.ProcessID, report.Key, report.OfferID = offer.ProcessID, offer.Key, offer.OfferID
	msg := daemonprotocol.Message{Type: daemonprotocol.MessageToolCallReport, ToolCallReport: &report}
	report.Error = boundedToolCallError(report.Error)
	if encoded, err := json.Marshal(msg); err == nil && len(encoded) > daemonprotocol.MaxMessageBytes {
		s.reportToolCallInChunks(ctx, report)
		return
	}
	if s.sendToolCallReport(ctx, report) {
		s.recordSocketEvent("tool_call_report", report.State, string(report.AckStatus))
	}
}

func (s *daemonSocket) reportToolCallInChunks(ctx context.Context, report daemonprotocol.ToolCallReport) {
	content, err := json.Marshal(report.Content)
	if err != nil {
		content = []byte("[]")
	}
	report.Content = nil
	for index := 0; len(content) > 0; index++ {
		size := min(len(content), daemonprotocol.ProgramToolCallContentChunkBytes)
		report.ContentChunk = &daemonprotocol.ToolCallContentChunk{
			Index: index, Final: size == len(content), Data: content[:size]}
		if !s.sendToolCallReport(ctx, report) {
			return
		}
		content = content[size:]
	}
	s.recordSocketEvent("tool_call_report", report.State, string(report.AckStatus))
}

func (s *daemonSocket) sendToolCallReport(ctx context.Context, report daemonprotocol.ToolCallReport) bool {
	msg := daemonprotocol.Message{Type: daemonprotocol.MessageToolCallReport, ToolCallReport: &report}
	select {
	case s.toolSend <- daemonSocketOutbound{msg: msg}:
		return true
	case <-s.done:
	case <-ctx.Done():
	}
	return false
}

func boundedToolCallError(message string) string {
	if len(message) <= daemonprotocol.ProgramToolCallMaxErrorBytes {
		return message
	}
	return strings.ToValidUTF8(message[:daemonprotocol.ProgramToolCallMaxErrorBytes], "")
}

func (s *daemonSocket) rejectToolCall(ctx context.Context, offer daemonprotocol.ToolCallOffer, err error) {
	rejection := programToolCallRejection(s.server, err)
	s.reportToolCall(ctx, offer, daemonprotocol.ToolCallReport{
		AckStatus: rejection.status, ErrorCode: rejection.code, Error: rejection.message})
}

func (s *daemonSocket) nextToolCallOffer(id string, call *servedToolCall) *daemonprotocol.ToolCallOffer {
	s.workMu.Lock()
	defer s.workMu.Unlock()
	if s.toolCalls[id] != call {
		return nil
	}
	next := call.next
	call.next = nil
	if next != nil {
		call.adopting = next.OfferID
	}
	return next
}

func (s *daemonSocket) adoptToolCallOffer(
	id string, call *servedToolCall, next *daemonprotocol.ToolCallOffer, adopted bool,
) {
	s.workMu.Lock()
	defer s.workMu.Unlock()
	gone := call.left
	if adopted {
		call.offerID, gone = next.OfferID, call.adoptingLeft
	}
	call.adopting, call.left, call.adoptingLeft = "", false, false
	if gone && s.toolCalls[id] == call {
		close(call.detached)
		delete(s.toolCalls, id)
	}
}

func (s *daemonSocket) serveToolCall(
	ctx context.Context, offer daemonprotocol.ToolCallOffer, call *servedToolCall,
) {
	server := s.server
	ref, result, err := server.offerProgramToolCall(ctx, s.authority(), offer)
	if err != nil {
		s.rejectToolCall(ctx, offer, err)
		return
	}
	if result != nil {
		s.reportToolCall(ctx, offer, daemonprotocol.ToolCallReport{ProgramToolCallResult: *result})
		return
	}
	select {
	case <-call.detached:
		server.programToolDriver.wake()
		return
	default:
	}
	poll := programToolCallFallbackPoll
	updates := make(chan struct{}, 1)
	var watching atomic.Value
	watching.Store(ref.ToolCallID)
	if server.agentToolCallUpdateSubscriber != nil {
		subscription, err := server.agentToolCallUpdateSubscriber.SubscribeAgentToolCallUpdates(ctx, ref.AgentID,
			func(_ context.Context, update notifications.ToolCallUpdatedCommitted) {
				if update.ToolCallID != watching.Load() {
					return
				}
				select {
				case updates <- struct{}{}:
				default:
				}
			})
		if err != nil {
			server.log.Warn("program tool call update subscribe failed", "agent_id", ref.AgentID, "error", err)
		} else {
			defer func() { _ = subscription.Unsubscribe() }()
			poll = programToolCallPoll
		}
	}
	abandoned := make(chan struct{})
	defer close(abandoned)
	var running <-chan struct{}
	claim, awaitingApproval, awaitingResult := true, false, false
	for {
		record, found, err := server.store.Execution().GetProgramToolCall(
			ctx, ref.ProjectID, ref.AgentID, ref.ProcessID, ref.ToolCallID)
		if err == nil && !found {
			err = storeerr.ErrNotFound
		}
		var report daemonprotocol.ProgramToolCallResult
		if err == nil {
			report, err = programToolCallResult(record.ToolCallRecord)
		}
		if err != nil {
			if ctx.Err() == nil {
				s.rejectToolCall(ctx, offer, err)
			}
			return
		}
		select {
		case <-call.detached:
			if record.State == executionstore.ToolCallStateAwaitingAuthorization ||
				(record.State == executionstore.ToolCallStateReady && record.Type != toolcatalog.ToolTypeCustom) {
				server.programToolDriver.wake()
			}
			return
		default:
		}
		switch record.State {
		case executionstore.ToolCallStateCompleted:
			if err := server.restoreToolCallOverflow(ctx, ref, &report); err != nil {
				server.log.Warn("program tool call result unavailable", "agent_id", ref.AgentID,
					"tool_call_id", ref.ToolCallID, "error", err)
				s.reportToolCall(ctx, offer, daemonprotocol.ToolCallReport{
					AckStatus: daemonprotocol.AckStatusTransientError,
					ErrorCode: daemonprotocol.ErrorCodeToolCallResultUnavailable,
					Error: fmt.Sprintf("tool call %s finished (%s) but its saved result could not be read",
						report.ToolCallID, report.Outcome)})
				return
			}
			s.reportToolCall(ctx, offer, daemonprotocol.ToolCallReport{ProgramToolCallResult: report})
			return
		case executionstore.ToolCallStateAwaitingPermission:
			if !awaitingApproval {
				awaitingApproval = true
				s.reportToolCall(ctx, offer, daemonprotocol.ToolCallReport{ProgramToolCallResult: report})
			}
		case executionstore.ToolCallStateReady:
			if record.Type == toolcatalog.ToolTypeCustom {
				if !awaitingResult {
					awaitingResult = true
					s.reportToolCall(ctx, offer, daemonprotocol.ToolCallReport{ProgramToolCallResult: report})
				}
				break
			}
			fallthrough
		case executionstore.ToolCallStateAwaitingAuthorization:
			if claim && running == nil {
				//nolint:contextcheck // the run outlives this socket's context
				running = server.runProgramToolCall(ref, abandoned).done
			}
		case executionstore.ToolCallStateWaiting, executionstore.ToolCallStateRunning:
		}
		claim = true
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-running:
			timer.Stop()
			running, claim = nil, false
		case <-updates:
			timer.Stop()
		case <-call.detached:
			timer.Stop()
			if record.State == executionstore.ToolCallStateAwaitingAuthorization ||
				(record.State == executionstore.ToolCallStateReady && record.Type != toolcatalog.ToolTypeCustom) {
				server.programToolDriver.wake()
			}
			return
		case <-call.reoffered:
			timer.Stop()
			id := offer.ProcessID + "\x00" + offer.Key
			next := s.nextToolCallOffer(id, call)
			if next == nil {
				continue
			}
			nextRef, result, err := server.offerProgramToolCall(ctx, s.authority(), *next)
			s.adoptToolCallOffer(id, call, next, err == nil && result == nil)
			switch {
			case err != nil:
				s.rejectToolCall(ctx, *next, err)
			case result != nil:
				s.reportToolCall(ctx, *next, daemonprotocol.ToolCallReport{ProgramToolCallResult: *result})
			default:
				offer, awaitingApproval, awaitingResult = *next, false, false
				if nextRef.ToolCallID != ref.ToolCallID {
					ref = nextRef
					watching.Store(ref.ToolCallID)
					running, claim = nil, true
				}
			}
		case <-timer.C:
		}
	}
}

var (
	errProgramToolCallsUnavailable = errors.New("programmatic tool calls are unavailable")
	errDaemonRuntimeNotOnline      = errors.New("daemon runtime is not online")
)

func (s *Server) offerProgramToolCall(
	ctx context.Context, authority executionstore.DaemonRuntimeAuthority, offer daemonprotocol.ToolCallOffer,
) (ref executionstore.ProgramToolCallRef, listing *daemonprotocol.ProgramToolCallResult, err error) {
	answer, errorCode := "created", ""
	defer func() {
		if err != nil {
			rejection, _ := classifyProgramToolCallError(err)
			answer, errorCode = rejection.reason, rejection.code
		}
		s.recordProgramToolOffer(ctx, authority, offer, answer, errorCode, ref)
	}()
	invalid := func(format string, args ...any) error {
		return rejectToolCall("invalid_request", daemonprotocol.ErrorCodeValidationFailed, format, args...)
	}
	if s.programToolExecutor == nil {
		return ref, nil, errProgramToolCallsUnavailable
	}
	processID, err := publicid.Decode(publicid.KindProcess, offer.ProcessID)
	if err != nil {
		return ref, nil, storeerr.ErrNotFound
	}
	key := offer.Key
	var input map[string]json.RawMessage
	switch {
	case !daemonprotocol.ValidProgramToolCallKey(key):
		return ref, nil, invalid("key must be 1 to %d printable characters with no spaces",
			daemonprotocol.ProgramToolCallMaxKeyBytes)
	case offer.OfferID != "" && !daemonprotocol.ValidProgramToolCallKey(offer.OfferID):
		return ref, nil, invalid("offer_id must be 1 to %d printable characters with no spaces",
			daemonprotocol.ProgramToolCallMaxKeyBytes)
	case strings.TrimSpace(offer.Name) == "":
		return ref, nil, invalid("name is required")
	case len(offer.Name) > daemonprotocol.ProgramToolCallMaxNameBytes:
		return ref, nil, invalid("name exceeds %d bytes", daemonprotocol.ProgramToolCallMaxNameBytes)
	case len(offer.Input) > daemonprotocol.ProgramToolCallMaxInputBytes:
		return ref, nil, invalid("input exceeds %d bytes", daemonprotocol.ProgramToolCallMaxInputBytes)
	case json.Unmarshal(offer.Input, &input) != nil || input == nil:
		return ref, nil, invalid("input must be a JSON object")
	case jsonHasNUL(offer.Input):
		return ref, nil, invalid("input cannot contain the NUL character")
	}
	online, err := s.store.Execution().OnlineDaemonRuntimeExists(ctx, authority)
	if err != nil {
		return ref, nil, err
	}
	if !online {
		return ref, nil, errDaemonRuntimeNotOnline
	}
	program, found, err := s.store.Execution().GetDaemonProgramToolScope(
		ctx, authority.OrgID, authority.MachineID, processID)
	if err != nil {
		return ref, nil, err
	}
	if !found {
		return ref, nil, storeerr.ErrNotFound
	}
	uncallable := rejectToolCall("not_callable", daemonprotocol.ErrorCodeToolCallUnavailable,
		"tool %q cannot be called from commands", offer.Name)
	prepareMCP := func(serverKey string) (tools.ProgramMCPReadiness, error) {
		return s.programToolExecutor.PrepareProgramMCPConnections(
			ctx, authority.OrgID, program.ProjectID, program.AgentID, program.AgentConfigID, serverKey)
	}
	if offer.Name == toolcatalog.ToolNameToolSearch {
		var readiness tools.ProgramMCPReadiness
		if program.CodeModeEnabled {
			// Omnara's own failures leave the listing incomplete, so they fail the search
			// opaquely and it is retried. A server about to connect is waited for; one that
			// needs a fix is reported beside the tools that are ready.
			if readiness, err = prepareMCP(""); err != nil {
				return ref, nil, err
			}
			if settling := programMCPSettling(readiness); len(settling) > 0 {
				return ref, nil, programMCPNotReady(settling)
			}
		}
		specs, contract, err := tools.AgentConfigToolSpecs(
			ctx, s.store, program.ProjectID, program.AgentID, program.AgentConfigID)
		if err != nil {
			return ref, nil, err
		}
		if !contract.CodeModeEnabled() {
			return ref, nil, uncallable
		}
		search, err := tools.ProgramToolSearch(modelcontext.ProgramCallableTools(specs), offer.Input)
		if err != nil {
			return ref, nil, invalid("%s", err.Error())
		}
		listing := programToolSearchListing{ProgramToolSearchResult: search}
		for _, key := range slices.Sorted(maps.Keys(readiness.Unready)) {
			failure := readiness.Unready[key]
			listing.UnavailableMCPServers = append(listing.UnavailableMCPServers, programMCPServerStatus{
				ServerKey: key, Error: failure.Diagnostic, Retryable: failure.Retryable})
		}
		value, err := json.Marshal(listing)
		if err != nil {
			return ref, nil, err
		}
		answer = "listed"
		return ref, &daemonprotocol.ProgramToolCallResult{
			State: daemonprotocol.ProgramToolCallStateCompleted, Outcome: daemonprotocol.ProgramToolCallOutcomeSucceeded,
			Content: []daemonprotocol.ProgramToolCallContent{
				{Type: daemonprotocol.ProgramToolCallContentStructuredData, Value: value}},
		}, nil
	}
	create := executionstore.CreateProgramToolCallInput{
		ProjectID: program.ProjectID, AgentID: program.AgentID, ProcessID: program.ProcessID,
		Key: key, Name: offer.Name, Input: offer.Input,
	}
	existing, resumed, err := s.store.Execution().ResumeProgramToolCall(ctx, create)
	if err != nil {
		return ref, nil, err
	}
	if resumed {
		answer = "resumed"
		return executionstore.ProgramToolCallRef{ProjectID: program.ProjectID, AgentID: program.AgentID,
			ProcessID: existing.ProcessID, ToolCallID: existing.ID}, nil, nil
	}
	if !program.CodeModeEnabled {
		return ref, nil, uncallable
	}
	// Only the server the tool belongs to matters: another server failing never makes this
	// call wait or fail.
	var serverFailure *tools.ProgramMCPServerFailure
	var prepareErr error
	serverKey, _, isMCP := toolcatalog.SplitMCPRuntimeToolName(offer.Name)
	if isMCP {
		var readiness tools.ProgramMCPReadiness
		readiness, prepareErr = prepareMCP(serverKey)
		if failure, unready := readiness.Unready[serverKey]; unready {
			serverFailure = &failure
		}
	}
	spec, _, found, err := tools.AgentConfigToolSpec(
		ctx, s.store, program.ProjectID, program.AgentID, program.AgentConfigID, offer.Name)
	if err != nil {
		return ref, nil, err
	}
	switch {
	case found:
		if prepareErr != nil && ctx.Err() == nil {
			s.log.Warn("prepare program mcp connection", "agent_id", program.AgentID, "server_key", serverKey,
				"error", prepareErr)
		}
	case prepareErr != nil:
		// Omnara's own failure: reported opaquely and retried.
		return ref, nil, prepareErr
	case serverFailure != nil && serverFailure.Retryable:
		// An MCP tool is listed only once its server is ready, so the tool may come back.
		return ref, nil, programMCPNotReady(map[string]tools.ProgramMCPServerFailure{serverKey: *serverFailure})
	case serverFailure != nil:
		return ref, nil, rejectToolCall("mcp_unavailable", daemonprotocol.ErrorCodeToolCallUnavailable,
			"tool %q is not available: MCP server %q could not connect: %s", offer.Name, serverKey,
			serverFailure.Diagnostic)
	default:
		return ref, nil, rejectToolCall("unknown_tool", daemonprotocol.ErrorCodeToolCallUnavailable,
			"tool %q is not available to this agent", offer.Name)
	}
	if !modelcontext.ProgramCallable(spec) {
		return ref, nil, uncallable
	}
	create.Type = spec.Type
	record, err := s.store.Execution().CreateProgramToolCall(ctx, create)
	if err != nil {
		return ref, nil, err
	}
	if !record.Created {
		// A concurrent offer of the same call created it first.
		answer = "resumed"
	}
	return executionstore.ProgramToolCallRef{ProjectID: program.ProjectID, AgentID: program.AgentID,
		ProcessID: record.ProcessID, ToolCallID: record.ID}, nil, nil
}

func jsonHasNUL(raw json.RawMessage) bool {
	if !bytes.Contains(raw, []byte(`\u0000`)) {
		return false
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	var has func(any) bool
	has = func(value any) bool {
		switch value := value.(type) {
		case string:
			return strings.ContainsRune(value, 0)
		case []any:
			return slices.ContainsFunc(value, has)
		case map[string]any:
			for key, item := range value {
				if strings.ContainsRune(key, 0) || has(item) {
					return true
				}
			}
		}
		return false
	}
	return has(value)
}

func programToolClaimGone(err error) bool {
	return errors.Is(err, storeerr.ErrProgramToolCallClaimLost) || errors.Is(err, storeerr.ErrProcessTerminal) ||
		errors.Is(err, storeerr.ErrRuntimeLockInactive) || errors.Is(err, context.Canceled)
}

func programToolCallResult(record executionstore.ToolCallRecord) (daemonprotocol.ProgramToolCallResult, error) {
	var result daemonprotocol.ProgramToolCallResult
	id, err := publicID(publicid.KindToolCall, record.ID)
	if err != nil {
		return result, err
	}
	result.ToolCallID = id
	switch {
	case record.State == executionstore.ToolCallStateAwaitingPermission:
		result.State = daemonprotocol.ProgramToolCallStateAwaitingApproval
	case record.State == executionstore.ToolCallStateReady && record.Type == toolcatalog.ToolTypeCustom:
		result.State = daemonprotocol.ProgramToolCallStateAwaitingResult
	}
	if record.State != executionstore.ToolCallStateCompleted {
		return result, nil
	}
	result.State = daemonprotocol.ProgramToolCallStateCompleted
	result.Outcome = string(record.Outcome)
	if len(record.ResultContentParts) == 0 {
		return result, nil
	}
	result.Content, err = programToolCallContent(record.ResultContentParts)
	return result, err
}

func programToolCallContent(parts json.RawMessage) ([]daemonprotocol.ProgramToolCallContent, error) {
	blocks, err := publicevents.ToolResultContentBlocks(parts)
	if err != nil {
		return nil, fmt.Errorf("decode program tool call result: %w", err)
	}
	content := make([]daemonprotocol.ProgramToolCallContent, 0, len(blocks))
	for _, block := range blocks {
		encoded, err := block.MarshalJSON()
		if err != nil {
			return nil, err
		}
		var item daemonprotocol.ProgramToolCallContent
		if err := json.Unmarshal(encoded, &item); err != nil {
			return nil, fmt.Errorf("decode program tool call result: %w", err)
		}
		content = append(content, item)
	}
	return content, nil
}

func (s *Server) restoreToolCallOverflow(
	ctx context.Context, ref executionstore.ProgramToolCallRef, result *daemonprotocol.ProgramToolCallResult,
) error {
	if len(result.Content) < 2 || result.Content[0].Type != daemonprotocol.ProgramToolCallContentStructuredData ||
		result.Content[1].ArtifactID == "" {
		return nil
	}
	var overflow struct {
		Path        string `json:"path"`
		Truncated   bool   `json:"truncated"`
		ContentType string `json:"content_type"`
	}
	_ = json.Unmarshal(result.Content[0].Value, &overflow)
	if !overflow.Truncated || overflow.Path != toolcatalog.ArtifactVFSRoot+"/"+result.Content[1].ArtifactID {
		return nil
	}
	artifactID, err := publicid.Decode(publicid.KindArtifact, result.Content[1].ArtifactID)
	if err != nil {
		return err
	}
	content, _, err := s.store.Artifacts().GetArtifactBlob(ctx, ref.ProjectID, ref.AgentID, artifactID)
	if err != nil {
		return fmt.Errorf("read program tool call result: %w", err)
	}
	switch overflow.ContentType {
	case "text/plain":
		result.Content = append([]daemonprotocol.ProgramToolCallContent{
			{Type: daemonprotocol.ProgramToolCallContentText, Text: string(content)}}, result.Content[2:]...)
	case "application/json":
		result.Content, err = programToolCallContent(content)
	}
	return err
}

func programToolCallRejection(s *Server, err error) toolCallRejectedError {
	rejection, known := classifyProgramToolCallError(err)
	if !known && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		s.log.Error("daemon program tool call", "error", err)
	}
	return rejection
}

// classifyProgramToolCallError maps an offer's error to the rejection sent to the daemon. It
// reports false for Omnara's own failures, which are retried and not explained to the caller.
func classifyProgramToolCallError(err error) (toolCallRejectedError, bool) {
	var rejection toolCallRejectedError
	permanent := func(reason, code, message string) toolCallRejectedError {
		return toolCallRejectedError{status: daemonprotocol.AckStatusPermanentReject, code: code, message: message,
			reason: reason}
	}
	switch {
	case errors.As(err, &rejection):
		return rejection, true
	case errors.Is(err, errProgramToolCallsUnavailable):
		return permanent("disabled", daemonprotocol.ErrorCodeToolCallUnavailable, err.Error()), true
	case errors.Is(err, errDaemonRuntimeNotOnline):
		return permanent("daemon_offline", daemonprotocol.ErrorCodeToolCallUnavailable,
			"this machine's daemon is no longer authorized to call tools; restart it or reconnect it"), true
	case errors.Is(err, storeerr.ErrNotFound), errors.Is(err, storeerr.ErrProcessTerminal):
		return permanent("process_unavailable", daemonprotocol.ErrorCodeToolCallUnavailable,
			"no running process can call tools here; the process may have ended, or programmatic tool "+
				"calls may be disabled for its agent"), true
	case errors.Is(err, storeerr.ErrIdempotencyConflict):
		return permanent("idempotency_conflict", daemonprotocol.ErrorCodeIdempotencyConflict,
			"idempotency key was already used for a different tool or input"), true
	case errors.Is(err, storeerr.ErrInvalidRequest):
		return permanent("invalid_request", daemonprotocol.ErrorCodeValidationFailed,
			"tool call request is invalid"), true
	case errors.Is(err, storeerr.ErrProgramToolCallLimitReached):
		return toolCallRejectedError{status: daemonprotocol.AckStatusTransientError,
			code: daemonprotocol.ErrorCodeToolCallLimitReached, reason: "agent_limit", message: fmt.Sprintf(
				"this agent already has %d tool calls from commands in flight; wait for one to finish",
				executionstore.MaxOpenProgramToolCalls)}, true
	}
	reason := "storage_error"
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		reason = "canceled"
	}
	return toolCallRejectedError{status: daemonprotocol.AckStatusTransientError, reason: reason,
		code: daemonprotocol.ErrorCodeStorageUnavailable, message: "tool calls are temporarily unavailable"}, false
}
