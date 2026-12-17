package statedb

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/processaction"
	"github.com/stretchr/testify/require"
	sqlite3 "modernc.org/sqlite"
)

const (
	testInstallation = "ins_test"
	testMachine      = "mch_test"
)

func TestEmptyCollectionsAreNil(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, _ := openTestStore(t)

	processes, err := store.Processes(ctx)
	require.NoError(t, err)
	require.Nil(t, processes, "processes")

	actions, err := store.Actions(ctx, "prc_missing")
	require.NoError(t, err)
	require.Nil(t, actions, "actions")

	reports, err := store.DeliveryCandidates(ctx, 0, 1000)
	require.NoError(t, err)
	require.Nil(t, reports, "delivery candidates")

	reports, err = store.ReportsForProcess(ctx, "prc_missing")
	require.NoError(t, err)
	require.Nil(t, reports, "process reports")
}

func TestDatabaseFullHasTypedCause(t *testing.T) {
	t.Parallel()

	store, _ := openTestStore(t)
	ctx := context.Background()
	if _, err := store.db.ExecContext(ctx, "CREATE TABLE storage_fill (body BLOB NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	var pages int
	require.NoError(t, store.db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages))
	if _, err := store.db.ExecContext(ctx, "PRAGMA max_page_count = "+strconv.Itoa(pages)); err != nil {
		t.Fatal(err)
	}
	_, err := store.db.ExecContext(ctx, "INSERT INTO storage_fill(body) VALUES (zeroblob(10485760))")
	classified := dbError("fill state database", err)
	require.Error(t, err, "database full error")
	require.ErrorIs(t, classified, ErrFull, "database full error")
	var sqliteErr *sqlite3.Error
	require.ErrorAs(t, classified, &sqliteErr, "database full error lost SQLite cause: %v", classified)
}

func TestDeleteRejectedPreparationRequiresExactUngrantedIdentity(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, _ := openTestStore(t)
	require.NoError(t, store.DeleteRejectedPreparationAfterArtifacts(ctx, "prc_missing_rejected_cleanup",
		"supervisor-instance-missing-rejected-cleanup"), "idempotent missing cleanup")
	process := Process{
		ProcessID:            "prc_rejected_cleanup_identity",
		SupervisorInstanceID: "supervisor-instance-rejected-cleanup",
		SupervisorToken:      "supervisor-token-rejected-cleanup",
	}
	require.NoError(t, store.ReserveProcess(ctx, process))
	require.NoError(t, store.MarkPrepared(ctx, process.ProcessID, process.SupervisorInstanceID))
	require.ErrorIs(t, store.DeleteRejectedPreparationAfterArtifacts(ctx, process.ProcessID,
		"supervisor-instance-replacement"), ErrSupervisorIdentityMismatch, "replacement cleanup error")
	require.NoError(t, store.MarkAccepted(ctx, process.ProcessID, process.SupervisorInstanceID))
	require.ErrorIs(t, store.DeleteRejectedPreparationAfterArtifacts(ctx, process.ProcessID,
		process.SupervisorInstanceID), ErrStateConflict, "accepted cleanup error")
	require.NoError(t, store.DeleteStorageExhaustedAfterArtifacts(ctx, process.ProcessID, process.SupervisorInstanceID))
	if _, found, err := store.Process(ctx, process.ProcessID); err != nil || found {
		t.Fatalf("process after accepted cleanup: found=%t err=%v", found, err)
	}
}

func TestProcessCrossesExecutionBoundaryOnce(t *testing.T) {
	ctx := context.Background()
	store, path := openTestStore(t)
	process := Process{
		ProcessID:            "prc_one",
		SupervisorInstanceID: "supervisor-instance-one",
		SupervisorToken:      "supervisor-token-one",
	}
	require.NoError(t, store.ReserveProcess(ctx, process))
	require.NoError(t, store.ReserveProcess(ctx, process), "idempotent reservation")
	require.NoError(t, store.ReserveProcess(ctx, Process{
		ProcessID:            "prc_two",
		SupervisorInstanceID: "supervisor-instance-two",
		SupervisorToken:      "supervisor-token-two",
	}), "reserve independent process")

	supervisor := openTestSupervisor(t, path, process)
	_, err := supervisor.AuthorizeSpawnOnce(ctx)
	require.ErrorIs(t, err, ErrStateConflict, "execution before accept error = %v, want conflict", err)
	require.NoError(t, store.MarkPrepared(ctx, process.ProcessID, process.SupervisorInstanceID))
	require.NoError(t, store.MarkAccepted(ctx, process.ProcessID, process.SupervisorInstanceID))
	execute, err := supervisor.AuthorizeSpawnOnce(ctx)
	require.NoError(t, err)
	require.True(t, execute, "first execution commit did not grant the physical boundary")
	execute, err = supervisor.AuthorizeSpawnOnce(ctx)
	require.NoError(t, err)
	require.False(t, execute, "execution replay granted the physical boundary twice")
	require.NoError(t, supervisor.RecordSpawned(ctx, "process_group", "123"))

	started := processReport(process.ProcessID, ReportProcessStarted, "process_started", nil)
	first, err := supervisor.FreezeStartedReport(ctx, started)
	require.NoError(t, err)
	replayed, err := supervisor.FreezeStartedReport(ctx, started)
	require.NoError(t, err)
	require.NotEmpty(t, first.ID, "canonical report IDs")
	require.Equal(t, first.ID, replayed.ID, "canonical report IDs")
	changed := started
	changed.Body = append([]byte(nil), started.Body...)
	changed.Body = []byte(strings.Replace(string(changed.Body), `"output":""`, `"output":"changed"`, 1))
	_, err = supervisor.FreezeStartedReport(ctx, changed)
	require.ErrorIs(t, err, ErrStateConflict, "changed frozen report error")

	stored, found, err := store.Process(ctx, process.ProcessID)
	require.NoError(t, err, "read process")
	require.True(t, found, "read process")
	require.True(t, stored.ExecCommitted, "stored process = %+v", stored)
	require.Equal(t, "process_group", stored.ContainmentKind, "stored process = %+v", stored)
	require.Equal(t, "123", stored.ContainmentID, "stored process = %+v", stored)
}

