package crontrigger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/cronschedule"
	"github.com/omnara-ai/omnara/internal/machinepool"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

const (
	FireBatchSize                = 100
	fireIdempotencyTimestampSpec = time.RFC3339
)

type Service struct {
	execution    *executionstore.Store
	machinePools *machinepool.Manager
	logger       *slog.Logger
}

func NewService(
	execution *executionstore.Store,
	machinePools *machinepool.Manager,
	logger *slog.Logger,
) *Service {
	return &Service{execution: execution, machinePools: machinePools, logger: logger}
}

type FireStats struct {
	Claimed         int
	Queued          int
	Launched        int
	Inputs          int
	Disabled        int
	Failures        int
	ScheduledInputs int
}

func (s *Service) FireDueTriggers(ctx context.Context) (FireStats, error) {
	stats, err := s.fireDueCronTriggers(ctx)
	scheduled, scheduledErr := s.execution.ReleaseDueScheduledAgentInputs(ctx, FireBatchSize)
	stats.ScheduledInputs = scheduled.Released
	if scheduledErr != nil {
		err = errors.Join(err, fmt.Errorf("queue due scheduled agent inputs: %w", scheduledErr))
	}
	return stats, err
}

func (s *Service) fireDueCronTriggers(ctx context.Context) (FireStats, error) {
	claim, err := s.execution.ClaimDueCronTriggers(ctx, FireBatchSize)
	if err != nil {
		return FireStats{}, fmt.Errorf("claim due cron triggers: %w", err)
	}
	stats := FireStats{Claimed: len(claim.Claimed), Disabled: len(claim.Disabled)}
	for _, disabled := range claim.Disabled {
		s.logger.Error(
			"disabled cron trigger with unparseable schedule",
			"cron_trigger_id", disabled,
		)
	}
	for _, trigger := range claim.Claimed {
		if trigger.Target.Kind == executionstore.CronTriggerTargetIntegration {
			queued, err := s.execution.CreateCronTriggerIntegrationEvent(ctx, trigger)
			if err != nil {
				stats.Failures++
				s.logger.Error("queue scheduled integration action", "cron_trigger_id", trigger.TriggerID, "error", err)
				if recordErr := s.execution.RecordCronTriggerFailure(ctx, executionstore.CronTriggerFailureParams{
					ProjectID: trigger.ProjectID, TriggerID: trigger.TriggerID, ClaimToken: trigger.ClaimToken,
					Message: "Scheduled integration action could not be queued.", WillRetry: true,
				}); recordErr != nil {
					s.logger.Error("record integration cron failure", "cron_trigger_id", trigger.TriggerID, "error", recordErr)
				}
			} else if queued {
				stats.Queued++
			}
			continue
		}
		if err := s.fireTrigger(ctx, trigger); err != nil {
			retry := !permanentFireError(err)
			failure := executionstore.CronTriggerFailureParams{
				ProjectID:  trigger.ProjectID,
				TriggerID:  trigger.TriggerID,
				ClaimToken: trigger.ClaimToken,
				Message:    err.Error(),
				WillRetry:  retry,
			}
			if errors.Is(err, storeerr.ErrManagedWorkAdmissionDenied) {
				failure.Message = storeerr.InsufficientOmnaraCreditsMessage
				failure.Code = storeerr.ManagedWorkAdmissionDeniedCode
			} else {
				stats.Failures++
				s.logger.Error(
					"fire cron trigger",
					"cron_trigger_id", trigger.TriggerID,
					"project_id", trigger.ProjectID,
					"target_kind", trigger.Target.Kind,
					"will_retry", retry,
					"error", err,
				)
			}
			var recordErr error
			if retry {
				recordErr = s.execution.RecordCronTriggerFailure(ctx, failure)
			} else {
				recordErr = s.execution.SkipCronTriggerFiring(ctx, failure)
			}
			if recordErr != nil {
				s.logger.Error(
					"record cron trigger failure",
					"cron_trigger_id", trigger.TriggerID,
					"project_id", trigger.ProjectID,
					"error", recordErr,
				)
			}
			continue
		}
		if trigger.Target.Kind == executionstore.CronTriggerTargetAgent {
			stats.Inputs++
			// Agent input delivery completes the firing in the same transaction.
			continue
		}
		stats.Launched++
		if err := s.execution.CompleteCronTriggerFiring(ctx, executionstore.CompleteCronTriggerFiringInput{
			ProjectID:  trigger.ProjectID,
			TriggerID:  trigger.TriggerID,
			ClaimToken: trigger.ClaimToken,
			Fired:      true,
		}); err != nil {
			s.logger.Error(
				"complete cron trigger firing",
				"cron_trigger_id", trigger.TriggerID,
				"project_id", trigger.ProjectID,
				"error", err,
			)
		}
	}
	return stats, nil
}

