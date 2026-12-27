package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/dbsafe"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestDaemonProcessOfferMessageReplacesOversizedOffer(t *testing.T) {
	message := daemonProcessOfferMessage("prc_test", executionstore.DaemonProcessOffer{
		Env: map[string]string{"VALUE": strings.Repeat("x", daemonSocketReadLimitBytes)},
	})
	require.NotNil(t, message.ProcessOffer, "oversized process offer message = %+v", message)
	require.Equal(t, "prc_test", message.ProcessOffer.ProcessID, "oversized process offer message = %+v", message)
	require.Equal(t, "process offer exceeds daemon message size limit", message.ProcessOffer.PreparationError,
		"oversized process offer message = %+v", message)
	require.Nil(t, message.ProcessOffer.Env, "oversized process offer message = %+v", message)
	encoded, err := json.Marshal(message)
	require.NoError(t, err, "marshal fallback process offer")
	require.LessOrEqual(t, len(encoded), daemonSocketReadLimitBytes, "fallback process offer size")
	require.NotContains(t, string(encoded), `"execution_spec"`,
		"preparation failure includes an execution spec")
}

func TestDaemonProcessOfferMessageCarriesShellSpec(t *testing.T) {
	command := "echo " + strings.Repeat("x", daemonSocketReadLimitBytes/2)
	spec := processcmd.ForShell(command, processcmd.ShellBash, processcmd.IOModePTY)
	message := daemonProcessOfferMessage("prc_test", executionstore.DaemonProcessOffer{
		Process:        executionstore.ProcessRecord{ExecutionSpec: spec, InitialWaitMS: 750, TimeoutSeconds: 30},
		GitCredentials: true,
	})
	body, err := json.Marshal(message.ProcessOffer)
	require.NoError(t, err)
	var decoded daemonprotocol.ProcessOffer
	require.NoError(t, json.Unmarshal(body, &decoded))
	require.Equal(t, "", cmp.Diff(spec, decoded.ExecutionSpec), "shell execution spec mismatch (-want +got)")
	require.True(t, decoded.GitCredentials, "shell offer lost Git credential authority")
	require.Equal(t, 750, decoded.WaitMs, "shell offer lost initial wait or timeout")
	require.Equal(t, 30, decoded.TimeoutSeconds, "shell offer lost initial wait or timeout")
}

func TestDaemonProcessOfferMessageCarriesTransferSpec(t *testing.T) {
	spec := processcmd.ForFileTransfer(processcmd.FileTransfer{
		Direction: processcmd.FileTransferUpload, LocalPath: "report.txt",
		Target: processcmd.FileTarget{Artifact: &processcmd.ArtifactTarget{}},
	})
	message := daemonProcessOfferMessage("prc_test", executionstore.DaemonProcessOffer{
		Process: executionstore.ProcessRecord{ExecutionSpec: spec},
	})
	offer := message.ProcessOffer
	if offer == nil || offer.ExecutionSpec != spec || offer.GitCredentials {
		t.Fatalf("transfer offer = %+v", offer)
	}
}

func newTestDaemonSocket(t *testing.T, socket *daemonSocket) *daemonSocket {
	t.Helper()
	if socket.done == nil {
		socket.done = make(chan struct{})
	}
	if socket.send == nil {
		socket.send = make(chan daemonSocketOutbound, 1)
	}
	if socket.acceptedProcesses == nil {
		socket.acceptedProcesses = map[uuid.UUID]struct{}{}
	}
	if socket.acceptedActions == nil {
		socket.acceptedActions = map[uuid.UUID]struct{}{}
	}
	return socket
}

func TestDaemonSocketHubRegisterReplacesByMachineAndRuntime(t *testing.T) {
	hub := &daemonSocketHub{byMachine: map[uuid.UUID]*daemonSocket{}, byRuntime: map[uuid.UUID]*daemonSocket{}}
	machineID := uuid.New()
	runtimeA := uuid.New()
	runtimeB := uuid.New()
	first := newTestDaemonSocket(t, &daemonSocket{machineID: machineID, runtimeID: runtimeA})
	second := newTestDaemonSocket(t, &daemonSocket{machineID: machineID, runtimeID: runtimeB})

	hub.register(first)
	hub.register(second)
	hub.unregister(first)

	if got := hub.byMachine[machineID]; got != second {
		t.Fatal("machine index did not retain replacement socket")
	}
	if got := hub.byRuntime[runtimeB]; got != second {
		t.Fatal("runtime index did not retain replacement socket")
	}
	require.Nil(t, hub.byRuntime[runtimeA], "old runtime index was not replaced")
}