func TestFrozenReportMustFitDaemonWireEnvelope(t *testing.T) {
	t.Parallel()

	_, _, process, supervisor := runningTestProcess(t)
	report := Report{ID: newReportID(), ProcessID: process.ProcessID, Kind: ReportProcessTerminal}
	event := daemonprotocol.ReportedEvent{
		Type:               "process_finished",
		ProcessID:          report.ProcessID,
		State:              "unknown",
		StateReasonCode:    "wire_limit",
		StateReasonMessage: "x",
		EndedAt:            time.Now().UTC(),
		Result:             json.RawMessage(`{"ok":false}`),
	}
	baseBody, err := json.Marshal(event)
	require.NoError(t, err)
	baseWire, err := json.Marshal(daemonprotocol.Message{Type: "report", ReportID: report.ID, Event: &event})
	require.NoError(t, err)
	envelopeBytes := len(baseWire) - len(baseBody)
	messageBytes := daemonprotocol.MaxMessageBytes -
		len(baseBody) -
		envelopeBytes +
		2
	require.Greater(t, messageBytes, 1, "invalid report wire test budget")

	event.StateReasonMessage = strings.Repeat("x", messageBytes-1)
	report.Body, err = json.Marshal(event)
	require.NoError(t, err)
	require.NoError(t, validateReportWireEnvelope(report), "maximum-sized report envelope")

	event.StateReasonMessage += "x"
	report.Body, err = json.Marshal(event)
	require.NoError(t, err)
	err = validateReportWireEnvelope(report)
	require.Error(t, err, "oversized report envelope error")
	require.Contains(t, err.Error(), "frozen report envelope", "oversized report envelope error")
	report.ID = ""
	_, err = supervisor.FreezeTerminalReport(context.Background(), report)
	require.ErrorIs(t, err, ErrStateConflict, "oversized report freeze error")
}

func TestMaximumProcessObservationFitsDaemonReportEnvelopes(t *testing.T) {
	t.Parallel()

	// NUL has the largest JSON expansion of any valid UTF-8 byte, making this
	// the maximum-shaped wire envelope.
	result, err := json.Marshal(map[string]any{
		"ok":          true,
		"state":       "exited",
		"exit_code":   0,
		"output":      strings.Repeat("\x00", processaction.MaxObservationBytes),
		"cursor":      0,
		"next_cursor": processaction.MaxObservationBytes,
		"truncated":   false,
		"done":        true,
		"error":       "",
	})
	require.NoError(t, err)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name   string
		report Report
		event  daemonprotocol.ReportedEvent
	}{
		{
			name: "process terminal",
			report: Report{
				ID:        newReportID(),
				ProcessID: "prc_aaaaaaaaaaaaaaaaaaaaaaaaaa",
				Kind:      ReportProcessTerminal,
			},
			event: daemonprotocol.ReportedEvent{
				Type:      "process_finished",
				ProcessID: "prc_aaaaaaaaaaaaaaaaaaaaaaaaaa",
				State:     "exited",
				Result:    result,
				StartedAt: now,
				EndedAt:   now,
			},
		},
		{
			name: "action terminal",
			report: Report{
				ID:        newReportID(),
				ProcessID: "prc_aaaaaaaaaaaaaaaaaaaaaaaaaa",
				ActionID:  "pac_aaaaaaaaaaaaaaaaaaaaaaaaaa",
				Kind:      ReportActionTerminal,
			},
			event: daemonprotocol.ReportedEvent{
				Type:            "process_action_applied",
				ProcessID:       "prc_aaaaaaaaaaaaaaaaaaaaaaaaaa",
				ProcessActionID: "pac_aaaaaaaaaaaaaaaaaaaaaaaaaa",
				Result:          result,
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			body, err := json.Marshal(test.event)
			require.NoError(t, err)
			test.report.Body = body
			require.NoError(t, validateReportWireEnvelope(test.report), "maximum process observation exceeds report wire limit")
		})
	}
}

func TestFrozenOutputCapCountsReplacementSymbolsAsRawBytes(t *testing.T) {
	t.Parallel()

	for _, symbol := range []string{processaction.NULSymbol, processaction.InvalidUTF8Symbol} {
		testFrozenOutputCapCountsSymbolAsRawByte(t, symbol)
	}
}

func testFrozenOutputCapCountsSymbolAsRawByte(t *testing.T, symbol string) {
	t.Helper()
	report := func(rawBytes int) Report {
		result, err := json.Marshal(map[string]any{
			"output":      strings.Repeat(symbol, rawBytes),
			"cursor":      0,
			"next_cursor": rawBytes,
		})
		require.NoError(t, err)
		body, err := json.Marshal(daemonprotocol.ReportedEvent{
			Type:            "process_action_applied",
			ProcessID:       "prc_aaaaaaaaaaaaaaaaaaaaaaaaaa",
			ProcessActionID: "pac_aaaaaaaaaaaaaaaaaaaaaaaaaa",
			Result:          result,
		})
		require.NoError(t, err)
		return Report{
			ID:        newReportID(),
			ProcessID: "prc_aaaaaaaaaaaaaaaaaaaaaaaaaa",
			ActionID:  "pac_aaaaaaaaaaaaaaaaaaaaaaaaaa",
			Kind:      ReportActionTerminal,
			Body:      body,
		}
	}
	maximum := report(processaction.MaxObservationBytes)
	require.NoError(t, validateReport(maximum))
	require.NoError(t, validateReportWireEnvelope(maximum))
	if err := validateReport(
		report(processaction.MaxObservationBytes + 1),
	); err == nil || !strings.Contains(err.Error(), "frozen process output") {
		t.Fatalf("oversized %q output error = %v", symbol, err)
	}
}

func TestApplyOnceUsesOnePreEffectBoundaryAndSequenceFrontier(
	t *testing.T,
) {
	ctx := context.Background()
	store, _, process, supervisor := runningTestProcess(t)
	first := Action{ID: "act_write", ProcessID: process.ProcessID, Kind: "write", Seq: 1}
	decision, _, err := supervisor.ApplyOnce(ctx, first)
	require.NoError(t, err, "first apply")
	require.Equal(t, ApplyExecute, decision, "first apply")
	decision, _, err = supervisor.ApplyOnce(ctx, first)
	require.NoError(t, err, "apply across marked boundary")
	require.Equal(t, ApplyOutcomeUnknown, decision, "apply across marked boundary")

	report := actionReport(first, nil)
	frozen, err := supervisor.FreezeActionReport(ctx, first.ID, report)
	require.NoError(t, err)
	decision, replayed, err := supervisor.ApplyOnce(ctx, first)
	require.NoError(t, err, "reported replay report=%+v", replayed)
	require.Equal(t, ApplyAlreadyReported, decision, "reported replay report=%+v", replayed)
	require.Equal(t, frozen.ID, replayed.ID, "reported replay report=%+v", replayed)

	second := Action{ID: "act_interrupt", ProcessID: process.ProcessID, Kind: "interrupt", Seq: 2}
	decision, _, err = supervisor.ApplyOnce(ctx, second)
	require.NoError(t, err, "out-of-order apply")
	require.Equal(t, ApplyBlocked, decision, "out-of-order apply")
	require.NoError(t, store.AcknowledgeReport(ctx, frozen.ID))
	if _, found, err := store.Action(ctx, first.ID); err != nil || found {
		t.Fatalf("acknowledged action remains: found=%t err=%v", found, err)
	}
	afterAck, _, err := store.Process(ctx, process.ProcessID)
	require.NoError(t, err)
	require.Equal(t, int64(1), afterAck.ResolvedActionSeq, "process after action ack = %+v", afterAck)

	decision, _, err = supervisor.ApplyOnce(ctx, first)
	require.NoError(t, err, "compacted replay")
	require.Equal(t, ApplyAlreadyResolved, decision, "compacted replay")
	decision, _, err = supervisor.ApplyOnce(ctx, second)
	require.NoError(t, err, "next action apply")
	require.Equal(t, ApplyExecute, decision, "next action apply")
}

