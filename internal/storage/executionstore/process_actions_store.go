package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/processaction"
	"github.com/omnara-ai/omnara/internal/processresult"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

var ErrProcessMachineDeleted = storeerr.Tag(
	storeerr.ErrProcessTerminal,
	errors.New("process machine was deleted"),
)

func (t *toolCallTransaction) replayProcessAction(
	ctx context.Context, input CreateProcessActionInput,
) (ProcessActionRecord, bool, error) {
	projectID, agentID, toolCallID := t.input.ProjectID, t.input.AgentID, t.input.ToolCallID
	replay, replayErr := t.q.GetProcessActionByToolCall(
		ctx,
		dbsqlc.GetProcessActionByToolCallParams{
			ProjectID:  projectID,
			AgentID:    agentID,
			ToolCallID: toolCallID,
		},
	)
	if replayErr == nil {
		record := processActionRecordFromSQLC(replay)
		requested := input.Payload
		if record.ActionKind == ProcessActionKindWatch && input.ActionKind == ProcessActionKindWatch {
			// The stored watch carries the read cursor it defaulted to.
			if replayed, err := processaction.DecodeWatchPayload(record.Payload); err == nil &&
				replayed.Cursor != nil {
				requested, err = defaultWatchCursor(input.Payload, *replayed.Cursor)
				if err != nil {
					return ProcessActionRecord{}, false, err
				}
			}
		}
		if record.ProcessID != input.ProcessID || record.ActionKind != input.ActionKind ||
			!sameJSON(record.Payload, requested) ||
			record.ToolCallID != toolCallID {
			return ProcessActionRecord{}, false, storeerr.ErrIdempotencyConflict
		}
		t.hasDurableCompletionOwner = true
		t.owner.ActionID = record.ID
		if err := t.lockOrAcceptExisting(ctx); err != nil {
			return ProcessActionRecord{}, false, err
		}
		return record, true, nil
	}
	if !errors.Is(replayErr, pgx.ErrNoRows) {
		return ProcessActionRecord{}, false, fmt.Errorf("load process action replay: %w", replayErr)
	}
	return ProcessActionRecord{}, false, nil
}

func (t *toolCallTransaction) createProcessAction(
	ctx context.Context,
	input CreateProcessActionInput,
) (ProcessActionRecord, error) {
	if err := t.requireRuntime(); err != nil {
		return ProcessActionRecord{}, err
	}
	if input.ProcessID == uuid.Nil || input.ActionKind == "" {
		return ProcessActionRecord{}, errors.New("process and kind are required")
	}
	if !input.ActionKind.Valid() {
		return ProcessActionRecord{}, fmt.Errorf("unsupported process action kind %q", input.ActionKind)
	}
	if input.ActionKind == ProcessActionKindWatch {
		if _, err := processaction.DecodeWatchPayload(input.Payload); err != nil {
			return ProcessActionRecord{}, fmt.Errorf("%w: %w", storeerr.ErrInvalidRequest, err)
		}
	}
	projectID := t.input.ProjectID
	agentID := t.input.AgentID
	toolCallID := t.input.ToolCallID
	runtimeLockID := t.input.RuntimeLockID
	input.Payload = normalizedJSON(input.Payload)
	if record, found, err := t.replayProcessAction(ctx, input); err != nil || found {
		return record, err
	}
	processRow, err := t.q.GetProcess(
		ctx,
		dbsqlc.GetProcessParams{ProjectID: projectID, AgentID: agentID, ID: input.ProcessID},
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ProcessActionRecord{}, storeerr.ErrNotFound
		}
		return ProcessActionRecord{}, fmt.Errorf("load process for action machine lock: %w", err)
	}
	_, machineLockErr := t.q.LockMachineForRuntimeRegistration(
		ctx,
		dbsqlc.LockMachineForRuntimeRegistrationParams{
			OrgID: processRow.OrgID,
			ID:    processRow.MachineID,
		},
	)
	if machineLockErr != nil && !errors.Is(machineLockErr, pgx.ErrNoRows) {
		return ProcessActionRecord{}, fmt.Errorf("lock machine for process action creation: %w", machineLockErr)
	}
	if _, err := lockExecution(ctx, t.unit, projectID, agentID, false, runtimeLockID); err != nil {
		return ProcessActionRecord{}, err
	}
	if record, found, err := t.replayProcessAction(ctx, input); err != nil || found {
		return record, err
	}
	if machineLockErr != nil {
		if input.ActionKind == ProcessActionKindRead {
			return ProcessActionRecord{}, ErrProcessMachineDeleted
		}
		return ProcessActionRecord{}, t.processActionCreateBlocker(ctx, input)
	}
	if err := t.lockOrAcceptExisting(ctx); err != nil {
		return ProcessActionRecord{}, err
	}
	if t.disposition == ToolCallDispositionCompleted && input.ActionKind == ProcessActionKindTerminate {
		return ProcessActionRecord{}, storeerr.ErrProcessAlreadyStopped
	}
	if t.disposition != 0 {
		return ProcessActionRecord{}, storeerr.ErrIdempotencyConflict
	}
	readCursor, err := t.q.LockProcessForActionCreation(
		ctx,
		dbsqlc.LockProcessForActionCreationParams{
			ProjectID: projectID,
			AgentID:   agentID,
			ID:        input.ProcessID,
		},
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ProcessActionRecord{}, storeerr.ErrNotFound
		}
		return ProcessActionRecord{}, fmt.Errorf(
			"lock process for process action creation: %w",
			err,
		)
	}
	if input.ActionKind == ProcessActionKindWatch {
		// A watch without an offset starts after the output the agent last read, so
		// output written between run_command or read_process and the watch is not missed.
		input.Payload, err = defaultWatchCursor(input.Payload, readCursor)
		if err != nil {
			return ProcessActionRecord{}, err
		}
	}
	row, err := t.q.InsertProcessAction(
		ctx,
		dbsqlc.InsertProcessActionParams{
			ProjectID:     projectID,
			AgentID:       agentID,
			ProcessID:     input.ProcessID,
			ToolCallID:    toolCallID,
			RuntimeLockID: runtimeLockID,
			ActionKind:    string(input.ActionKind),
			Payload:       input.Payload,
		},
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ProcessActionRecord{}, t.processActionCreateBlocker(ctx, input)
		}
		return ProcessActionRecord{}, fmt.Errorf("create process action: %w", err)
	}
	record := processActionRecordFromSQLC(row)
	t.hasDurableCompletionOwner = true
	t.owner.ActionID = record.ID
	t.requiresWaitingDisposition = true
	t.notifications.AddDaemonWork(processRow.MachineID)
	return record, nil
}