func TestDaemonSocketHubRuntimeEndedRoutesToOwningSocket(t *testing.T) {
	runtimeID := uuid.New()
	socket := newTestDaemonSocket(t, &daemonSocket{runtimeID: runtimeID})
	hub := &daemonSocketHub{
		byMachine: map[uuid.UUID]*daemonSocket{},
		byRuntime: map[uuid.UUID]*daemonSocket{runtimeID: socket},
	}

	hub.handleRuntimeEnded(context.Background(), notifications.WakeupMessage{
		Type:            notifications.WakeupTypeDaemonRuntimeEnded,
		RuntimeID:       &runtimeID,
		RuntimeEndCause: notifications.DaemonRuntimeEndReconnect,
		MachineID:       uuid.New(),
	})

	select {
	case outbound := <-socket.send:
		require.Equal(t, daemonprotocol.MessageType("runtime_ended"), outbound.msg.Type, "message type")
		require.NotEqual(t, websocket.StatusCode(0), outbound.closeCode,
			"runtime_ended message should close the socket after send")
	default:
		t.Fatal("runtime_ended message was not routed to socket")
	}
}

func TestDaemonSocketHubProcessTerminateRoutesToOwningSocket(t *testing.T) {
	machineID := uuid.New()
	processID := uuid.New()
	socket := newTestDaemonSocket(t, &daemonSocket{machineID: machineID})
	hub := &daemonSocketHub{
		byMachine: map[uuid.UUID]*daemonSocket{machineID: socket},
		byRuntime: map[uuid.UUID]*daemonSocket{},
	}
	processPublicID, err := publicID(publicid.KindProcess, processID)
	require.NoError(t, err, "process public id")

	hub.handleProcessTerminate(notifications.WakeupMessage{
		Type:       notifications.WakeupTypeDaemonProcessTerminate,
		MachineID:  machineID,
		ProcessIDs: []uuid.UUID{processID},
	})

	select {
	case outbound := <-socket.send:
		require.Equal(t, daemonprotocol.MessageType("process_terminate"), outbound.msg.Type, "message type")
		require.Equal(t, processPublicID, outbound.msg.ProcessID, "process id")
		require.Equal(t, websocket.StatusCode(0), outbound.closeCode, "process_terminate message should not close the socket")
	default:
		t.Fatal("process_terminate message was not routed to socket")
	}
}

func TestDaemonSocketHubDropsUnencodableInboxMessage(t *testing.T) {
	machineID := uuid.New()
	socket := newTestDaemonSocket(t, &daemonSocket{machineID: machineID})
	hub := &daemonSocketHub{
		byMachine: map[uuid.UUID]*daemonSocket{machineID: socket},
		byRuntime: map[uuid.UUID]*daemonSocket{},
	}
	payload, err := json.Marshal(notifications.DaemonInboxMessage{
		MachineID: machineID,
		Kind:      "future_message",
		Payload:   json.RawMessage(`{"type":"future_message","payload":{"value":true}}`),
	})
	require.NoError(t, err, "marshal inbox message")

	hub.handleInboxPayload(context.Background(), payload)

	select {
	case outbound := <-socket.send:
		t.Fatalf("unencodable inbox message was enqueued: %+v", outbound.msg)
	default:
	}
}

func TestDaemonSocketIgnoresDrainAfterClose(t *testing.T) {
	socket := newTestDaemonSocket(t, &daemonSocket{})
	socket.close(websocket.StatusNormalClosure, "test")

	socket.enqueueDrain()

	socket.workMu.Lock()
	defer socket.workMu.Unlock()
	require.False(t, socket.drainQueued, "closed socket queued drain")
	require.False(t, socket.drainRunning, "closed socket queued drain")
}

func TestDaemonSocketFallbackDrainDelayUsesPlusMinusJitter(t *testing.T) {
	hub := &daemonSocketHub{fallbackDrainInterval: 30 * time.Second, fallbackDrainJitter: 10 * time.Second}
	for _, connectionID := range []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New()} {
		delay := hub.fallbackDrainDelay(connectionID)
		if delay < 20*time.Second || delay >= 40*time.Second {
			t.Fatalf("fallback delay for %q = %s, want [20s, 40s)", connectionID, delay)
		}
	}
}