func TestEffectDecisionZeroValuesDoNotAuthorizeWork(t *testing.T) {
	t.Parallel()

	require.NotEqual(t, ApplyExecute, ApplyDecision(0), "zero apply decision authorizes an effect")
	require.NotEqual(t, NoEffectRecorded, NoEffectDecision(0), "zero no-effect decision records an outcome")
}

func TestActionEffectAndNoEffectResolutionCompeteAtomically(t *testing.T) {
	ctx := context.Background()
	store, path, process, applySupervisor := runningTestProcess(t)
	noEffectSupervisor := openTestSupervisor(t, path, process)
	action := Action{ID: "act_write", ProcessID: process.ProcessID, Kind: "write", Seq: 1}
	report := actionReportWithType(action, "process_action_failed", nil)

	start := make(chan struct{})
	var wait sync.WaitGroup
	var applyDecision ApplyDecision
	var noEffectDecision NoEffectDecision
	var applyErr, noEffectErr error
	wait.Add(2)
	go func() {
		defer wait.Done()
		<-start
		applyDecision, _, applyErr = applySupervisor.ApplyOnce(ctx, action)
	}()
	go func() {
		defer wait.Done()
		<-start
		noEffectDecision, _, noEffectErr =
			noEffectSupervisor.RecordActionWithoutEffect(ctx, action, report)
	}()
	close(start)
	wait.Wait()
	require.NoError(t, applyErr, "apply error")
	require.NoError(t, noEffectErr, "apply error")
	switch {
	case applyDecision == ApplyExecute &&
		noEffectDecision == NoEffectLostToApply:
	case applyDecision == ApplyAlreadyReported &&
		(noEffectDecision == NoEffectRecorded ||
			noEffectDecision == NoEffectAlreadyReported):
	default:
		t.Fatalf("apply decision=%v no-effect decision=%v, no single boundary winner", applyDecision, noEffectDecision)
	}

	stored, found, err := store.Action(ctx, action.ID)
	require.NoError(t, err, "read action boundary")
	require.True(t, found, "read action boundary")
	_, reportFound, err := store.ReportBySlot(ctx, ReportActionTerminal, process.ProcessID, action.ID)
	require.NoError(t, err)
	require.NotEqual(t, reportFound, stored.EffectCommitted, "effect_committed")
}

func TestIndependentSupervisorsSerializeWritesAcrossProcesses(t *testing.T) {
	ctx := context.Background()
	store, path := openTestStore(t)
	processes := make([]Process, 4)
	for index := range processes {
		process := Process{
			ProcessID:            fmt.Sprintf("prc_multiprocess_%d", index),
			SupervisorInstanceID: fmt.Sprintf("supervisor-instance-multiprocess-%d", index),
			SupervisorToken:      fmt.Sprintf("supervisor-token-multiprocess-%d", index),
		}
		processes[index] = process
		require.NoError(t, store.ReserveProcess(ctx, process))
		require.NoError(t, store.MarkPrepared(ctx, process.ProcessID, process.SupervisorInstanceID))
		require.NoError(t, store.MarkAccepted(ctx, process.ProcessID, process.SupervisorInstanceID))
	}

	type child struct {
		command *exec.Cmd
		gate    io.WriteCloser
		stdout  bytes.Buffer
		stderr  bytes.Buffer
		ready   chan struct{}
		done    chan struct{}
	}
	children := make([]*child, len(processes))
	for index := range processes {
		process := processes[index]
		command := exec.Command(os.Args[0], "-test.run=^TestStateDBSubprocessWriterHelper$")
		command.Env = append(os.Environ(), "OMNARA_STATE_DB_WRITER_HELPER=1", "OMNARA_STATE_DB_WRITER_PATH="+path,
			"OMNARA_STATE_DB_WRITER_PROCESS="+process.ProcessID,
			"OMNARA_STATE_DB_WRITER_SUPERVISOR_INSTANCE_ID="+process.SupervisorInstanceID,
			"OMNARA_STATE_DB_WRITER_SUPERVISOR_TOKEN="+process.SupervisorToken)
		gate, err := command.StdinPipe()
		require.NoError(t, err)
		stdout, err := command.StdoutPipe()
		require.NoError(t, err)
		children[index] = &child{
			command: command,
			gate:    gate,
			ready:   make(chan struct{}),
			done:    make(chan struct{}),
		}
		command.Stderr = &children[index].stderr
		require.NoError(t, command.Start())
		go func(c *child) {
			defer close(c.done)
			if _, err := io.ReadFull(stdout, make([]byte, 1)); err != nil {
				return
			}
			close(c.ready)
			_, _ = io.Copy(&c.stdout, stdout)
		}(children[index])
	}
	for index := range children {
		select {
		case <-children[index].ready:
		case <-children[index].done:
			for kill := range children {
				_ = children[kill].command.Process.Kill()
			}
			for wait := range children {
				<-children[wait].done
				_ = children[wait].command.Wait()
			}
			t.Fatalf("subprocess writer %d did not reach the concurrency gate\n%s%s", index,
				children[index].stdout.String(), children[index].stderr.String())
		}
	}
	for index := range children {
		require.NoError(t, children[index].gate.Close())
	}
	waitErrors := make([]error, len(children))
	for index := range children {
		<-children[index].done
		waitErrors[index] = children[index].command.Wait()
	}
	for index, err := range waitErrors {
		if err != nil {
			t.Fatalf("subprocess writer %d: %v\n%s%s", index, err, children[index].stdout.String(),
				children[index].stderr.String())
		}
	}
	for _, process := range processes {
		actions, err := store.Actions(ctx, process.ProcessID)
		require.NoError(t, err)
		require.Len(t, actions, 1, "process %s", process.ProcessID)
		require.Equal(t, "act_"+process.ProcessID, actions[0].ID, "process %s", process.ProcessID)
	}
}