func defaultWatchCursor(payload json.RawMessage, cursor int64) (json.RawMessage, error) {
	watch, err := processaction.DecodeWatchPayload(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", storeerr.ErrInvalidRequest, err)
	}
	if watch.Cancels() || watch.Cursor != nil {
		return payload, nil
	}
	watch.Cursor = &cursor
	return marshalJSON(watch)
}

func (t *toolCallTransaction) processActionCreateBlocker(
	ctx context.Context,
	input CreateProcessActionInput,
) error {
	row, err := t.q.GetProcessActionCreateBlocker(
		ctx,
		dbsqlc.GetProcessActionCreateBlockerParams{
			ProjectID: t.input.ProjectID,
			AgentID:   t.input.AgentID,
			ProcessID: input.ProcessID,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return storeerr.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("diagnose process action create blocker: %w", err)
	}
	state := ProcessState(row.State)
	if processresult.TerminalState(string(state)) {
		if input.ActionKind == ProcessActionKindRead && !row.TerminalReadSupported {
			return storeerr.ErrProcessTerminal
		}
		if input.ActionKind == ProcessActionKindRead && !row.HasOnlineRuntime {
			return storeerr.ErrNoOnlineDaemonRuntime
		}
		if state == ProcessStateUnknown &&
			(input.ActionKind == ProcessActionKindInterrupt ||
				input.ActionKind == ProcessActionKindTerminate) {
			return storeerr.ErrProcessStateUnknown
		}
		if input.ActionKind == ProcessActionKindTerminate {
			return storeerr.ErrProcessAlreadyStopped
		}
		return storeerr.ErrProcessTerminal
	}
	if state != ProcessStateStarting && state != ProcessStateRunning {
		return storeerr.ErrRuntimeLockInactive
	}
	if row.HasTerminateAction && input.ActionKind != ProcessActionKindRead {
		return storeerr.ErrProcessTerminating
	}
	if !row.HasOnlineRuntime {
		return storeerr.ErrNoOnlineDaemonRuntime
	}
	return storeerr.ErrRuntimeLockInactive
}

func (s *Store) ListDaemonProcessOffers(
	ctx context.Context,
	input DaemonWorkInput,
) ([]DaemonProcessOffer, error) {
	if err := validateDaemonRuntimeAuthority(input.Authority); err != nil {
		return nil, err
	}
	if input.Limit <= 0 {
		input.Limit = 1
	}
	rows, err := s.q.ListDaemonProcessOffers(
		ctx,
		dbsqlc.ListDaemonProcessOffersParams{
			QueueTimeoutSeconds: int32(ProcessQueueTimeout / time.Second),
			OrgID:               input.Authority.OrgID,
			MachineID:           input.Authority.MachineID,
			DaemonRuntimeID:     input.Authority.DaemonRuntimeID,
			DaemonTokenID:       input.Authority.DaemonTokenID,
			LimitCount:          input.Limit,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("list daemon process offers: %w", err)
	}
	offers := make([]DaemonProcessOffer, 0, len(rows))
	for _, row := range rows {
		offer := DaemonProcessOffer{
			Process: processRecordFromSQLC(dbsqlc.Process{
				ID:                    row.ID,
				OrgID:                 row.OrgID,
				ProjectID:             row.ProjectID,
				AgentID:               row.AgentID,
				ToolCallID:            row.ToolCallID,
				RuntimeLockID:         row.RuntimeLockID,
				AgentMachineBindingID: row.AgentMachineBindingID,
				MachineID:             row.MachineID,
				ExecutionGrantedAt:    row.ExecutionGrantedAt,
				ExecutionSpec:         row.ExecutionSpec,
				Cwd:                   row.Cwd,
				Env:                   row.Env,
				SecretEnv:             row.SecretEnv,
				TimeoutSeconds:        row.TimeoutSeconds,
				InitialWaitMs:         row.InitialWaitMs,
				DefaultOutputCursor:   row.DefaultOutputCursor,
				State:                 row.State,
				StateReasonCode:       row.StateReasonCode,
				StateReasonMessage:    row.StateReasonMessage,
				SourceStartedAt:       row.SourceStartedAt,
				SourceEndedAt:         row.SourceEndedAt,
				StateChangedAt:        row.StateChangedAt,
				ExitCode:              row.ExitCode,
				ExitSignal:            row.ExitSignal,
				CreatedAt:             row.CreatedAt,
				UpdatedAt:             row.UpdatedAt,
				LastActivityAt:        row.LastActivityAt,
			}),
			GitCredentials:        row.GitCredentialsIntegrationID != uuid.Nil,
			ProgrammaticToolCalls: row.ProgrammaticToolCalls,
		}
		env, err := s.ResolveEnvironmentSecrets(ctx, row.OrgID, row.ProjectID, row.Env, row.SecretEnv)
		if err != nil {
			if !errors.Is(err, storeerr.ErrPermanentEnvironment) {
				offer.RetryError = fmt.Errorf("resolve process environment: %w", err)
			} else {
				offer.PreparationError = "process environment could not be resolved"
			}
		} else {
			offer.Env = env
		}
		offers = append(offers, offer)
	}
	return offers, nil
}

func (s *Store) AcceptDaemonProcess(
	ctx context.Context,
	input AcceptDaemonProcessInput,
) (DaemonProcessOffer, bool, error) {
	if err := validateDaemonRuntimeAuthority(input.Authority); err != nil {
		return DaemonProcessOffer{}, false, err
	}
	if input.ProcessID == uuid.Nil {
		return DaemonProcessOffer{}, false, errors.New("process is required")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return DaemonProcessOffer{}, false, fmt.Errorf("begin accept daemon process: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := dbsqlc.New(tx)
	_, err = qtx.LockMachineForRuntimeRegistration(
		ctx,
		dbsqlc.LockMachineForRuntimeRegistrationParams{
			OrgID: input.Authority.OrgID,
			ID:    input.Authority.MachineID,
		},
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if err := tx.Commit(ctx); err != nil {
				return DaemonProcessOffer{}, false, fmt.Errorf(
					"commit missing machine for accept daemon process: %w",
					err,
				)
			}
			return DaemonProcessOffer{}, false, nil
		}
		return DaemonProcessOffer{}, false, fmt.Errorf("lock machine for accept daemon process: %w", err)
	}
	if _, err := qtx.LockDaemonProcessForAccept(
		ctx,
		dbsqlc.LockDaemonProcessForAcceptParams{
			OrgID:     input.Authority.OrgID,
			MachineID: input.Authority.MachineID,
			ProcessID: input.ProcessID,
		},
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if err := tx.Commit(ctx); err != nil {
				return DaemonProcessOffer{}, false, fmt.Errorf(
					"commit missing process for daemon accept: %w",
					err,
				)
			}
			return DaemonProcessOffer{}, false, nil
		}
		return DaemonProcessOffer{}, false, fmt.Errorf("lock process for daemon accept: %w", err)
	}
	row, err := qtx.AcceptDaemonProcess(
		ctx,
		dbsqlc.AcceptDaemonProcessParams{
			QueueTimeoutSeconds: int32(ProcessQueueTimeout / time.Second),
			OrgID:               input.Authority.OrgID,
			MachineID:           input.Authority.MachineID,
			DaemonRuntimeID:     input.Authority.DaemonRuntimeID,
			DaemonTokenID:       input.Authority.DaemonTokenID,
			ProcessID:           input.ProcessID,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.Commit(ctx); err != nil {
			return DaemonProcessOffer{}, false, fmt.Errorf("commit accept daemon process miss: %w", err)
		}
		return DaemonProcessOffer{}, false, nil
	}
	if err != nil {
		return DaemonProcessOffer{}, false, fmt.Errorf("accept daemon process: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return DaemonProcessOffer{}, false, fmt.Errorf("commit accept daemon process: %w", err)
	}
	return DaemonProcessOffer{Process: processRecordFromAcceptSQLC(row)}, true, nil
}

func (s *Store) GetDaemonProcessForMachineReport(
	ctx context.Context,
	authority DaemonRuntimeAuthority,
	processID uuid.UUID,
) (ProcessRecord, bool, error) {
	if err := validateDaemonRuntimeAuthority(authority); err != nil {
		return ProcessRecord{}, false, err
	}
	row, err := s.q.GetDaemonProcessForMachineReport(
		ctx,
		dbsqlc.GetDaemonProcessForMachineReportParams{
			OrgID:           authority.OrgID,
			MachineID:       authority.MachineID,
			DaemonRuntimeID: authority.DaemonRuntimeID,
			DaemonTokenID:   authority.DaemonTokenID,
			ID:              processID,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		if authorityErr := checkReportableDaemonRuntimeAuthority(ctx, s.q, authority); authorityErr != nil {
			return ProcessRecord{}, false, authorityErr
		}
		return ProcessRecord{}, false, nil
	}
	if err != nil {
		return ProcessRecord{}, false, fmt.Errorf("get daemon process for machine report: %w", err)
	}
	return processRecordFromSQLC(row), true, nil
}

func (s *Store) ListDaemonProcessActionOffers(
	ctx context.Context,
	input DaemonWorkInput,
) ([]ProcessActionRecord, error) {
	if err := validateDaemonRuntimeAuthority(input.Authority); err != nil {
		return nil, err
	}
	if input.Limit <= 0 {
		input.Limit = 16
	}
	rows, err := s.q.ListDaemonProcessActionOffers(
		ctx,
		dbsqlc.ListDaemonProcessActionOffersParams{
			OrgID:           input.Authority.OrgID,
			MachineID:       input.Authority.MachineID,
			DaemonRuntimeID: input.Authority.DaemonRuntimeID,
			DaemonTokenID:   input.Authority.DaemonTokenID,
			LimitCount:      input.Limit,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("list daemon process action offers: %w", err)
	}
	offers := make([]ProcessActionRecord, 0, len(rows))
	for _, row := range rows {
		offers = append(offers, processActionRecordFromSQLC(row))
	}
	return offers, nil
}

func (s *Store) AcceptDaemonProcessAction(
	ctx context.Context,
	input AcceptDaemonProcessActionInput,
) (DaemonProcessActionGrant, bool, error) {
	if err := validateDaemonRuntimeAuthority(input.Authority); err != nil {
		return DaemonProcessActionGrant{}, false, err
	}
	if input.ProcessID == uuid.Nil || input.ID == uuid.Nil {
		return DaemonProcessActionGrant{}, false, errors.New("process and action are required")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return DaemonProcessActionGrant{}, false, fmt.Errorf("begin accept daemon process action: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := dbsqlc.New(tx)
	_, err = qtx.LockMachineForRuntimeRegistration(
		ctx,
		dbsqlc.LockMachineForRuntimeRegistrationParams{
			OrgID: input.Authority.OrgID,
			ID:    input.Authority.MachineID,
		},
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if err := tx.Commit(ctx); err != nil {
				return DaemonProcessActionGrant{}, false, fmt.Errorf(
					"commit missing machine for accept daemon process action: %w",
					err,
				)
			}
			return DaemonProcessActionGrant{}, false, nil
		}
		return DaemonProcessActionGrant{}, false, fmt.Errorf(
			"lock machine for accept daemon process action: %w",
			err,
		)
	}
	if _, err := qtx.LockDaemonProcessForAccept(
		ctx,
		dbsqlc.LockDaemonProcessForAcceptParams{
			OrgID:     input.Authority.OrgID,
			MachineID: input.Authority.MachineID,
			ProcessID: input.ProcessID,
		},
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if err := tx.Commit(ctx); err != nil {
				return DaemonProcessActionGrant{}, false, fmt.Errorf(
					"commit missing process for daemon action accept: %w",
					err,
				)
			}
			return DaemonProcessActionGrant{}, false, nil
		}
		return DaemonProcessActionGrant{}, false, fmt.Errorf("lock process for daemon action accept: %w", err)
	}
	if _, err := qtx.LockDaemonProcessActionForAccept(
		ctx,
		dbsqlc.LockDaemonProcessActionForAcceptParams{
			OrgID:     input.Authority.OrgID,
			ProcessID: input.ProcessID,
			ID:        input.ID,
		},
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if err := tx.Commit(ctx); err != nil {
				return DaemonProcessActionGrant{}, false, fmt.Errorf(
					"commit missing process action for daemon accept: %w",
					err,
				)
			}
			return DaemonProcessActionGrant{}, false, nil
		}
		return DaemonProcessActionGrant{}, false, fmt.Errorf("lock process action for daemon accept: %w", err)
	}
	row, err := qtx.AcceptDaemonProcessAction(
		ctx,
		dbsqlc.AcceptDaemonProcessActionParams{
			ID:              input.ID,
			ProcessID:       input.ProcessID,
			OrgID:           input.Authority.OrgID,
			MachineID:       input.Authority.MachineID,
			DaemonRuntimeID: input.Authority.DaemonRuntimeID,
			DaemonTokenID:   input.Authority.DaemonTokenID,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.Commit(ctx); err != nil {
			return DaemonProcessActionGrant{}, false, fmt.Errorf(
				"commit accept daemon process action: %w",
				err,
			)
		}
		return DaemonProcessActionGrant{}, false, nil
	}
	if err != nil {
		return DaemonProcessActionGrant{}, false, fmt.Errorf("accept daemon process action: %w", err)
	}
	grant := DaemonProcessActionGrant{
		Action:              processActionRecordFromAcceptSQLC(row),
		ProcessState:        ProcessState(row.ProcessState),
		DefaultOutputCursor: row.DefaultOutputCursor,
	}
	if err := tx.Commit(ctx); err != nil {
		return DaemonProcessActionGrant{}, false, fmt.Errorf("commit accept daemon process action: %w", err)
	}
	return grant, true, nil
}

func (s *Store) GetProcessActionForDaemonReport(
	ctx context.Context,
	authority DaemonRuntimeAuthority,
	processID, actionID uuid.UUID,
) (ProcessActionRecord, bool, error) {
	if err := validateDaemonRuntimeAuthority(authority); err != nil {
		return ProcessActionRecord{}, false, err
	}
	row, err := s.q.GetDaemonProcessActionForMachineReport(
		ctx,
		dbsqlc.GetDaemonProcessActionForMachineReportParams{
			OrgID:           authority.OrgID,
			MachineID:       authority.MachineID,
			DaemonRuntimeID: authority.DaemonRuntimeID,
			DaemonTokenID:   authority.DaemonTokenID,
			ProcessID:       processID,
			ID:              actionID,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		if authorityErr := checkReportableDaemonRuntimeAuthority(ctx, s.q, authority); authorityErr != nil {
			return ProcessActionRecord{}, false, authorityErr
		}
		return ProcessActionRecord{}, false, nil
	}
	if err != nil {
		return ProcessActionRecord{}, false, fmt.Errorf("get process action for daemon report: %w", err)
	}
	return processActionRecordFromSQLC(row), true, nil
}

func (s *Store) GetProcessActionByToolCall(
	ctx context.Context,
	projectID, agentID, toolCallID uuid.UUID,
) (ProcessActionRecord, bool, error) {
	row, err := s.q.GetProcessActionByToolCall(
		ctx,
		dbsqlc.GetProcessActionByToolCallParams{
			ProjectID:  projectID,
			AgentID:    agentID,
			ToolCallID: toolCallID,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ProcessActionRecord{}, false, nil
	}
	if err != nil {
		return ProcessActionRecord{}, false, fmt.Errorf("get process action by tool call: %w", err)
	}
	return processActionRecordFromSQLC(row), true, nil
}
