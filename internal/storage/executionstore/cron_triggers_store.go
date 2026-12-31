package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/cronschedule"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/resourcename"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/resourceguard"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type CronTriggerTargetKind string

const (
	CronTriggerTargetIntegration  CronTriggerTargetKind = "integration"
	CronTriggerTargetAgent        CronTriggerTargetKind = "agent"
	CronTriggerTargetAgentProfile CronTriggerTargetKind = "profile"
)

type CronTriggerDeliveryMode string

const (
	CronTriggerDeliveryModeQueued   CronTriggerDeliveryMode = "queued"
	CronTriggerDeliveryModeSteering CronTriggerDeliveryMode = "steering"
)

type CronTriggerTarget struct {
	Settings     json.RawMessage
	Kind         CronTriggerTargetKind
	ID           uuid.UUID
	DeliveryMode CronTriggerDeliveryMode
}

type CreateCronTriggerInput struct {
	OrgID                     uuid.UUID
	ProjectID                 uuid.UUID
	Name                      string
	Target                    CronTriggerTarget
	CronExpression            string
	Timezone                  string
	MessageTemplate           string
	Enabled                   bool
	IdempotencyKey            string
	CreatedByAgentID          uuid.UUID
	MaxTriggersCreatedByAgent int
}

type UpdateCronTriggerInput struct {
	ProjectID       uuid.UUID
	TriggerID       uuid.UUID
	Name            *string
	CronExpression  *string
	Timezone        *string
	MessageTemplate *string
	Target          *CronTriggerTarget
	Enabled         *bool
}

type CronTriggerRecord struct {
	ID              uuid.UUID                 `json:"id"`
	OrgID           uuid.UUID                 `json:"org_id"`
	ProjectID       uuid.UUID                 `json:"project_id"`
	Name            string                    `json:"name"`
	Target          CronTriggerTarget         `json:"target"`
	CronExpression  string                    `json:"cron_expression"`
	Timezone        string                    `json:"timezone"`
	MessageTemplate string                    `json:"message_template"`
	Enabled         bool                      `json:"enabled"`
	LastFiredAt     *time.Time                `json:"last_fired_at"`
	NextFireAfter   *time.Time                `json:"next_fire_after"`
	FailureReport   *CronTriggerFailureReport `json:"failure_report"`
	LastRun         *CronTriggerLastRun       `json:"last_run"`
	IdempotencyKey  string                    `json:"-"`
	CreatedAt       time.Time                 `json:"created_at"`
	UpdatedAt       time.Time                 `json:"updated_at"`
	Created         bool                      `json:"-"`
}

type CronTriggerLastRun struct {
	State          CronTriggerLastRunState `json:"state"`
	CreatedAt      time.Time               `json:"created_at"`
	UpdatedAt      time.Time               `json:"updated_at"`
	FailureMessage *string                 `json:"failure_message"`
}

type CronTriggerLastRunState string

const (
	CronTriggerLastRunQueued     CronTriggerLastRunState = "queued"
	CronTriggerLastRunProcessing CronTriggerLastRunState = "processing"
	CronTriggerLastRunCompleted  CronTriggerLastRunState = "completed"
	CronTriggerLastRunFailed     CronTriggerLastRunState = "failed"
)

type CronTriggerFailureReport struct {
	Message   string    `json:"message"`
	WillRetry bool      `json:"will_retry"`
	FailedAt  time.Time `json:"failed_at"`
	Code      *string   `json:"code"`
}

func normalizeCreateCronTriggerInput(input CreateCronTriggerInput) (CreateCronTriggerInput, error) {
	if input.ProjectID == uuid.Nil {
		return CreateCronTriggerInput{}, errors.New("project id is required")
	}
	if input.Name == "" {
		return CreateCronTriggerInput{}, errors.New("cron trigger name is required")
	}
	normalizedName, err := resourcename.CanonicalizeRequired("cron trigger name", input.Name)
	if err != nil {
		return CreateCronTriggerInput{}, storeerr.InvalidRequest(err)
	}
	input.Name = normalizedName
	if input.Target.ID == uuid.Nil {
		return CreateCronTriggerInput{}, errors.New("cron trigger target is required")
	}
	if input.Target.Kind != CronTriggerTargetAgent && input.Target.Kind != CronTriggerTargetAgentProfile &&
		input.Target.Kind != CronTriggerTargetIntegration {
		return CreateCronTriggerInput{}, storeerr.InvalidRequest(errors.New("unsupported cron trigger target kind"))
	}
	if input.Target.Kind != CronTriggerTargetIntegration && input.MessageTemplate == "" {
		return CreateCronTriggerInput{}, storeerr.InvalidRequest(errors.New("cron trigger message template is required"))
	}
	if input.Timezone == "" {
		input.Timezone = "UTC"
	}
	if input.Target.Kind == CronTriggerTargetAgent && input.Target.DeliveryMode == "" {
		input.Target.DeliveryMode = CronTriggerDeliveryModeQueued
	}
	if err := validateCronTriggerDeliveryMode(input.Target.Kind, input.Target.DeliveryMode); err != nil {
		return CreateCronTriggerInput{}, err
	}
	if err := cronschedule.Validate(input.CronExpression, input.Timezone); err != nil {
		return CreateCronTriggerInput{}, fmt.Errorf("%s: %w", err.Error(), storeerr.ErrInvalidRequest)
	}
	if err := validateCronTriggerContent(input.Target, input.MessageTemplate); err != nil {
		return CreateCronTriggerInput{}, err
	}
	input.IdempotencyKey = cronTriggerCreateIdempotencyKey(input.IdempotencyKey)
	return input, nil
}