func TestStateDBSubprocessWriterHelper(t *testing.T) {
	if os.Getenv("OMNARA_STATE_DB_WRITER_HELPER") != "1" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	process := Process{
		ProcessID:            os.Getenv("OMNARA_STATE_DB_WRITER_PROCESS"),
		SupervisorInstanceID: os.Getenv("OMNARA_STATE_DB_WRITER_SUPERVISOR_INSTANCE_ID"),
		SupervisorToken:      os.Getenv("OMNARA_STATE_DB_WRITER_SUPERVISOR_TOKEN"),
	}
	supervisor, err := OpenSupervisor(ctx, os.Getenv("OMNARA_STATE_DB_WRITER_PATH"), testInstallation, testMachine,
		process.ProcessID, process.SupervisorInstanceID, process.SupervisorToken)
	require.NoError(t, err)
	defer supervisor.Close()
	_, err = os.Stdout.Write([]byte{1})
	require.NoError(t, err)
	if _, err := os.Stdin.Read(make([]byte, 1)); err != nil &&
		!errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	execute, err := supervisor.AuthorizeSpawnOnce(ctx)
	require.NoError(t, err, "commit execution")
	require.True(t, execute, "commit execution")
	require.NoError(t, supervisor.RecordSpawned(ctx, "process_group", strconv.Itoa(os.Getpid())))
	action := Action{
		ID:        "act_" + process.ProcessID,
		ProcessID: process.ProcessID,
		Kind:      "write",
		Seq:       1,
	}
	decision, _, err := supervisor.ApplyOnce(ctx, action)
	require.NoError(t, err, "apply")
	require.Equal(t, ApplyExecute, decision, "apply")
	_, err = supervisor.FreezeActionReport(ctx, action.ID, actionReport(action, nil))
	require.NoError(t, err)
}

func TestReportValidationRejectsSemanticallyInvalidEvidence(t *testing.T) {
	now := time.Date(2026, 7, 27, 12, 0, 0, 0, time.UTC)
	report := func(
		kind ReportKind,
		event daemonprotocol.ReportedEvent,
	) Report {
		body, err := json.Marshal(event)
		require.NoError(t, err)
		return Report{ProcessID: event.ProcessID, ActionID: event.ProcessActionID, Kind: kind, Body: body}
	}
	tests := []struct {
		name   string
		report Report
	}{
		{
			name: "started kind with terminal event",
			report: report(ReportProcessStarted, daemonprotocol.ReportedEvent{
				Type:      "process_finished",
				ProcessID: "prc_invalid",
				State:     "exited",
				EndedAt:   now,
			}),
		},
		{
			name: "started observation before physical start",
			report: report(ReportProcessStarted, daemonprotocol.ReportedEvent{
				Type:       "process_started",
				ProcessID:  "prc_invalid",
				StartedAt:  now.Add(time.Second),
				ObservedAt: now,
			}),
		},
		{
			name: "terminal end before physical start",
			report: report(ReportProcessTerminal, daemonprotocol.ReportedEvent{
				Type:      "process_finished",
				ProcessID: "prc_invalid",
				State:     "exited",
				StartedAt: now.Add(time.Second),
				EndedAt:   now,
			}),
		},
		{
			name: "exited process without physical end",
			report: report(ReportProcessTerminal, daemonprotocol.ReportedEvent{
				Type:      "process_finished",
				ProcessID: "prc_invalid",
				State:     "exited",
			}),
		},
		{
			name: "failed process with physical start but no end",
			report: report(ReportProcessTerminal, daemonprotocol.ReportedEvent{
				Type:            "process_finished",
				ProcessID:       "prc_invalid",
				State:           "failed",
				StateReasonCode: "wait_failed",
				StartedAt:       now,
			}),
		},
		{
			name: "terminal process with running state",
			report: report(ReportProcessTerminal, daemonprotocol.ReportedEvent{
				Type:      "process_finished",
				ProcessID: "prc_invalid",
				State:     "running",
				EndedAt:   now,
			}),
		},
		{
			name: "unknown process without reason",
			report: report(ReportProcessTerminal, daemonprotocol.ReportedEvent{
				Type:      "process_finished",
				ProcessID: "prc_invalid",
				State:     "unknown",
				EndedAt:   now,
			}),
		},
		{
			name: "action with observation time",
			report: report(ReportActionTerminal, daemonprotocol.ReportedEvent{
				Type:            "process_action_applied",
				ProcessID:       "prc_invalid",
				ProcessActionID: "act_invalid",
				ObservedAt:      now,
			}),
		},
		{
			name: "unknown action without reason",
			report: report(ReportActionTerminal, daemonprotocol.ReportedEvent{
				Type:            "process_action_unknown",
				ProcessID:       "prc_invalid",
				ProcessActionID: "act_invalid",
			}),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Error(t, validateReport(test.report), "semantically invalid report was accepted: %+v", test.report)
		})
	}
}

func TestReportValidationAcceptsTerminalEvidenceWithoutUnobservedEnd(t *testing.T) {
	tests := []daemonprotocol.ReportedEvent{
		{
			Type:            daemonprotocol.EventProcessFinished,
			ProcessID:       "prc_failed_before_start",
			State:           daemonprotocol.ProcessStateFailed,
			StateReasonCode: "start_failed",
		},
		{
			Type:            daemonprotocol.EventProcessFinished,
			ProcessID:       "prc_unknown_end",
			State:           daemonprotocol.ProcessStateUnknown,
			StateReasonCode: "local_process_unrecoverable",
		},
	}
	for _, event := range tests {
		body, err := json.Marshal(event)
		require.NoError(t, err)
		require.NoError(t, validateReport(Report{
			ProcessID: event.ProcessID,
			Kind:      ReportProcessTerminal,
			Body:      body,
		}), "terminal evidence for %s was rejected", event.ProcessID)
	}
}

func TestTerminalClosureRetainsEvidenceUntilBothAuthoritiesRelease(
	t *testing.T,
) {
	ctx := context.Background()
	store, _, process, supervisor := acceptedTestProcess(t)
	terminal, err := supervisor.FreezeTerminalReport(ctx,
		processReport(process.ProcessID, ReportProcessTerminal, "process_finished", nil))
	require.NoError(t, err)
	require.ErrorIs(t, supervisor.MarkLocalClosed(ctx), ErrClosureBlocked, "closure before containment error")
	require.NoError(t, supervisor.MarkContainmentEmpty(ctx))
	require.NoError(t, supervisor.MarkLocalClosed(ctx))
	require.ErrorIs(t, store.DeleteClosedAfterArtifacts(ctx, process.ProcessID,
		process.SupervisorInstanceID), ErrClosureBlocked, "cleanup before server release error")
	require.NoError(t, store.AcknowledgeReport(ctx, terminal.ID))
	require.NoError(t, store.DeleteClosedAfterArtifacts(ctx, process.ProcessID, process.SupervisorInstanceID))
	require.NoError(t, store.DeleteClosedAfterArtifacts(ctx, process.ProcessID,
		process.SupervisorInstanceID), "idempotent row-last cleanup")
}

func TestPermanentRejectionRetainsEvidence(t *testing.T) {
	ctx := context.Background()
	store, _, process, supervisor := acceptedTestProcess(t)
	terminal, err := supervisor.FreezeTerminalReport(ctx,
		processReport(process.ProcessID, ReportProcessTerminal, "process_finished", nil))
	require.NoError(t, err)
	require.NoError(t, supervisor.MarkContainmentEmpty(ctx))
	require.NoError(t, supervisor.MarkLocalClosed(ctx))
	require.NoError(t, store.RejectReport(ctx, terminal.ID, "validation_failed", "bad report"))
	stored, found, err := store.ReportBySlot(ctx, terminal.Kind, terminal.ProcessID, terminal.ActionID)
	require.NoError(t, err, "read rejected report")
	require.True(t, found, "read rejected report")
	require.Equal(t, ReportRejected, stored.State, "rejected report = %+v", stored)
	require.Equal(t, terminal.ID, stored.ID, "rejected report = %+v", stored)
	require.Equal(t, string(terminal.Body), string(stored.Body), "rejected report = %+v", stored)
}

