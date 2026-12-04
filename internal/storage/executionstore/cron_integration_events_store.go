package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/cronschedule"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

func (s *Store) CreateCronTriggerIntegrationEvent(ctx context.Context, claimed ClaimedCronTrigger) (bool, error) {
	if claimed.ProjectID == uuid.Nil || claimed.TriggerID == uuid.Nil ||
		claimed.ClaimToken == uuid.Nil || claimed.DueAt.IsZero() || claimed.FiredAt.IsZero() ||
		claimed.Target.Kind != CronTriggerTargetIntegration || claimed.Target.ID == uuid.Nil {
		return false, storeerr.InvalidRequest(errors.New("claimed integration occurrence is required"))
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	project, err := loadProjectTx(ctx, q, claimed.ProjectID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := lifecyclelock.EnterActiveProject(ctx, tx, project.OrgID, claimed.ProjectID); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	unavailable, err := lockCronIntegrationTx(ctx, tx, claimed.ProjectID, claimed.Target.ID)
	if err != nil {
		return false, err
	}
	current, err := lockCronTriggerTx(ctx, q, claimed.ProjectID, claimed.TriggerID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	live, err := q.CronTriggerClaimIsLive(ctx, dbsqlc.CronTriggerClaimIsLiveParams{
		ProjectID: claimed.ProjectID, ID: claimed.TriggerID, ClaimToken: &claimed.ClaimToken,
	})
	if err != nil {
		return false, err
	}
	if !live {
		return false, nil
	}
	if current.Target.Kind != CronTriggerTargetIntegration || current.Target.ID != claimed.Target.ID {
		return false, storeerr.InvalidRequest(errors.New("claimed integration identity does not match cron trigger"))
	}
	if !current.Enabled || current.NextFireAfter == nil || !current.NextFireAfter.Equal(claimed.DueAt) {
		if _, err := q.ReleaseCronTriggerClaim(ctx, dbsqlc.ReleaseCronTriggerClaimParams{
			ProjectID: claimed.ProjectID, ID: claimed.TriggerID, ClaimToken: &claimed.ClaimToken,
		}); err != nil {
			return false, err
		}
		return false, tx.Commit(ctx)
	}
	now, err := q.DBNow(ctx)
	if err != nil {
		return false, err
	}
	if claimed.DueAt.After(now) {
		return false, nil
	}
	receiptKey := "cron_trigger:" + current.ID.String() + ":" + claimed.DueAt.UTC().Format(time.RFC3339)
	receipt, err := s.acceptCronIntegrationOccurrenceTx(ctx, tx, q, current, unavailable, claimed, receiptKey)
	var skip *cronIntegrationSkipError
	if errors.As(err, &skip) {
		if errors.Is(err, storeerr.ErrManagedWorkAdmissionDenied) {
			if err := s.queueCreditsSkipNoticeTx(ctx, tx, current, claimed, receiptKey, now); err != nil {
				return false, err
			}
		}
		return false, skipCronIntegrationEventTx(ctx, tx, q, claimed, skip.message, skip.code)
	}
	if err != nil {
		return false, err
	}
	rows, err := q.SetCronTriggerIntegrationReceipt(ctx, dbsqlc.SetCronTriggerIntegrationReceiptParams{
		ProjectID: current.ProjectID, ID: current.ID, ClaimToken: &claimed.ClaimToken, ReceiptID: &receipt.ID,
	})
	if err != nil {
		return false, err
	}
	if rows != 1 {
		return false, nil
	}
	if err := completeCronTriggerFiringTx(ctx, q, CompleteCronTriggerFiringInput{
		ProjectID: current.ProjectID, TriggerID: current.ID, ClaimToken: claimed.ClaimToken, Fired: true,
	}); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit scheduled integration event: %w", err)
	}
	return true, nil
}

func (s *Store) RunCronTriggerIntegrationEvent(
	ctx context.Context,
	run ClaimedCronTrigger,
	idempotencyKey string,
) error {
	if run.ProjectID == uuid.Nil || run.TriggerID == uuid.Nil || run.DueAt.IsZero() || run.FiredAt.IsZero() ||
		run.Target.Kind != CronTriggerTargetIntegration || run.Target.ID == uuid.Nil {
		return storeerr.InvalidRequest(errors.New("integration cron trigger run is required"))
	}
	if idempotencyKey == "" {
		idempotencyKey = uuid.NewString()
	}
	receiptKey := CronTriggerRunIdempotencyKey(run.TriggerID, idempotencyKey)
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	project, err := loadProjectTx(ctx, q, run.ProjectID)
	if err != nil {
		return err
	}
	if err := lifecyclelock.EnterActiveProject(ctx, tx, project.OrgID, run.ProjectID); err != nil {
		return err
	}
	unavailable, err := lockCronIntegrationTx(ctx, tx, run.ProjectID, run.Target.ID)
	if err != nil {
		return err
	}
	current, err := lockCronTriggerTx(ctx, q, run.ProjectID, run.TriggerID)
	if err != nil {
		return err
	}
	_, err = q.GetIntegrationInboxReceiptByKey(ctx, dbsqlc.GetIntegrationInboxReceiptByKeyParams{
		ProjectID: run.ProjectID, IntegrationID: current.Target.ID, ReceiptKey: receiptKey,
	})
	if err == nil {
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	receipt, err := s.acceptCronIntegrationOccurrenceTx(ctx, tx, q, current, unavailable, run, receiptKey)
	if err != nil {
		return err
	}
	if _, err := q.SetCronTriggerRunIntegrationReceipt(ctx, dbsqlc.SetCronTriggerRunIntegrationReceiptParams{
		ProjectID: current.ProjectID, ID: current.ID, ReceiptID: &receipt.ID,
	}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit cron trigger integration run: %w", err)
	}
	return nil
}

type cronIntegrationSkipError struct {
	message string
	code    string
	err     error
}

func (skip *cronIntegrationSkipError) Error() string { return skip.err.Error() }

func (skip *cronIntegrationSkipError) Unwrap() error { return skip.err }

func lockCronIntegrationTx(ctx context.Context, tx pgx.Tx, projectID, integrationID uuid.UUID) (bool, error) {
	err := integrationstore.LockIntegrationsTx(ctx, tx, projectID, nil, integrationID)
	if errors.Is(err, storeerr.ErrNotFound) || errors.Is(err, storeerr.ErrUnauthorized) {
		return true, nil
	}
	return false, err
}

func (s *Store) acceptCronIntegrationOccurrenceTx(
	ctx context.Context,
	tx pgx.Tx,
	q *dbsqlc.Queries,
	current CronTriggerRecord,
	unavailable bool,
	firing ClaimedCronTrigger,
	receiptKey string,
) (integrationstore.IntegrationInboxRecord, error) {
	if unavailable {
		return integrationstore.IntegrationInboxRecord{}, &cronIntegrationSkipError{
			message: "Scheduled integration action skipped: integration is unavailable.",
			err:     fmt.Errorf("integration is unavailable: %w", storeerr.ErrConflict),
		}
	}
	integration, err := s.integrations.GetIntegrationByIDTx(ctx, tx, current.Target.ID)
	if err != nil {
		return integrationstore.IntegrationInboxRecord{}, err
	}
	if _, err := time.LoadLocation(current.Timezone); err != nil {
		return integrationstore.IntegrationInboxRecord{}, &cronIntegrationSkipError{
			message: "Scheduled integration action skipped: invalid timezone.", err: storeerr.InvalidRequest(err),
		}
	}
	event := integrationstore.ScheduledIntegrationEvent{
		TriggerID: current.ID, Occurrence: cronIntegrationOccurrence(current, firing), Settings: current.Target.Settings,
	}
	launch, err := integrationdefinition.PrepareThreadSchedule(
		integration.IntegrationKind, event.Settings, event.Occurrence,
	)
	if err != nil {
		return integrationstore.IntegrationInboxRecord{}, &cronIntegrationSkipError{
			message: "Scheduled integration action skipped: invalid settings.", err: storeerr.InvalidRequest(err),
		}
	}
	denied, err := q.CronTriggerManagedWorkDenied(ctx, dbsqlc.CronTriggerManagedWorkDeniedParams{
		ProjectID: current.ProjectID, AgentProfileID: &launch.ProfileID,
	})
	if err != nil {
		return integrationstore.IntegrationInboxRecord{}, err
	}
	if denied {
		return integrationstore.IntegrationInboxRecord{}, &cronIntegrationSkipError{
			message: "Scheduled integration action skipped: insufficient Omnara credits.",
			code:    storeerr.ManagedWorkAdmissionDeniedCode,
			err:     storeerr.ErrManagedWorkAdmissionDenied,
		}
	}
	receipt, _, err := s.integrations.AcceptScheduledIntegrationEventTx(
		ctx,
		tx,
		integrationstore.AcceptScheduledIntegrationEventInput{
			ProjectID: current.ProjectID, IntegrationID: current.Target.ID, ReceiptKey: receiptKey, Event: event,
		},
	)
	if errors.Is(err, storeerr.ErrInvalidRequest) || errors.Is(err, storeerr.ErrIdempotencyConflict) {
		return integrationstore.IntegrationInboxRecord{}, &cronIntegrationSkipError{
			message: "Scheduled integration action skipped: occurrence could not be accepted.", err: err,
		}
	}
	if err != nil {
		return integrationstore.IntegrationInboxRecord{}, fmt.Errorf("accept scheduled integration event: %w", err)
	}
	return receipt, nil
}

func cronIntegrationOccurrence(current CronTriggerRecord, firing ClaimedCronTrigger) cronschedule.Occurrence {
	return cronschedule.Occurrence{
		Name: current.Name, DueAt: firing.DueAt, FiredAt: firing.FiredAt,
		LastFiredAt: current.LastFiredAt, Timezone: current.Timezone,
	}
}

func (s *Store) queueCreditsSkipNoticeTx(
	ctx context.Context,
	tx pgx.Tx,
	current CronTriggerRecord,
	claimed ClaimedCronTrigger,
	receiptKey string,
	now time.Time,
) error {
	due, err := creditsSkipNoticeDue(current, now)
	if err != nil || !due {
		return err
	}
	var settings integrationdefinition.ThreadScheduleSettings
	if err := json.Unmarshal(current.Target.Settings, &settings); err != nil {
		return fmt.Errorf("decode scheduled integration settings: %w", err)
	}
	input := integrationstore.AcceptScheduledIntegrationEventInput{
		ProjectID: current.ProjectID, IntegrationID: current.Target.ID, ReceiptKey: receiptKey,
		Event: integrationstore.ScheduledIntegrationEvent{
			TriggerID: current.ID, Occurrence: cronIntegrationOccurrence(current, claimed),
			SkipNotice: &integrationstore.ScheduledSkipNotice{ChannelID: settings.ChannelID},
		},
	}
	_, _, err = s.integrations.AcceptScheduledIntegrationEventTx(ctx, tx, input)
	return err
}

func creditsSkipNoticeDue(current CronTriggerRecord, now time.Time) (bool, error) {
	report := current.FailureReport
	if report == nil || report.Code == nil || *report.Code != storeerr.ManagedWorkAdmissionDeniedCode {
		return true, nil
	}
	location, err := time.LoadLocation(current.Timezone)
	if err != nil {
		return false, err
	}
	lastYear, lastWeek := report.FailedAt.In(location).ISOWeek()
	year, week := now.In(location).ISOWeek()
	return lastYear != year || lastWeek != week, nil
}

func skipCronIntegrationEventTx(
	ctx context.Context,
	tx pgx.Tx,
	q *dbsqlc.Queries,
	claimed ClaimedCronTrigger,
	message string,
	code string,
) error {
	live, err := q.CronTriggerClaimIsLive(
		ctx,
		dbsqlc.CronTriggerClaimIsLiveParams{
			ProjectID:  claimed.ProjectID,
			ID:         claimed.TriggerID,
			ClaimToken: &claimed.ClaimToken,
		},
	)
	if err != nil {
		return err
	}
	if !live {
		return nil
	}
	if _, err := q.RecordCronTriggerFailure(ctx, dbsqlc.RecordCronTriggerFailureParams{
		ProjectID:      claimed.ProjectID,
		ID:             claimed.TriggerID,
		ClaimToken:     &claimed.ClaimToken,
		FailureMessage: message,
		WillRetry:      false,
		Code:           storeutil.TextFromEmpty(code),
	}); err != nil {
		return err
	}
	if err := completeCronTriggerFiringTx(ctx, q, CompleteCronTriggerFiringInput{
		ProjectID: claimed.ProjectID, TriggerID: claimed.TriggerID, ClaimToken: claimed.ClaimToken,
	}); err != nil {
		if !errors.Is(err, storeerr.ErrInvalidRequest) {
			return err
		}
		if _, err := q.DisableCronTrigger(ctx, dbsqlc.DisableCronTriggerParams{
			ProjectID: claimed.ProjectID, ID: claimed.TriggerID, FailureMessage: message,
		}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