func (s *Store) CreateCronTrigger(
	ctx context.Context,
	input CreateCronTriggerInput,
) (CronTriggerRecord, error) {
	input, err := normalizeCreateCronTriggerInput(input)
	if err != nil {
		return CronTriggerRecord{}, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CronTriggerRecord{}, fmt.Errorf("begin create cron trigger: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	qtx := s.q.WithTx(tx)
	project, err := loadProjectTx(ctx, qtx, input.ProjectID)
	if err != nil {
		return CronTriggerRecord{}, err
	}
	input.OrgID = project.OrgID
	if err := lifecyclelock.EnterActiveProject(ctx, tx, input.OrgID, input.ProjectID); err != nil {
		return CronTriggerRecord{}, err
	}
	switch input.Target.Kind {
	case CronTriggerTargetIntegration:
		if err := integrationstore.LockIntegrationsTx(ctx, tx, input.ProjectID, nil, input.Target.ID); err != nil {
			return CronTriggerRecord{}, err
		}
		integration, err := s.integrations.GetIntegrationByIDTx(ctx, tx, input.Target.ID)
		if err != nil {
			return CronTriggerRecord{}, err
		}
		if err := validateCronIntegrationTarget(&input.Target, integration); err != nil {
			return CronTriggerRecord{}, err
		}
	case CronTriggerTargetAgentProfile:
		if _, err := lockAgentProfileForLaunchTx(ctx, qtx, input.ProjectID, input.Target.ID); err != nil {
			return CronTriggerRecord{}, err
		}
	case CronTriggerTargetAgent:
		if _, err := qtx.LockAgentInProject(ctx, dbsqlc.LockAgentInProjectParams{
			ProjectID: input.ProjectID, ID: input.Target.ID,
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return CronTriggerRecord{}, storeerr.ErrNotFound
			}
			return CronTriggerRecord{}, fmt.Errorf("lock cron trigger target agent: %w", err)
		}
		agent, err := loadAgentInProjectTx(ctx, tx, input.ProjectID, input.Target.ID)
		if err != nil {
			return CronTriggerRecord{}, err
		}
		if agent.ArchivedAt != nil {
			return CronTriggerRecord{}, fmt.Errorf(
				"cron trigger target agent is archived: %w",
				storeerr.ErrInvalidRequest,
			)
		}
	}
	record, err := createCronTriggerTx(ctx, qtx, input)
	if err != nil {
		return CronTriggerRecord{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CronTriggerRecord{}, fmt.Errorf("commit create cron trigger: %w", err)
	}
	return record, nil
}

// createCronTriggerTx inserts the trigger and enforces its quotas; the caller holds the project and target locks.
func createCronTriggerTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	input CreateCronTriggerInput,
) (CronTriggerRecord, error) {
	record, inserted, err := insertCronTriggerTx(ctx, qtx, input)
	if err != nil {
		return CronTriggerRecord{}, err
	}
	if !inserted {
		return record, nil
	}
	if err := lockResourceCreation(ctx, qtx, resourceCronTriggers, input.ProjectID.String()); err != nil {
		return CronTriggerRecord{}, err
	}
	limits, err := resolveResourceLimits(ctx, qtx, input.OrgID)
	if err != nil {
		return CronTriggerRecord{}, err
	}
	triggerCount, err := qtx.CountActiveCronTriggersForProject(
		ctx,
		dbsqlc.CountActiveCronTriggersForProjectParams{ProjectID: input.ProjectID},
	)
	if err != nil {
		return CronTriggerRecord{}, fmt.Errorf("count active cron triggers: %w", err)
	}
	if triggerCount > limits.MaxActiveCronTriggersPerProject {
		return CronTriggerRecord{}, resourceguard.LimitExceeded(
			"active cron triggers",
			limits.MaxActiveCronTriggersPerProject,
		)
	}
	if input.CreatedByAgentID != uuid.Nil && input.MaxTriggersCreatedByAgent > 0 {
		created, err := qtx.CountCronTriggersCreatedByAgent(ctx, dbsqlc.CountCronTriggersCreatedByAgentParams{
			ProjectID: input.ProjectID, AgentID: input.CreatedByAgentID,
		})
		if err != nil {
			return CronTriggerRecord{}, fmt.Errorf("count agent cron triggers: %w", err)
		}
		if created > int64(input.MaxTriggersCreatedByAgent) {
			return CronTriggerRecord{}, storeerr.InvalidRequest(fmt.Errorf(
				"you already have %d recurring schedules, the most allowed; delete one before creating another",
				input.MaxTriggersCreatedByAgent,
			))
		}
	}
	return record, nil
}

func (s *Store) GetCronTrigger(ctx context.Context, projectID, id uuid.UUID) (CronTriggerRecord, error) {
	if projectID == uuid.Nil || id == uuid.Nil {
		return CronTriggerRecord{}, errors.New("project and cron trigger are required")
	}
	row, err := s.q.GetCronTrigger(ctx, dbsqlc.GetCronTriggerParams{ProjectID: projectID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return CronTriggerRecord{}, storeerr.ErrNotFound
	}
	if err != nil {
		return CronTriggerRecord{}, fmt.Errorf("load cron trigger: %w", err)
	}
	return cronTriggerRecordFromSQLC(row)
}

type ListCronTriggersForProjectInput struct {
	ProjectID uuid.UUID
	Filters   CronTriggerListFilters
	List      listing.Options
	Limit     int
}

type CronTriggerListFilters struct {
	IntegrationID  uuid.UUID
	AgentProfileID uuid.UUID
	AgentID        uuid.UUID
}

type ListCronTriggersForProjectResult struct {
	Triggers []CronTriggerRecord
	HasMore  bool
	Next     listing.Cursor
}

func (s *Store) ListCronTriggersForProject(
	ctx context.Context,
	input ListCronTriggersForProjectInput,
) (ListCronTriggersForProjectResult, error) {
	if input.ProjectID == uuid.Nil {
		return ListCronTriggersForProjectResult{}, errors.New("project id is required")
	}
	if input.Limit <= 0 {
		return ListCronTriggersForProjectResult{}, errors.New("limit must be positive")
	}
	input.List = listing.Normalize(input.List)
	if !listing.SortAllowed(input.List.SortField, "name", "created_at", "updated_at") {
		return ListCronTriggersForProjectResult{}, errors.New("unsupported cron trigger list sort")
	}
	params := dbsqlc.ListCronTriggersForProjectParams{
		ProjectID: input.ProjectID, RowLimit: int64(input.Limit) + 1,
		NamePattern: input.List.NamePattern, SortField: input.List.SortField,
		SortDesc: input.List.SortDesc, CursorSet: input.List.After.Set,
		CursorKey: input.List.After.Key, CursorID: input.List.After.ID,
		IntegrationID:  storeutil.IDFromNil(input.Filters.IntegrationID),
		AgentProfileID: storeutil.IDFromNil(input.Filters.AgentProfileID),
		AgentID:        storeutil.IDFromNil(input.Filters.AgentID),
	}
	rows, err := s.q.ListCronTriggersForProject(ctx, params)
	if err != nil {
		return ListCronTriggersForProjectResult{}, fmt.Errorf("list cron triggers: %w", err)
	}
	result := ListCronTriggersForProjectResult{}
	if len(rows) > input.Limit {
		result.HasMore = true
		rows = rows[:input.Limit]
	}
	if result.HasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		result.Next = listing.Cursor{Set: true, Key: last.SortKey, ID: last.ID}
	}
	result.Triggers = make([]CronTriggerRecord, 0, len(rows))
	for _, row := range rows {
		record, err := cronTriggerRecordFromListSQLC(row)
		if err != nil {
			return ListCronTriggersForProjectResult{}, err
		}
		result.Triggers = append(result.Triggers, record)
	}
	return result, nil
}

func (s *Store) UpdateCronTrigger(
	ctx context.Context,
	input UpdateCronTriggerInput,
) (CronTriggerRecord, error) {
	if input.ProjectID == uuid.Nil || input.TriggerID == uuid.Nil {
		return CronTriggerRecord{}, errors.New("project and cron trigger are required")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CronTriggerRecord{}, fmt.Errorf("begin update cron trigger: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	qtx := s.q.WithTx(tx)
	project, err := loadProjectTx(ctx, qtx, input.ProjectID)
	if err != nil {
		return CronTriggerRecord{}, err
	}
	if err := lifecyclelock.EnterActiveProject(ctx, tx, project.OrgID, input.ProjectID); err != nil {
		return CronTriggerRecord{}, err
	}
	record, err := lockCronTriggerTx(ctx, qtx, input.ProjectID, input.TriggerID)
	if err != nil {
		return CronTriggerRecord{}, err
	}
	previous := record
	if input.Name != nil {
		record.Name = *input.Name
	}
	normalizedName, err := resourcename.CanonicalizeRequired("cron trigger name", record.Name)
	if err != nil {
		return CronTriggerRecord{}, storeerr.InvalidRequest(err)
	}
	record.Name = normalizedName
	if input.CronExpression != nil {
		record.CronExpression = *input.CronExpression
	}
	if input.Timezone != nil {
		if *input.Timezone == "" {
			return CronTriggerRecord{}, fmt.Errorf(
				"cron trigger timezone cannot be empty: %w",
				storeerr.ErrInvalidRequest,
			)
		}
		record.Timezone = *input.Timezone
	}
	if input.MessageTemplate != nil {
		if record.Target.Kind != CronTriggerTargetIntegration && *input.MessageTemplate == "" {
			return CronTriggerRecord{}, fmt.Errorf(
				"cron trigger message template cannot be empty: %w",
				storeerr.ErrInvalidRequest,
			)
		}
		record.MessageTemplate = *input.MessageTemplate
	}
	if input.Target != nil {
		if input.Target.Kind != record.Target.Kind || input.Target.ID != record.Target.ID {
			return CronTriggerRecord{}, fmt.Errorf(
				"cron trigger target type and ID cannot change: %w",
				storeerr.ErrInvalidRequest,
			)
		}
		record.Target.Settings = input.Target.Settings
		if input.Target.DeliveryMode != "" {
			record.Target.DeliveryMode = input.Target.DeliveryMode
		}
	}
	if input.Enabled != nil {
		record.Enabled = *input.Enabled
	}
	if err := validateCronTriggerDeliveryMode(record.Target.Kind, record.Target.DeliveryMode); err != nil {
		return CronTriggerRecord{}, err
	}
	if err := cronschedule.Validate(record.CronExpression, record.Timezone); err != nil {
		return CronTriggerRecord{}, fmt.Errorf("%s: %w", err.Error(), storeerr.ErrInvalidRequest)
	}
	if record.Enabled || input.MessageTemplate != nil || input.Target != nil {
		if err := validateCronTriggerContent(record.Target, record.MessageTemplate); err != nil {
			return CronTriggerRecord{}, err
		}
		if record.Target.Kind == CronTriggerTargetIntegration {
			integration, err := s.integrations.GetIntegrationByIDTx(ctx, tx, record.Target.ID)
			if err != nil {
				return CronTriggerRecord{}, err
			}
			if err := validateCronIntegrationTarget(&record.Target, integration); err != nil {
				return CronTriggerRecord{}, err
			}
		}
	}
	scheduleChanged := record.CronExpression != previous.CronExpression ||
		record.Timezone != previous.Timezone
	nextFireAfter := record.NextFireAfter
	switch {
	case !record.Enabled:
		nextFireAfter = nil
	case scheduleChanged || !previous.Enabled || record.NextFireAfter == nil:
		next, err := cronTriggerNextFireTx(ctx, qtx, record.CronExpression, record.Timezone)
		if err != nil {
			return CronTriggerRecord{}, err
		}
		nextFireAfter = &next
	}
	row, err := qtx.UpdateCronTrigger(ctx, dbsqlc.UpdateCronTriggerParams{
		Name:                record.Name,
		CronExpression:      record.CronExpression,
		Timezone:            record.Timezone,
		MessageTemplate:     record.MessageTemplate,
		DeliveryMode:        cronTriggerDeliveryModeColumn(record.Target),
		IntegrationSettings: cronIntegrationSettingsColumn(record.Target),
		Enabled:             record.Enabled,
		NextFireAfter:       nextFireAfter,
		ProjectID:           input.ProjectID,
		ID:                  input.TriggerID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return CronTriggerRecord{}, storeerr.ErrNotFound
	}
	if err != nil {
		if isUniqueViolationOnConstraint(err, "cron_triggers_active_name_idx") {
			return CronTriggerRecord{}, fmt.Errorf(
				"cron trigger name already exists: %w",
				storeerr.ErrConflict,
			)
		}
		return CronTriggerRecord{}, fmt.Errorf("update cron trigger: %w", err)
	}
	updated, err := cronTriggerRecordFromWriteSQLC(dbsqlc.InsertCronTriggerRow(row), record.OrgID)
	if err != nil {
		return CronTriggerRecord{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CronTriggerRecord{}, fmt.Errorf("commit update cron trigger: %w", err)
	}
	updated.LastRun = record.LastRun
	return updated, nil
}

func (s *Store) DeleteCronTrigger(ctx context.Context, projectID, id uuid.UUID) error {
	if projectID == uuid.Nil || id == uuid.Nil {
		return errors.New("project and cron trigger are required")
	}
	rows, err := s.q.DeleteCronTrigger(
		ctx,
		dbsqlc.DeleteCronTriggerParams{ProjectID: projectID, ID: id},
	)
	if err != nil {
		return fmt.Errorf("delete cron trigger: %w", err)
	}
	if rows == 0 {
		return storeerr.ErrNotFound
	}
	return nil
}

func insertCronTriggerTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	input CreateCronTriggerInput,
) (CronTriggerRecord, bool, error) {
	var nextFireAfter *time.Time
	if input.Enabled {
		next, err := cronTriggerNextFireTx(ctx, qtx, input.CronExpression, input.Timezone)
		if err != nil {
			return CronTriggerRecord{}, false, err
		}
		nextFireAfter = &next
	}
	params := dbsqlc.InsertCronTriggerParams{
		ProjectID:        input.ProjectID,
		Name:             input.Name,
		CronExpression:   input.CronExpression,
		Timezone:         input.Timezone,
		MessageTemplate:  input.MessageTemplate,
		DeliveryMode:     cronTriggerDeliveryModeColumn(input.Target),
		Enabled:          input.Enabled,
		NextFireAfter:    nextFireAfter,
		IdempotencyKey:   storeutil.TextFromEmpty(input.IdempotencyKey),
		CreatedByAgentID: storeutil.IDFromNil(input.CreatedByAgentID),
	}
	switch input.Target.Kind {
	case CronTriggerTargetIntegration:
		params.IntegrationID = &input.Target.ID
		params.IntegrationSettings = cronIntegrationSettingsColumn(input.Target)
	case CronTriggerTargetAgentProfile:
		params.AgentProfileID = &input.Target.ID
	case CronTriggerTargetAgent:
		params.AgentID = &input.Target.ID
	}
	row, err := qtx.InsertCronTrigger(ctx, params)
	if err == nil {
		record, err := cronTriggerRecordFromWriteSQLC(row, input.OrgID)
		if err != nil {
			return CronTriggerRecord{}, false, err
		}
		record.Created = true
		return record, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		if isUniqueViolationOnConstraint(err, "cron_triggers_active_name_idx") {
			return CronTriggerRecord{}, false, fmt.Errorf(
				"cron trigger name already exists: %w",
				storeerr.ErrConflict,
			)
		}
		return CronTriggerRecord{}, false, fmt.Errorf("create cron trigger: %w", err)
	}
	if input.IdempotencyKey == "" {
		return CronTriggerRecord{}, false, storeerr.ErrIdempotencyConflict
	}
	record, err := loadCronTriggerByIdempotencyKeyTx(ctx, qtx, input.ProjectID, input.IdempotencyKey)
	if err != nil {
		return CronTriggerRecord{}, false, err
	}
	if record.Name != input.Name ||
		!cronTriggerTargetsEqual(record.Target, input.Target) ||
		record.CronExpression != input.CronExpression ||
		record.Timezone != input.Timezone ||
		record.MessageTemplate != input.MessageTemplate ||
		record.Enabled != input.Enabled {
		return CronTriggerRecord{}, false, storeerr.ErrIdempotencyConflict
	}
	return record, false, nil
}

func lockCronTriggerTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	projectID, id uuid.UUID,
) (CronTriggerRecord, error) {
	row, err := qtx.GetCronTriggerForUpdate(
		ctx,
		dbsqlc.GetCronTriggerForUpdateParams{ProjectID: projectID, ID: id},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CronTriggerRecord{}, storeerr.ErrNotFound
	}
	if err != nil {
		return CronTriggerRecord{}, fmt.Errorf("lock cron trigger: %w", err)
	}
	return cronTriggerRecordFromSQLC(dbsqlc.GetCronTriggerRow(row))
}

func loadCronTriggerByIdempotencyKeyTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	projectID uuid.UUID,
	idempotencyKey string,
) (CronTriggerRecord, error) {
	row, err := qtx.GetCronTriggerByIdempotencyKey(
		ctx,
		dbsqlc.GetCronTriggerByIdempotencyKeyParams{
			ProjectID:      projectID,
			IdempotencyKey: idempotencyKey,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CronTriggerRecord{}, storeerr.ErrIdempotencyConflict
	}
	if err != nil {
		return CronTriggerRecord{}, fmt.Errorf("load idempotent cron trigger: %w", err)
	}
	return cronTriggerRecordFromSQLC(dbsqlc.GetCronTriggerRow(row))
}

type ClaimedCronTrigger struct {
	Timezone        string
	TriggerID       uuid.UUID
	ClaimToken      uuid.UUID
	OrgID           uuid.UUID
	ProjectID       uuid.UUID
	Name            string
	Target          CronTriggerTarget
	MessageTemplate string
	DueAt           time.Time
	FiredAt         time.Time
	LastFiredAt     *time.Time
}

type ClaimDueCronTriggersResult struct {
	Claimed  []ClaimedCronTrigger
	Disabled []uuid.UUID
}

const cronTriggerClaimLease = 5 * time.Minute

func (s *Store) ClaimDueCronTriggers(
	ctx context.Context,
	limit int32,
) (ClaimDueCronTriggersResult, error) {
	if limit <= 0 {
		return ClaimDueCronTriggersResult{}, errors.New("limit must be positive")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ClaimDueCronTriggersResult{}, fmt.Errorf("begin claim due cron triggers: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	qtx := s.q.WithTx(tx)
	now, err := qtx.DBNow(ctx)
	if err != nil {
		return ClaimDueCronTriggersResult{}, fmt.Errorf("load database time: %w", err)
	}
	rows, err := qtx.SelectDueCronTriggers(ctx, dbsqlc.SelectDueCronTriggersParams{
		RowLimit: int64(limit),
	})
	if err != nil {
		return ClaimDueCronTriggersResult{}, fmt.Errorf("select due cron triggers: %w", err)
	}
	result := ClaimDueCronTriggersResult{}
	claimedUntil := now.Add(cronTriggerClaimLease)
	for _, row := range rows {
		if _, nextErr := cronschedule.Next(row.CronExpression, row.Timezone, now); nextErr != nil {
			if _, err := qtx.DisableCronTrigger(ctx, dbsqlc.DisableCronTriggerParams{
				ProjectID: row.ProjectID, ID: row.ID,
				FailureMessage: cronTriggerFailureMessage(
					"disabled: evaluate cron schedule: " + nextErr.Error(),
				),
			}); err != nil {
				return ClaimDueCronTriggersResult{}, fmt.Errorf("disable cron trigger: %w", err)
			}
			result.Disabled = append(result.Disabled, row.ID)
			continue
		}
		claimToken, err := uuid.NewV7()
		if err != nil {
			return ClaimDueCronTriggersResult{}, fmt.Errorf("generate cron trigger claim token: %w", err)
		}
		if _, err := qtx.ClaimCronTrigger(ctx, dbsqlc.ClaimCronTriggerParams{
			ProjectID: row.ProjectID, ID: row.ID,
			ClaimedUntil: &claimedUntil, ClaimToken: &claimToken,
		}); err != nil {
			return ClaimDueCronTriggersResult{}, fmt.Errorf("claim cron trigger: %w", err)
		}
		result.Claimed = append(result.Claimed, ClaimedCronTrigger{
			Timezone:   row.Timezone,
			TriggerID:  row.ID,
			ClaimToken: claimToken,
			OrgID:      row.OrgID,
			ProjectID:  row.ProjectID,
			Name:       row.Name,
			Target: cronTriggerTargetFromColumns(
				row.AgentProfileID,
				row.AgentID,
				row.DeliveryMode,
				row.IntegrationID,
				row.IntegrationSettings,
			),
			MessageTemplate: row.MessageTemplate,
			DueAt:           storeutil.TimeOrZero(row.NextFireAfter),
			FiredAt:         now,
			LastFiredAt:     row.LastFiredAt,
		})
	}
	if err := tx.Commit(ctx); err != nil {
		return ClaimDueCronTriggersResult{}, fmt.Errorf("commit claim due cron triggers: %w", err)
	}
	return result, nil
}

type CompleteCronTriggerFiringInput struct {
	ProjectID  uuid.UUID
	TriggerID  uuid.UUID
	ClaimToken uuid.UUID
	Fired      bool
}

func (s *Store) CompleteCronTriggerFiring(
	ctx context.Context,
	input CompleteCronTriggerFiringInput,
) error {
	if input.ProjectID == uuid.Nil || input.TriggerID == uuid.Nil || input.ClaimToken == uuid.Nil {
		return errors.New("project, cron trigger, and claim token are required")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin complete cron trigger firing: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := completeCronTriggerFiringTx(ctx, s.q.WithTx(tx), input); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return nil
		}
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit complete cron trigger firing: %w", err)
	}
	return nil
}

func completeCronTriggerFiringTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	input CompleteCronTriggerFiringInput,
) error {
	row, err := qtx.GetCronTriggerForUpdate(
		ctx,
		dbsqlc.GetCronTriggerForUpdateParams{ProjectID: input.ProjectID, ID: input.TriggerID},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return storeerr.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("lock cron trigger for completion: %w", err)
	}
	record, err := cronTriggerRecordFromSQLC(dbsqlc.GetCronTriggerRow(row))
	if err != nil {
		return err
	}
	var nextFireAfter *time.Time
	if record.Enabled {
		next, err := cronTriggerNextFireTx(ctx, qtx, record.CronExpression, record.Timezone)
		if err != nil {
			return err
		}
		nextFireAfter = &next
	}
	rows, err := qtx.CompleteCronTriggerFiring(ctx, dbsqlc.CompleteCronTriggerFiringParams{
		ProjectID:     input.ProjectID,
		ID:            input.TriggerID,
		ClaimToken:    &input.ClaimToken,
		NextFireAfter: nextFireAfter,
		Fired:         input.Fired,
	})
	if err != nil {
		return fmt.Errorf("complete cron trigger firing: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("cron trigger claim was taken over: %w", storeerr.ErrConflict)
	}
	return nil
}

const maxCronTriggerFailureMessageBytes = 4 * 1024

type CronTriggerFailureParams struct {
	ProjectID  uuid.UUID
	TriggerID  uuid.UUID
	ClaimToken uuid.UUID
	Message    string
	Code       string
	WillRetry  bool
}

func (s *Store) RecordCronTriggerFailure(
	ctx context.Context,
	params CronTriggerFailureParams,
) error {
	if params.ProjectID == uuid.Nil || params.TriggerID == uuid.Nil || params.ClaimToken == uuid.Nil {
		return errors.New("project, cron trigger, and claim token are required")
	}
	rows, err := s.q.RecordCronTriggerFailure(ctx, dbsqlc.RecordCronTriggerFailureParams{
		ProjectID:      params.ProjectID,
		ID:             params.TriggerID,
		ClaimToken:     &params.ClaimToken,
		FailureMessage: cronTriggerFailureMessage(params.Message),
		WillRetry:      params.WillRetry,
		Code:           storeutil.TextFromEmpty(params.Code),
	})
	if err != nil {
		return fmt.Errorf("record cron trigger failure: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("cron trigger claim was taken over: %w", storeerr.ErrConflict)
	}
	return nil
}

func (s *Store) SkipCronTriggerFiring(ctx context.Context, params CronTriggerFailureParams) error {
	if params.ProjectID == uuid.Nil || params.TriggerID == uuid.Nil || params.ClaimToken == uuid.Nil {
		return errors.New("project, cron trigger, and claim token are required")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin skip cron trigger firing: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return skipCronTriggerFiringTx(ctx, tx, s.q.WithTx(tx), params)
}

func skipCronTriggerFiringTx(
	ctx context.Context,
	tx pgx.Tx,
	q *dbsqlc.Queries,
	params CronTriggerFailureParams,
) error {
	live, err := q.CronTriggerClaimIsLive(
		ctx,
		dbsqlc.CronTriggerClaimIsLiveParams{
			ProjectID:  params.ProjectID,
			ID:         params.TriggerID,
			ClaimToken: &params.ClaimToken,
		},
	)
	if err != nil {
		return err
	}
	if !live {
		return nil
	}
	message := cronTriggerFailureMessage(params.Message)
	if _, err := q.RecordCronTriggerFailure(ctx, dbsqlc.RecordCronTriggerFailureParams{
		ProjectID:      params.ProjectID,
		ID:             params.TriggerID,
		ClaimToken:     &params.ClaimToken,
		FailureMessage: message,
		WillRetry:      false,
		Code:           storeutil.TextFromEmpty(params.Code),
	}); err != nil {
		return err
	}
	if err := completeCronTriggerFiringTx(ctx, q, CompleteCronTriggerFiringInput{
		ProjectID: params.ProjectID, TriggerID: params.TriggerID, ClaimToken: params.ClaimToken,
	}); err != nil {
		if !errors.Is(err, storeerr.ErrInvalidRequest) {
			return err
		}
		if _, err := q.DisableCronTrigger(ctx, dbsqlc.DisableCronTriggerParams{
			ProjectID: params.ProjectID, ID: params.TriggerID, FailureMessage: message,
		}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Store) PrepareCronTriggerRun(ctx context.Context, projectID, triggerID uuid.UUID) (ClaimedCronTrigger, error) {
	record, err := s.GetCronTrigger(ctx, projectID, triggerID)
	if err != nil {
		return ClaimedCronTrigger{}, err
	}
	now, err := s.q.DBNow(ctx)
	if err != nil {
		return ClaimedCronTrigger{}, fmt.Errorf("load database time: %w", err)
	}
	return ClaimedCronTrigger{
		Timezone:        record.Timezone,
		TriggerID:       record.ID,
		OrgID:           record.OrgID,
		ProjectID:       record.ProjectID,
		Name:            record.Name,
		Target:          record.Target,
		MessageTemplate: record.MessageTemplate,
		DueAt:           now,
		FiredAt:         now,
		LastFiredAt:     record.LastFiredAt,
	}, nil
}

func (s *Store) AgentConfigManagedWorkDenied(ctx context.Context, projectID, configID uuid.UUID) (bool, error) {
	return s.q.CronTriggerManagedWorkDenied(ctx, dbsqlc.CronTriggerManagedWorkDeniedParams{
		ProjectID: projectID, AgentConfigID: &configID, IncludeMachines: true,
	})
}

func requireCronTriggerWorkAllowedTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	params dbsqlc.CronTriggerManagedWorkDeniedParams,
) error {
	denied, err := qtx.CronTriggerManagedWorkDenied(ctx, params)
	if err != nil {
		return fmt.Errorf("check managed work admission: %w", err)
	}
	if denied {
		return storeerr.ErrManagedWorkAdmissionDenied
	}
	return nil
}

func cronTriggerFailureMessage(message string) string {
	if len(message) > maxCronTriggerFailureMessageBytes {
		message = strings.ToValidUTF8(message[:maxCronTriggerFailureMessageBytes], "")
	}
	return message
}

func cronTriggerNextFireTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	expression, timezone string,
) (time.Time, error) {
	now, err := qtx.DBNow(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("load database time: %w", err)
	}
	next, err := cronschedule.Next(expression, timezone, now)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s: %w", err.Error(), storeerr.ErrInvalidRequest)
	}
	return next, nil
}

func cronTriggerTargetFromColumns(
	agentProfileID, agentID *uuid.UUID,
	deliveryMode string,
	integrationID *uuid.UUID,
	settings *json.RawMessage,
) CronTriggerTarget {
	if integrationID != nil {
		target := CronTriggerTarget{
			Kind: CronTriggerTargetIntegration,
			ID:   *integrationID,
		}
		if settings != nil {
			target.Settings = *settings
		}
		return target
	}
	if agentProfileID != nil {
		return CronTriggerTarget{Kind: CronTriggerTargetAgentProfile, ID: *agentProfileID}
	}
	return CronTriggerTarget{
		Kind:         CronTriggerTargetAgent,
		ID:           storeutil.IDFromPtr(agentID),
		DeliveryMode: CronTriggerDeliveryMode(deliveryMode),
	}
}

func validateCronTriggerDeliveryMode(kind CronTriggerTargetKind, mode CronTriggerDeliveryMode) error {
	if kind == CronTriggerTargetAgentProfile || kind == CronTriggerTargetIntegration {
		if mode != "" {
			return fmt.Errorf("delivery mode is only supported for agent targets: %w", storeerr.ErrInvalidRequest)
		}
		return nil
	}
	if mode != CronTriggerDeliveryModeQueued && mode != CronTriggerDeliveryModeSteering {
		return fmt.Errorf(
			"cron trigger delivery mode must be queued or steering: %w",
			storeerr.ErrInvalidRequest,
		)
	}
	return nil
}

func CronTriggerRunIdempotencyKey(triggerID uuid.UUID, key string) string {
	if key == "" {
		return ""
	}
	return "cron_trigger.run:" + triggerID.String() + ":" + key
}

func cronTriggerCreateIdempotencyKey(key string) string {
	if key == "" {
		return ""
	}
	return "cron_trigger.create:" + key
}

func cronTriggerDeliveryModeColumn(target CronTriggerTarget) string {
	if target.Kind == CronTriggerTargetAgentProfile || target.Kind == CronTriggerTargetIntegration {
		return string(CronTriggerDeliveryModeQueued)
	}
	return string(target.DeliveryMode)
}

func cronIntegrationSettingsColumn(target CronTriggerTarget) *json.RawMessage {
	if target.Kind != CronTriggerTargetIntegration {
		return nil
	}
	return &target.Settings
}

func cronTriggerTargetsEqual(a, b CronTriggerTarget) bool {
	if a.Kind != b.Kind || a.ID != b.ID || a.DeliveryMode != b.DeliveryMode {
		return false
	}
	if a.Settings == nil || b.Settings == nil {
		return a.Settings == nil && b.Settings == nil
	}
	return jsoncanonical.Equal(a.Settings, b.Settings)
}

func validateCronIntegrationTarget(
	target *CronTriggerTarget,
	integration integrationstore.IntegrationRecord,
) error {
	canonical, err := integrationdefinition.ValidateScheduleSettings(integration.IntegrationKind, target.Settings)
	if err != nil {
		return storeerr.InvalidRequest(err)
	}
	target.Settings = canonical
	return nil
}

func validateCronTriggerContent(target CronTriggerTarget, message string) error {
	if target.Kind == CronTriggerTargetIntegration {
		if len(target.Settings) == 0 {
			return storeerr.InvalidRequest(errors.New("integration schedule settings are required"))
		}
		if message != "" {
			return storeerr.InvalidRequest(errors.New("message template is only supported for agent and profile targets"))
		}
		return nil
	}
	if target.Settings != nil {
		return storeerr.InvalidRequest(errors.New("integration schedule settings require an integration target"))
	}
	if err := cronschedule.ValidateMessageTemplate(message); err != nil {
		return storeerr.InvalidRequest(err)
	}
	return nil
}