func TestReleaseMissingAcceptedActionAdvancesFrontier(t *testing.T) {
	ctx := context.Background()
	store, _, process, supervisor := runningTestProcess(t)
	require.NoError(t, store.ReleaseAction(ctx, process.ProcessID, process.SupervisorInstanceID, "act_missing", 1))
	action := Action{ID: "act_next", ProcessID: process.ProcessID, Kind: "write", Seq: 2}
	decision, _, err := supervisor.ApplyOnce(ctx, action)
	require.NoError(t, err, "apply after released absence")
	require.Equal(t, ApplyExecute, decision, "apply after released absence")
}

func TestReleaseMissingLaterActionPreservesEarlierEvidence(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, _, process, supervisor := runningTestProcess(t)
	first := Action{
		ID:        "act_pending_predecessor",
		ProcessID: process.ProcessID,
		Kind:      "write",
		Seq:       1,
	}
	if decision, _, err := supervisor.ApplyOnce(ctx, first); err != nil || decision != ApplyExecute {
		t.Fatalf("apply predecessor: decision=%v err=%v", decision, err)
	}
	report, err := supervisor.FreezeActionReport(ctx, first.ID, actionReport(first, nil))
	require.NoError(t, err)

	require.NoError(t, store.ReleaseAction(ctx, process.ProcessID, process.SupervisorInstanceID, "act_never_received",
		2))
	stored, found, err := store.Process(ctx, process.ProcessID)
	require.NoError(t, err, "read process")
	require.True(t, found, "read process")
	require.Equal(t, int64(0), stored.ResolvedActionSeq, "missing later action advanced frontier to")
	if _, found, err := store.Action(ctx, first.ID); err != nil || !found {
		t.Fatalf("predecessor action state: found=%t err=%v", found, err)
	}
	if storedReport, found, err := store.ReportBySlot(ctx, report.Kind, report.ProcessID,
		report.ActionID); err != nil || !found || storedReport.ID != report.ID {
		t.Fatalf("predecessor evidence: found=%t report=%+v err=%v", found, storedReport, err)
	}
	require.NoError(t, store.AcknowledgeReport(ctx, report.ID))
	stored, found, err = store.Process(ctx, process.ProcessID)
	require.NoError(t, err, "read process after acknowledgement")
	require.True(t, found, "read process after acknowledgement")
	require.Equal(t, first.Seq, stored.ResolvedActionSeq, "frontier after predecessor acknowledgement")
}

func TestReleaseActionCannotAdvanceAcrossDifferentSequenceOwner(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, _, process, supervisor := runningTestProcess(t)
	action := Action{ID: "act_sequence_owner", ProcessID: process.ProcessID, Kind: "write", Seq: 1}
	if decision, _, err := supervisor.ApplyOnce(ctx, action); err != nil || decision != ApplyExecute {
		t.Fatalf("apply sequence owner: decision=%v err=%v", decision, err)
	}
	require.ErrorIs(t, store.ReleaseAction(ctx, process.ProcessID, process.SupervisorInstanceID, "act_wrong_identity",
		action.Seq), ErrStateConflict, "release different sequence owner error")
	stored, found, err := store.Process(ctx, process.ProcessID)
	require.NoError(t, err, "read process")
	require.True(t, found, "read process")
	require.Equal(t, int64(0), stored.ResolvedActionSeq, "conflicting release advanced frontier to")
	if _, found, err := store.Action(ctx, action.ID); err != nil || !found {
		t.Fatalf("sequence owner after conflicting release: found=%t err=%v", found, err)
	}
}

func TestOrderedDeliveryCompactsAbsentActionPrefix(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, _, process, supervisor := runningTestProcess(t)
	action := Action{
		ID:        "act_after_absent_prefix",
		ProcessID: process.ProcessID,
		Kind:      "write",
		Seq:       3,
	}
	decision, _, err := supervisor.ApplyOnce(ctx, action)
	require.NoError(t, err, "apply after absent prefix")
	require.Equal(t, ApplyExecute, decision, "apply after absent prefix")
	stored, found, err := store.Process(ctx, process.ProcessID)
	require.NoError(t, err, "read process")
	require.True(t, found, "read process")
	require.Equal(t, int64(2), stored.ResolvedActionSeq, "resolved action frontier")
}

func TestReleaseActionCannotDeleteFrozenEvidence(t *testing.T) {
	ctx := context.Background()
	store, _, process, supervisor := runningTestProcess(t)
	action := Action{ID: "act_frozen", ProcessID: process.ProcessID, Kind: "write", Seq: 1}
	if decision, _, err := supervisor.ApplyOnce(ctx, action); err != nil || decision != ApplyExecute {
		t.Fatalf("apply: decision=%v err=%v", decision, err)
	}
	report, err := supervisor.FreezeActionReport(ctx, action.ID, actionReport(action, nil))
	require.NoError(t, err)

	err = store.ReleaseAction(ctx, process.ProcessID, process.SupervisorInstanceID, action.ID, action.Seq)
	require.ErrorIs(t, err, ErrStateConflict, "release frozen action error = %v, want conflict", err)
	if _, found, err := store.Action(ctx, action.ID); err != nil || !found {
		t.Fatalf("frozen action survived release: found=%t err=%v", found, err)
	}
	if stored, found, err := store.ReportBySlot(ctx, report.Kind, report.ProcessID,
		report.ActionID); err != nil || !found || stored.ID != report.ID ||
		stored.State != ReportPending {
		t.Fatalf("frozen evidence survived release: found=%t report=%+v err=%v", found, stored, err)
	}
}

func TestPragmasApplyToReplacementConnections(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, _ := openTestStore(t)

	store.db.SetMaxIdleConns(0)
	connection, err := store.db.Conn(ctx)
	require.NoError(t, err)
	require.NoError(t, connection.Close())
	store.db.SetMaxIdleConns(1)
	require.NoError(t, verifyPragmas(ctx, store.db), "verify replacement SQLite connection")
}

func TestDeliveryCandidatesMergeRejectedAndPendingInLifecycleOrder(
	t *testing.T,
) {
	ctx := context.Background()
	store, _, process, supervisor := runningTestProcess(t)
	started, err := supervisor.FreezeStartedReport(ctx,
		processReport(process.ProcessID, ReportProcessStarted, "process_started", nil))
	require.NoError(t, err)
	require.NoError(t, store.RejectReport(ctx, started.ID, "validation_failed", "retry after reconciliation"))
	action := Action{ID: "act_pending", ProcessID: process.ProcessID, Kind: "write", Seq: 1}
	if decision, _, err := supervisor.ApplyOnce(ctx, action); err != nil || decision != ApplyExecute {
		t.Fatalf("apply: decision=%v err=%v", decision, err)
	}
	actionTerminal, err := supervisor.FreezeActionReport(ctx, action.ID, actionReport(action, nil))
	require.NoError(t, err)

	candidates, err := store.DeliveryCandidates(ctx, 0, 1000)
	require.NoError(t, err)
	require.Len(t, candidates, 2, "delivery order")
	require.Equal(t, started.ID, candidates[0].ID, "delivery order")
	require.Equal(t, actionTerminal.ID, candidates[1].ID, "delivery order")
}