func (s *Service) Run(
	ctx context.Context,
	projectID, triggerID uuid.UUID,
	idempotencyKey string,
) (uuid.UUID, error) {
	trigger, err := s.execution.PrepareCronTriggerRun(ctx, projectID, triggerID)
	if err != nil {
		return uuid.Nil, err
	}
	if trigger.Target.Kind == executionstore.CronTriggerTargetIntegration {
		return uuid.Nil, s.execution.RunCronTriggerIntegrationEvent(ctx, trigger, idempotencyKey)
	}
	message, err := renderCronTriggerMessage(trigger)
	if err != nil {
		return uuid.Nil, err
	}
	key := executionstore.CronTriggerRunIdempotencyKey(trigger.TriggerID, idempotencyKey)
	switch trigger.Target.Kind {
	case executionstore.CronTriggerTargetAgentProfile:
		return s.launchFromProfile(ctx, trigger, message, key)
	case executionstore.CronTriggerTargetAgent:
		actor, contentBlocks, err := cronTriggerInput(trigger, message)
		if err != nil {
			return uuid.Nil, err
		}
		if _, _, _, err := s.execution.CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID:      trigger.ProjectID,
			AgentID:        trigger.Target.ID,
			Actor:          actor,
			ContentBlocks:  contentBlocks,
			DeliveryMode:   executionstore.AgentInputDeliveryMode(trigger.Target.DeliveryMode),
			IdempotencyKey: key,
			CronTriggered:  true,
		}); err != nil {
			return uuid.Nil, fmt.Errorf("send cron trigger input: %w", err)
		}
		return trigger.Target.ID, nil
	default:
		return uuid.Nil, fmt.Errorf("unsupported cron trigger target kind %q", trigger.Target.Kind)
	}
}

func (s *Service) fireTrigger(ctx context.Context, trigger executionstore.ClaimedCronTrigger) error {
	message, err := renderCronTriggerMessage(trigger)
	if err != nil {
		return err
	}
	idempotencyKey := fireIdempotencyKey(trigger)
	switch trigger.Target.Kind {
	case executionstore.CronTriggerTargetAgentProfile:
		_, err := s.launchFromProfile(ctx, trigger, message, idempotencyKey)
		return err
	case executionstore.CronTriggerTargetAgent:
		return s.sendAgentInput(ctx, trigger, message, idempotencyKey)
	default:
		return fmt.Errorf("unsupported cron trigger target kind %q", trigger.Target.Kind)
	}
}

func renderCronTriggerMessage(trigger executionstore.ClaimedCronTrigger) (string, error) {
	data, err := cronschedule.OccurrenceMessageData(
		trigger.Name,
		trigger.FiredAt,
		trigger.LastFiredAt,
		trigger.DueAt,
		trigger.Timezone,
	)
	if err != nil {
		return "", fmt.Errorf("cron trigger timezone: %s: %w", err.Error(), storeerr.ErrInvalidRequest)
	}
	message, err := cronschedule.RenderMessage(trigger.MessageTemplate, data)
	if err != nil {
		return "", fmt.Errorf("render cron trigger message: %s: %w", err.Error(), storeerr.ErrInvalidRequest)
	}
	return message, nil
}

func (s *Service) launchFromProfile(
	ctx context.Context,
	trigger executionstore.ClaimedCronTrigger,
	message string,
	idempotencyKey string,
) (uuid.UUID, error) {
	actor, err := executionstore.CronTriggerActor(trigger.OrgID, trigger.TriggerID, trigger.Name)
	if err != nil {
		return uuid.Nil, err
	}
	launch, err := s.execution.LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: trigger.ProjectID,
		ProfileID: trigger.Target.ID,
		LaunchedBy: identitystore.PrincipalRecord{
			Type: identitystore.PrincipalTypeSystem,
			ID:   trigger.TriggerID,
		},
		Message:        message,
		MessageActor:   actor,
		IdempotencyKey: idempotencyKey,
		CronTriggered:  true,
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("launch agent from profile: %w", err)
	}
	if s.machinePools != nil {
		s.machinePools.StartLaunchProvisioning(
			ctx,
			s.logger,
			launch.Agent.OrgID,
			launch.ProvisionMachineIDs,
		)
	}
	return launch.Agent.ID, nil
}

func (s *Service) sendAgentInput(
	ctx context.Context,
	trigger executionstore.ClaimedCronTrigger,
	message string,
	idempotencyKey string,
) error {
	actor, contentBlocks, err := cronTriggerInput(trigger, message)
	if err != nil {
		return err
	}
	if err := s.execution.CreateCronTriggerAgentInput(ctx, executionstore.CreateCronTriggerAgentInputInput{
		Trigger:        trigger,
		Actor:          actor,
		ContentBlocks:  contentBlocks,
		IdempotencyKey: idempotencyKey,
	}); err != nil {
		return fmt.Errorf("send cron trigger input: %w", err)
	}
	return nil
}

func cronTriggerInput(
	trigger executionstore.ClaimedCronTrigger,
	message string,
) (*executionstore.ActorParams, json.RawMessage, error) {
	actor, err := executionstore.CronTriggerActor(trigger.OrgID, trigger.TriggerID, trigger.Name)
	if err != nil {
		return nil, nil, err
	}
	contentBlocks, err := json.Marshal([]map[string]any{{"type": "text", "text": message}})
	if err != nil {
		return nil, nil, fmt.Errorf("marshal cron trigger message: %w", err)
	}
	return actor, contentBlocks, nil
}

func permanentFireError(err error) bool {
	return errors.Is(err, storeerr.ErrAgentBacklogFull) ||
		errors.Is(err, storeerr.ErrManagedWorkAdmissionDenied) ||
		errors.Is(err, storeerr.ErrNotFound) ||
		errors.Is(err, storeerr.ErrInvalidRequest) ||
		errors.Is(err, storeerr.ErrIdempotencyConflict)
}

func fireIdempotencyKey(trigger executionstore.ClaimedCronTrigger) string {
	return "cron_trigger:" + trigger.TriggerID.String() + ":" +
		trigger.DueAt.UTC().Format(fireIdempotencyTimestampSpec)
}