func TestDaemonSocketRejectsUnknownMessageType(t *testing.T) {
	socket := newTestDaemonSocket(t, &daemonSocket{})
	err := socket.handleMessage(context.Background(), daemonprotocol.Message{Type: "future_message"})
	require.Equal(t, daemonprotocol.ErrorCodeValidationFailed, daemonErrorCode(err), "unknown message error code")
}

func TestDaemonAcceptRejectionsHaveExplicitErrorCodes(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		err  error
		code string
	}{
		{
			name: "process",
			err:  errDaemonProcessOfferUnavailable,
			code: daemonprotocol.ErrorCodeProcessOfferUnavailable,
		},
		{name: "action", err: errDaemonActionOfferUnavailable, code: daemonprotocol.ErrorCodeActionOfferUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, test.code, daemonErrorCode(test.err), "daemon error code")
		})
	}
}

func TestDaemonReportValidationErrorsArePermanentRejects(t *testing.T) {
	now := time.Now().UTC()
	err := validateDaemonReportedEvent(
		daemonReportedEvent{Type: "process_started", ProcessID: "prc_1", ObservedAt: now},
	)
	require.ErrorIs(t, err, errDaemonReportValidation,
		"missing physical start validation error = %v, want errDaemonReportValidation", err)

	err = validateDaemonReportedEvent(daemonReportedEvent{
		Type:            "process_action_failed",
		ProcessID:       "prc_1",
		ProcessActionID: "act_1",
	})
	require.ErrorIs(t, err, errDaemonReportValidation, "validation error = %v, want errDaemonReportValidation", err)
	require.ErrorIs(t, validateDaemonReportedEvent(daemonReportedEvent{
		Type:            daemonprotocol.EventProcessActionApplied,
		ProcessID:       "prc_1",
		ProcessActionID: "act_1",
		ObservedAt:      now,
	}), errDaemonReportValidation, "action observed_at validation error")
	ack := errorResponseForMessage(
		daemonprotocol.Message{
			Type: "report",
			Event: &daemonprotocol.ReportedEvent{
				Type:            "process_action_failed",
				ProcessID:       "prc_1",
				ProcessActionID: "act_1",
			},
		},
		err,
	)
	if ack.Type != "report_ack" ||
		ack.AckStatus != daemonprotocol.AckStatusPermanentReject {
		t.Fatalf("validation ack = %+v, want permanent report ack", ack)
	}

	err = validateDaemonReportedEvent(daemonReportedEvent{
		Type:      "process_finished",
		ProcessID: "prc_1",
		State:     daemonprotocol.ProcessStateFailed,
		EndedAt:   time.Now().UTC(),
	})
	require.ErrorIs(t, err, errDaemonReportValidation, "process validation error = %v, want errDaemonReportValidation",
		err)
	require.NoError(t, validateDaemonReportedEvent(daemonReportedEvent{
		Type:            daemonprotocol.EventProcessFinished,
		ProcessID:       "prc_1",
		State:           daemonprotocol.ProcessStateFailed,
		StateReasonCode: "start_failed",
	}), "pre-start failure without physical end was rejected")
	require.ErrorIs(t, validateDaemonReportedEvent(daemonReportedEvent{
		Type:            daemonprotocol.EventProcessFinished,
		ProcessID:       "prc_1",
		State:           daemonprotocol.ProcessStateFailed,
		StateReasonCode: "start_failed",
		ObservedAt:      now,
	}), errDaemonReportValidation, "terminal observed_at validation error")
	require.ErrorIs(t, validateDaemonReportedEvent(daemonReportedEvent{
		Type:      daemonprotocol.EventProcessFinished,
		ProcessID: "prc_1",
		State:     daemonprotocol.ProcessStateExited,
	}), errDaemonReportValidation, "exit without physical end error")
	err = validateDaemonReportedEvent(daemonReportedEvent{
		Type:      "process_finished",
		ProcessID: "prc_1",
		State:     daemonprotocol.ProcessStateExited,
		StartedAt: now.Add(time.Second),
		EndedAt:   now,
	})
	require.ErrorIs(t, err, errDaemonReportValidation,
		"reversed process source times error = %v, want errDaemonReportValidation", err)

	err = (&daemonSocket{}).handleReport(context.Background(), daemonprotocol.Message{Type: "report"})
	require.ErrorIs(t, err, errDaemonReportValidation, "nil event report error = %v, want errDaemonReportValidation", err)
	ack = errorResponseForMessage(daemonprotocol.Message{Type: "report"}, err)
	require.Equal(t, daemonprotocol.AckStatusPermanentReject, ack.AckStatus, "nil event ack = %+v, want permanent reject",
		ack)

	_, err = (&Server{}).applyDaemonReportedEventForMachineWithContext(
		context.Background(),
		executionstore.DaemonRuntimeAuthority{},
		daemonReportedEvent{
			Type:       "process_started",
			ProcessID:  "not-a-process-id",
			ObservedAt: time.Now().UTC(),
		},
		errors.New("missing"),
	)
	require.ErrorIs(t, err, errDaemonReportValidation, "bad process id report error = %v, want errDaemonReportValidation",
		err)
}