func TestSnapshotIncludesActionsAndRejectedEvidenceAtomically(t *testing.T) {
	ctx := context.Background()
	store, _, process, supervisor := runningTestProcess(t)
	action := Action{ID: "act_snapshot", ProcessID: process.ProcessID, Kind: "write", Seq: 1}
	if decision, _, err := supervisor.ApplyOnce(ctx, action); err != nil || decision != ApplyExecute {
		t.Fatalf("apply: decision=%v err=%v", decision, err)
	}
	report, err := supervisor.FreezeActionReport(ctx, action.ID, actionReport(action, nil))
	require.NoError(t, err)
	require.NoError(t, store.RejectReport(ctx, report.ID, "validation_failed", "retry after reconciliation"))

	snapshot, err := store.SnapshotForReconciliation(ctx)
	require.NoError(t, err)
	require.Len(t, snapshot.Processes, 1, "snapshot processes")
	got := snapshot.Processes[0]
	require.Equal(t, process.ProcessID, got.Process.ProcessID, "snapshot = %+v", got)
	require.Len(t, got.Actions, 1, "snapshot = %+v", got)
	require.Equal(t, action.ID, got.Actions[0].Action.ID, "snapshot = %+v", got)
	require.True(t, got.Actions[0].Reported, "snapshot = %+v", got)
	require.Len(t, got.RejectedReportIDs, 1, "snapshot = %+v", got)
	require.Equal(t, report.ID, got.RejectedReportIDs[0], "snapshot = %+v", got)
}

func TestOpenRejectsAnotherMachineIdentity(t *testing.T) {
	store, path := openTestStore(t)
	_ = store
	if _, err := Open(context.Background(), path, testInstallation,
		"mch_other"); err == nil || !strings.Contains(err.Error(), "identity mismatch") {
		t.Fatalf("identity mismatch error = %v", err)
	}
}

func TestVerifyExistingStateDatabaseRejectsAnotherMachine(t *testing.T) {
	t.Parallel()

	store, _ := openTestStore(t)
	if err := verifyExistingStateDatabase(context.Background(), store.db, testInstallation,
		"mch_other"); err == nil || !strings.Contains(err.Error(), "identity mismatch") {
		t.Fatalf("bound identity mismatch error = %v", err)
	}
}

func TestOpenRecordsGooseMigrationOnce(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, path := openTestStore(t)

	var applied int
	require.NoError(t, store.db.QueryRowContext(ctx, `SELECT count(*)
		 FROM goose_db_version
		 WHERE version_id = 1 AND is_applied = 1`).Scan(&applied))
	require.Equal(t, 1, applied, "applied migration records")

	reopened, err := Open(ctx, path, testInstallation, testMachine)
	require.NoError(t, err, "reopen migrated database")
	defer reopened.Close()
	require.NoError(t, reopened.db.QueryRowContext(ctx, `SELECT count(*)
		 FROM goose_db_version
		 WHERE version_id = 1 AND is_applied = 1`).Scan(&applied))
	require.Equal(t, 1, applied, "applied migration records after reopen")
}

func TestOpenRecoversMigrationCommittedBeforeIdentity(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := sql.Open("sqlite", stateDSN(path, false))
	require.NoError(t, err)
	if err := verifyPragmas(ctx, db); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := applyEmbeddedMigrations(ctx, db); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	require.NoError(t, db.Close())
	require.NoError(t, os.Chmod(path, 0o600))

	store, err := Open(ctx, path, testInstallation, testMachine)
	require.NoError(t, err, "recover identity binding")
	defer store.Close()
	require.NoError(t, verifyIdentity(ctx, store.db, testInstallation, testMachine))
}

func TestStateMigrationFailureRollsBack(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := sql.Open("sqlite", stateDSN(path, false))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	failing := fstest.MapFS{
		"000001_failing.sql": {
			Data: []byte(`-- +goose Up
CREATE TABLE migration_transaction_probe(id INTEGER PRIMARY KEY);
SELECT missing_migration_function();
`),
		},
	}
	require.Error(t, applyMigrations(ctx, db, failing), "failing migration unexpectedly succeeded")

	var probeExists bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1
			FROM sqlite_schema
			WHERE type = 'table' AND name = 'migration_transaction_probe'
		)`).Scan(&probeExists))
	require.False(t, probeExists, "failed migration left its schema change behind")

	var applied int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*)
		 FROM goose_db_version
		 WHERE version_id = 1 AND is_applied = 1`).Scan(&applied))
	require.Equal(t, 0, applied, "failed migration records")
	require.NoError(t, db.Close())
	require.NoError(t, os.Chmod(path, 0o600))

	store, err := Open(ctx, path, testInstallation, testMachine)
	require.NoError(t, err, "recover after rolled-back migration")
	defer store.Close()
}

func TestOnlyMainDaemonRequiresCurrentStateMigration(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, path := openTestStore(t)
	process := Process{
		ProcessID:            "prc_future_schema",
		SupervisorInstanceID: "supervisor-instance-future-schema",
		SupervisorToken:      "supervisor-token-future-schema",
	}
	require.NoError(t, store.ReserveProcess(ctx, process))
	_, err := store.db.ExecContext(ctx, `INSERT INTO goose_db_version(version_id, is_applied)
		 VALUES(1000, 1)`)
	require.NoError(t, err)

	if _, err := Open(ctx, path, testInstallation,
		testMachine); err == nil || !strings.Contains(err.Error(), "newer than binary target") {
		t.Fatalf("main daemon future migration error = %v", err)
	}
	supervisor, err := OpenSupervisor(ctx, path, testInstallation, testMachine, process.ProcessID,
		process.SupervisorInstanceID, process.SupervisorToken)
	require.NoError(t, err, "supervisor open with additive future migration")
	defer supervisor.Close()
}

func TestSupervisorWritesAfterAdditiveStateMigration(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, _, _, supervisor := acceptedTestProcess(t)
	migrations := fstest.MapFS{
		"000999_additive.sql": {
			Data: []byte(`-- +goose Up
ALTER TABLE processes
ADD COLUMN future_metadata TEXT NOT NULL DEFAULT '';
`),
		},
	}
	current, err := fs.ReadDir(stateMigrations, "migrations")
	require.NoError(t, err)
	for _, entry := range current {
		data, err := stateMigrations.ReadFile("migrations/" + entry.Name())
		require.NoError(t, err)
		migrations[entry.Name()] = &fstest.MapFile{Data: data}
	}
	require.NoError(t, applyMigrations(ctx, store.db, migrations))

	execute, err := supervisor.AuthorizeSpawnOnce(ctx)
	require.NoError(t, err)
	require.True(t, execute, "supervisor did not commit execution after additive migration")
	require.NoError(t, supervisor.RecordSpawned(ctx, "process_group", "789"))
}

func TestOpenFinishesInitializationOfExistingEmptyDatabase(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.sqlite")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	store, err := Open(context.Background(), path, testInstallation, testMachine)
	require.NoError(t, err, "open crash-created empty database")
	defer store.Close()
	require.NoError(t, store.Audit(context.Background()), "audit initialized database")
}

func TestOpenRejectsForeignSQLiteDatabase(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := sql.Open("sqlite", stateDSN(path, false))
	require.NoError(t, err)
	if _, err := db.ExecContext(ctx, `CREATE TABLE foreign_state(id INTEGER PRIMARY KEY) STRICT`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	require.NoError(t, db.Close())
	require.NoError(t, os.Chmod(path, 0o600))

	_, err = Open(ctx, path, testInstallation, testMachine)
	require.Error(t, err, "foreign database error")
	require.Contains(t, err.Error(), "unrecognized non-empty schema", "foreign database error")
}

func TestAuditRejectsSemanticCorruption(t *testing.T) {
	ctx := context.Background()
	store, _ := openTestStore(t)
	process := Process{
		ProcessID:            "prc_corrupt",
		SupervisorInstanceID: "supervisor-instance-corrupt",
		SupervisorToken:      "supervisor-token-corrupt",
	}
	require.NoError(t, store.ReserveProcess(ctx, process))
	require.NoError(t, store.MarkPrepared(ctx, process.ProcessID, process.SupervisorInstanceID))
	require.NoError(t, store.MarkAccepted(ctx, process.ProcessID, process.SupervisorInstanceID))
	_, err := store.db.ExecContext(
		ctx,
		`UPDATE processes
		 SET phase = 'terminal', action_admission_closed = 1
		 WHERE process_id = ?`,
		process.ProcessID,
	)
	require.NoError(t, err)
	err = store.Audit(ctx)
	require.Error(t, err, "semantic audit error")
	require.Contains(t, err.Error(), "terminal process has no terminal report", "semantic audit error")
}

func acceptedTestProcess(
	t *testing.T,
) (*Store, string, Process, *Supervisor) {
	t.Helper()
	ctx := context.Background()
	store, path := openTestStore(t)
	process := Process{
		ProcessID:            "prc_test",
		SupervisorInstanceID: "supervisor-instance-test",
		SupervisorToken:      "supervisor-token-test",
	}
	require.NoError(t, store.ReserveProcess(ctx, process))
	require.NoError(t, store.MarkPrepared(ctx, process.ProcessID, process.SupervisorInstanceID))
	require.NoError(t, store.MarkAccepted(ctx, process.ProcessID, process.SupervisorInstanceID))
	supervisor := openTestSupervisor(t, path, process)
	return store, path, process, supervisor
}

func runningTestProcess(
	t *testing.T,
) (*Store, string, Process, *Supervisor) {
	t.Helper()
	store, path, process, supervisor := acceptedTestProcess(t)
	execute, err := supervisor.AuthorizeSpawnOnce(context.Background())
	require.NoError(t, err, "commit test process execution")
	require.True(t, execute, "commit test process execution")
	require.NoError(t, supervisor.RecordSpawned(context.Background(), "process_group", "456"))
	return store, path, process, supervisor
}

func openTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.sqlite")
	store, err := Open(context.Background(), path, testInstallation, testMachine)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store, path
}

func openTestSupervisor(
	t *testing.T,
	path string,
	process Process,
) *Supervisor {
	t.Helper()
	supervisor, err := OpenSupervisor(context.Background(), path, testInstallation, testMachine, process.ProcessID,
		process.SupervisorInstanceID, process.SupervisorToken)
	require.NoError(t, err)
	t.Cleanup(func() { _ = supervisor.Close() })
	return supervisor
}

func processReport(
	processID string,
	kind ReportKind,
	eventType string,
	cursor *int64,
) Report {
	return reportForEvent(processID, "", kind, eventType, cursor)
}

func actionReport(action Action, cursor *int64) Report {
	return actionReportWithType(action, "process_action_applied", cursor)
}

func actionReportWithType(
	action Action,
	eventType string,
	cursor *int64,
) Report {
	return reportForEvent(action.ProcessID, action.ID, ReportActionTerminal, eventType, cursor)
}

func reportForEvent(
	processID, actionID string,
	kind ReportKind,
	eventType string,
	cursor *int64,
) Report {
	result := map[string]any{"ok": true, "output": "", "next_cursor": int64(0)}
	if cursor != nil {
		result["next_cursor"] = *cursor
	}
	event := map[string]any{"type": eventType, "process_id": processID, "result": result}
	switch kind {
	case ReportProcessStarted:
		event["started_at"] = time.Date(2026, 7, 27, 11, 59, 59, 0, time.UTC)
		event["observed_at"] = time.Date(2026, 7, 27, 12, 0, 0, 0, time.UTC)
	case ReportProcessTerminal:
		event["state"] = "exited"
		event["ended_at"] = time.Date(2026, 7, 27, 12, 0, 1, 0, time.UTC)
	case ReportProcessOutputMatch:
		panic("use outputMatchReport for output-match reports")
	case ReportActionTerminal:
		event["process_action_id"] = actionID
		if eventType != "process_action_applied" {
			event["state_reason_code"] = "test_reason"
		}
	}
	body, err := json.Marshal(event)
	if err != nil {
		panic(err)
	}
	return Report{ProcessID: processID, ActionID: actionID, Kind: kind, Body: body}
}