func TestDaemonProcessReportRejectsMissingExecutionGrant(t *testing.T) {
	t.Parallel()
	cleanupOnly, err := (&Server{}).applyDaemonReportedEventForProcess(
		context.Background(),
		executionstore.DaemonRuntimeAuthority{
			OrgID:           testHTTPID(1),
			MachineID:       testHTTPID(2),
			DaemonRuntimeID: testHTTPID(3),
			DaemonTokenID:   testHTTPID(4),
		},
		executionstore.ProcessRecord{State: executionstore.ProcessStateFailed},
		daemonReportedEvent{Type: "process_started", ProcessID: "prc_never_granted", StartedAt: time.Now().UTC()},
		errors.New("missing process"),
	)
	require.False(t, cleanupOnly, "never-granted process report cleanup_only")
	require.ErrorIs(t, err, errDaemonReportValidation, "never-granted process report cleanup_only")
	require.Contains(t, err.Error(), "process was not accepted", "never-granted process report cleanup_only")
}

func TestDaemonReportConstraintErrorsArePermanentRejects(t *testing.T) {
	t.Parallel()

	require.Equal(t, daemonprotocol.AckStatusPermanentReject, daemonAckStatus(storeerr.ErrProcessExecutionNotGranted),
		"ungranted process report ack status")

	for _, code := range []string{"23502", "23514"} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			err := fmt.Errorf("store daemon report: %w", &pgconn.PgError{Code: code})
			require.Equal(t, daemonprotocol.AckStatusPermanentReject, daemonAckStatus(err), "daemon report ack status")
		})
	}

	invalidText := storeerr.InvalidRequest(fmt.Errorf("tool result content block 0: %w",
		dbsafe.Text("before\x00after")))
	require.Equal(t, daemonprotocol.AckStatusPermanentReject, daemonAckStatus(invalidText), "invalid text ack status")
	require.Equal(t, daemonprotocol.ErrorCodeValidationFailed, daemonErrorCode(invalidText), "invalid text error code")

	transient := &pgconn.PgError{Code: "40001"}
	require.Equal(t, daemonprotocol.AckStatusTransientError, daemonAckStatus(transient), "transaction retry ack status")

	runtimeLoss := errors.Join(fmt.Errorf("store daemon report: %w", storeerr.ErrDaemonRuntimeUnregistered),
		&pgconn.PgError{Code: "23514"})
	require.Equal(t, daemonprotocol.AckStatusTransientError, daemonAckStatus(runtimeLoss), "runtime loss ack status")
}

func TestDaemonSocketLeaseRenewalDecision(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	socket := newTestDaemonSocket(t,
		&daemonSocket{server: &Server{daemonRuntimeLeaseDuration: executionstore.DaemonRuntimeLeaseDuration}})
	require.True(t, socket.shouldRenewDaemonRuntimeLease(now, "{}"), "unknown lease should renew")

	socket.leaseRenewAfter = now.Add(time.Minute)
	socket.observedPlatform = "{}"
	require.False(t, socket.shouldRenewDaemonRuntimeLease(now.Add(30*time.Second), "{}"),
		"fresh unchanged lease should not renew")
	require.True(t, socket.shouldRenewDaemonRuntimeLease(now.Add(30*time.Second),
		`{"os":"darwin"}`), "observed platform change should renew")
	require.True(t, socket.shouldRenewDaemonRuntimeLease(now.Add(time.Minute), "{}"), "half-spent lease should renew")
}