func TestOutputMatchMigrationKeepsExistingReports(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := sql.Open("sqlite", stateDSN(path, false))
	require.NoError(t, err)
	initial, err := stateMigrations.ReadFile("migrations/000001_initial.sql")
	require.NoError(t, err)
	require.NoError(t, applyMigrations(ctx, db, fstest.MapFS{"000001_initial.sql": {Data: initial}}))
	started := processReport("prc_migrated", ReportProcessStarted, "process_started", nil)
	applied := actionReport(Action{ID: "act_migrated", ProcessID: "prc_migrated"}, nil)
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{
			`INSERT INTO machine_identity(singleton, installation_id, machine_id) VALUES(1, ?, ?)`,
			[]any{testInstallation, testMachine},
		},
		{
			`INSERT INTO processes(process_id, supervisor_instance_id, supervisor_token, phase,
			 exec_committed, containment_kind, containment_id)
			 VALUES('prc_migrated', 'supervisor-migrated', 'token-migrated', 'accepted', 1, 'process_group', '1')`,
			nil,
		},
		{
			`INSERT INTO frozen_reports(report_id, process_id, report_kind, body)
			 VALUES('rpt_migrated', 'prc_migrated', 'process_started', ?)`,
			[]any{started.Body},
		},
		{
			`INSERT INTO process_actions(action_id, process_id, action_kind, seq, effect_committed)
			 VALUES('act_migrated', 'prc_migrated', 'write', 1, 1)`,
			nil,
		},
		{
			`INSERT INTO frozen_reports(report_id, process_id, action_id, report_kind, body)
			 VALUES('rpt_action_migrated', 'prc_migrated', 'act_migrated', 'action_terminal', ?)`,
			[]any{applied.Body},
		},
	} {
		_, err := db.ExecContext(ctx, statement.query, statement.args...)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())
	require.NoError(t, os.Chmod(path, 0o600))

	store, err := Open(ctx, path, testInstallation, testMachine)
	require.NoError(t, err)
	defer store.Close()
	report, found, err := store.ReportBySlot(ctx, ReportProcessStarted, "prc_migrated", "")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "rpt_migrated", report.ID)
	require.Equal(t, int64(0), report.Seq)
	actionReport, found, err := store.ReportBySlot(ctx, ReportActionTerminal, "prc_migrated", "act_migrated")
	require.NoError(t, err)
	require.True(t, found, "rebuilding process_actions must keep its action reports")
	require.Equal(t, "rpt_action_migrated", actionReport.ID)
	var parent string
	require.NoError(t, store.db.QueryRowContext(ctx,
		`SELECT "table" FROM pragma_foreign_key_list('frozen_reports') WHERE "from" = 'action_id'`).Scan(&parent))
	require.Equal(t, "process_actions", parent)
	_, err = store.db.ExecContext(ctx,
		`INSERT INTO process_actions(action_id, process_id, action_kind, seq, effect_committed)
		 VALUES('act_watch', 'prc_migrated', 'watch', 2, 0)`)
	require.NoError(t, err, "the rebuilt table accepts watch actions")
	_, err = store.db.ExecContext(ctx, `DELETE FROM process_actions WHERE action_id = 'act_watch'`)
	require.NoError(t, err)
	require.NoError(t, store.Audit(ctx))
}

func TestOutputMatchReportsAreNumberedAndPrecedeTerminal(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, _, process, supervisor := runningTestProcess(t)
	_, err := supervisor.FreezeStartedReport(ctx,
		processReport(process.ProcessID, ReportProcessStarted, "process_started", nil))
	require.NoError(t, err)

	last, err := supervisor.LastOutputMatchSeq(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), last)
	first, err := supervisor.FreezeOutputMatchReport(ctx, outputMatchReport(process.ProcessID, 1, "error: one"))
	require.NoError(t, err)
	replayed, err := supervisor.FreezeOutputMatchReport(ctx, outputMatchReport(process.ProcessID, 1, "error: one"))
	require.NoError(t, err)
	require.Equal(t, first.ID, replayed.ID)
	_, err = supervisor.FreezeOutputMatchReport(ctx, outputMatchReport(process.ProcessID, 1, "error: changed"))
	require.ErrorIs(t, err, ErrStateConflict, "changed match report error")
	second, err := supervisor.FreezeOutputMatchReport(ctx, outputMatchReport(process.ProcessID, 2, "error: two"))
	require.NoError(t, err)
	last, err = supervisor.LastOutputMatchSeq(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), last)
	_, err = supervisor.FreezeOutputMatchReport(ctx, outputMatchReport(process.ProcessID, 0, "error: unnumbered"))
	require.Error(t, err, "unnumbered match report was accepted")

	terminal, err := supervisor.FreezeTerminalReport(ctx,
		processReport(process.ProcessID, ReportProcessTerminal, "process_finished", nil))
	require.NoError(t, err)
	candidates, err := store.DeliveryCandidates(ctx, 0, 1000)
	require.NoError(t, err)
	var order []string
	for _, report := range candidates {
		order = append(order, fmt.Sprintf("%s/%d", report.Kind, report.Seq))
	}
	require.Equal(t, []string{"process_started/0", "process_output_match/1", "process_output_match/2"}, order)

	require.NoError(t, store.AcknowledgeReport(ctx, first.ID))
	require.NoError(t, store.RejectReport(ctx, second.ID, "test_reject", "rejected"))
	candidates, err = store.DeliveryCandidates(ctx, 0, 1000)
	require.NoError(t, err)
	var ids []string
	for _, report := range candidates {
		ids = append(ids, report.ID)
	}
	require.Contains(t, ids, terminal.ID, "a rejected match must not hold back the terminal report")
	require.NotContains(t, ids, second.ID, "a rejected match is never resent, so it is not loaded")
	page, err := store.DeliveryCandidates(ctx, 1, 1)
	require.NoError(t, err)
	require.Equal(t, candidates[1:2], page)
}

func TestAcknowledgedOutputMatchReportsAreDeletedAndKeepTheirSequence(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, _, process, supervisor := runningTestProcess(t)
	first, err := supervisor.FreezeOutputMatchReport(ctx, outputMatchReport(process.ProcessID, 1, "error: one"))
	require.NoError(t, err)
	require.NoError(t, store.AcknowledgeReport(ctx, first.ID))

	var remaining int
	require.NoError(t, store.db.QueryRowContext(ctx,
		`SELECT count(*) FROM frozen_reports WHERE report_kind = 'process_output_match'`).Scan(&remaining))
	require.Zero(t, remaining, "an acknowledged match report is deleted")
	last, err := supervisor.LastOutputMatchSeq(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), last, "deleting a report keeps its sequence")

	replayed, err := supervisor.FreezeOutputMatchReport(ctx, outputMatchReport(process.ProcessID, 1, "error: one"))
	require.NoError(t, err)
	require.Equal(t, ReportAcknowledged, replayed.State)
	require.NoError(t, store.db.QueryRowContext(ctx,
		`SELECT count(*) FROM frozen_reports WHERE report_kind = 'process_output_match'`).Scan(&remaining))
	require.Zero(t, remaining, "a replayed freeze of a deleted report does not send it again")

	second, err := supervisor.FreezeOutputMatchReport(ctx, outputMatchReport(process.ProcessID, 2, "error: two"))
	require.NoError(t, err)
	require.Equal(t, ReportPending, second.State)
	last, err = supervisor.LastOutputMatchSeq(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), last)
	require.NoError(t, store.Audit(ctx))
}

func outputMatchReport(processID string, seq int64, line string) Report {
	result, err := json.Marshal(daemonprotocol.OutputMatchResult{Lines: []string{line}})
	if err != nil {
		panic(err)
	}
	body, err := json.Marshal(daemonprotocol.ReportedEvent{
		Type:       daemonprotocol.EventProcessOutputMatched,
		ProcessID:  processID,
		Sequence:   seq,
		ObservedAt: time.Date(2026, 7, 27, 12, 0, 0, 0, time.UTC),
		Result:     result,
	})
	if err != nil {
		panic(err)
	}
	return Report{ProcessID: processID, Kind: ReportProcessOutputMatch, Seq: seq, Body: body}
}
