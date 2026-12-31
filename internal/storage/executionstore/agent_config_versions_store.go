package executionstore

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

// AgentProfileVersionReasonRestore marks a profile version that points the
// profile back at an earlier version's config.
const AgentProfileVersionReasonRestore = "restore"

// AgentProfileVersionRecord is one immutable entry in an agent profile's
// history: the config the profile pointed at from CreatedAt onward.
type AgentProfileVersionRecord struct {
	ProfileID  uuid.UUID
	Generation int
	ConfigID   uuid.UUID
	Reason     string
	Current    bool
	CreatedAt  time.Time
	Config     AgentConfigRecord
}

type ListAgentProfileVersionsInput struct {
	ProjectID uuid.UUID
	ProfileID uuid.UUID
	// BeforeGeneration, when positive, limits the page to older generations.
	BeforeGeneration int
	Limit            int
}

type ListAgentProfileVersionsResult struct {
	Versions []AgentProfileVersionRecord
	HasMore  bool
}

// ListAgentProfileVersions returns one page of a live profile's versions,
// newest generation first. It fails with not found when the profile does not
// exist or was deleted.
func (s *Store) ListAgentProfileVersions(
	ctx context.Context,
	input ListAgentProfileVersionsInput,
) (ListAgentProfileVersionsResult, error) {
	if input.ProjectID == uuid.Nil || input.ProfileID == uuid.Nil {
		return ListAgentProfileVersionsResult{}, errors.New("project and agent profile are required")
	}
	if input.Limit <= 0 {
		return ListAgentProfileVersionsResult{}, errors.New("limit must be positive")
	}
	beforeGeneration, err := optionalPositionBound(input.BeforeGeneration)
	if err != nil {
		return ListAgentProfileVersionsResult{}, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return ListAgentProfileVersionsResult{}, fmt.Errorf("begin list agent profile versions: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	qtx := s.q.WithTx(tx)
	if _, err := loadAgentProfileTx(ctx, qtx, input.ProjectID, input.ProfileID); err != nil {
		return ListAgentProfileVersionsResult{}, err
	}
	rows, err := qtx.ListAgentProfileVersions(ctx, dbsqlc.ListAgentProfileVersionsParams{
		ProjectID:        input.ProjectID,
		ProfileID:        input.ProfileID,
		BeforeGeneration: beforeGeneration,
		RowLimit:         int64(input.Limit) + 1,
	})
	if err != nil {
		return ListAgentProfileVersionsResult{}, fmt.Errorf("list agent profile versions: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return ListAgentProfileVersionsResult{}, fmt.Errorf("commit list agent profile versions: %w", err)
	}
	result := ListAgentProfileVersionsResult{}
	if len(rows) > input.Limit {
		result.HasMore = true
		rows = rows[:input.Limit]
	}
	result.Versions = make([]AgentProfileVersionRecord, 0, len(rows))
	for _, row := range rows {
		result.Versions = append(result.Versions, agentProfileVersionRecordFromListSQLC(input.ProfileID, row))
	}
	return result, nil
}

// GetAgentProfileVersion returns one version of a live profile with its full
// config.
func (s *Store) GetAgentProfileVersion(
	ctx context.Context,
	projectID, profileID uuid.UUID,
	generation int,
) (AgentProfileVersionRecord, error) {
	if projectID == uuid.Nil || profileID == uuid.Nil {
		return AgentProfileVersionRecord{}, errors.New("project and agent profile are required")
	}
	if generation <= 0 || generation > math.MaxInt32 {
		return AgentProfileVersionRecord{}, fmt.Errorf("agent profile version not found: %w", storeerr.ErrNotFound)
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return AgentProfileVersionRecord{}, fmt.Errorf("begin get agent profile version: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	qtx := s.q.WithTx(tx)
	record, err := loadAgentProfileVersionTx(ctx, qtx, projectID, profileID, generation)
	if err != nil {
		return AgentProfileVersionRecord{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AgentProfileVersionRecord{}, fmt.Errorf("commit get agent profile version: %w", err)
	}
	return record, nil
}

type RestoreAgentProfileVersionInput struct {
	ProjectID               uuid.UUID
	ProfileID               uuid.UUID
	Generation              int
	ExpectedCurrentConfigID uuid.UUID
	IdempotencyKey          string
}

// RestoreAgentProfileVersion points a profile back at an earlier version's
// config by appending a new version with reason restore. History is never
// rewritten, so restoring is itself undoable.
func (s *Store) RestoreAgentProfileVersion(
	ctx context.Context,
	input RestoreAgentProfileVersionInput,
) (AgentProfileRecord, error) {
	version, err := s.GetAgentProfileVersion(ctx, input.ProjectID, input.ProfileID, input.Generation)
	if err != nil {
		return AgentProfileRecord{}, err
	}
	return s.RetargetAgentProfile(ctx, RetargetAgentProfileInput{
		ProjectID:               input.ProjectID,
		ProfileID:               input.ProfileID,
		ExpectedCurrentConfigID: input.ExpectedCurrentConfigID,
		ConfigID:                version.ConfigID,
		Reason:                  AgentProfileVersionReasonRestore,
		IdempotencyKey:          input.IdempotencyKey,
	})
}

// AgentConfigVersionRecord is one config an agent ran with, in the order the
// configs took effect. Version 1 is the launch config.
type AgentConfigVersionRecord struct {
	AgentID      uuid.UUID
	Version      int
	Sequence     int64
	AgentInputID uuid.UUID
	ConfigID     uuid.UUID
	ActorID      uuid.UUID
	Reason       string
	Current      bool
	CreatedAt    time.Time
	Config       AgentConfigRecord
}

type ListAgentConfigVersionsInput struct {
	ProjectID uuid.UUID
	AgentID   uuid.UUID
	// BeforeVersion, when positive, limits the page to older versions.
	BeforeVersion int
	Limit         int
}

type ListAgentConfigVersionsResult struct {
	Versions []AgentConfigVersionRecord
	HasMore  bool
}

// ListAgentConfigVersions returns one page of the configs an agent has run
// with, newest first. Callers must have already resolved the agent.
func (s *Store) ListAgentConfigVersions(
	ctx context.Context,
	input ListAgentConfigVersionsInput,
) (ListAgentConfigVersionsResult, error) {
	if input.ProjectID == uuid.Nil || input.AgentID == uuid.Nil {
		return ListAgentConfigVersionsResult{}, errors.New("project and agent are required")
	}
	if input.Limit <= 0 {
		return ListAgentConfigVersionsResult{}, errors.New("limit must be positive")
	}
	beforeVersion, err := optionalPositionBound(input.BeforeVersion)
	if err != nil {
		return ListAgentConfigVersionsResult{}, err
	}
	rows, err := s.q.ListAgentConfigVersions(ctx, dbsqlc.ListAgentConfigVersionsParams{
		ProjectID:     input.ProjectID,
		AgentID:       input.AgentID,
		BeforeVersion: beforeVersion,
		RowLimit:      int64(input.Limit) + 1,
	})
	if err != nil {
		return ListAgentConfigVersionsResult{}, fmt.Errorf("list agent config versions: %w", err)
	}
	result := ListAgentConfigVersionsResult{}
	if len(rows) > input.Limit {
		result.HasMore = true
		rows = rows[:input.Limit]
	}
	result.Versions = make([]AgentConfigVersionRecord, 0, len(rows))
	for _, row := range rows {
		result.Versions = append(result.Versions, agentConfigVersionRecordFromSQLC(input.AgentID, row))
	}
	return result, nil
}

func loadAgentProfileVersionTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	projectID, profileID uuid.UUID,
	generation int,
) (AgentProfileVersionRecord, error) {
	profile, err := loadAgentProfileTx(ctx, qtx, projectID, profileID)
	if err != nil {
		return AgentProfileVersionRecord{}, err
	}
	row, err := qtx.GetAgentProfileVersionByGeneration(ctx, dbsqlc.GetAgentProfileVersionByGenerationParams{
		ProjectID:  projectID,
		ProfileID:  profileID,
		Generation: int32(generation), //nolint:gosec // bounded by the callers' MaxInt32 check.
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentProfileVersionRecord{}, fmt.Errorf("agent profile version not found: %w", storeerr.ErrNotFound)
	}
	if err != nil {
		return AgentProfileVersionRecord{}, fmt.Errorf("load agent profile version: %w", err)
	}
	config, err := loadAgentConfigTx(ctx, qtx, projectID, row.AgentConfigID)
	if err != nil {
		return AgentProfileVersionRecord{}, err
	}
	return AgentProfileVersionRecord{
		ProfileID:  profileID,
		Generation: int(row.Generation),
		ConfigID:   row.AgentConfigID,
		Reason:     row.Reason,
		Current:    int(row.Generation) == profile.CurrentGeneration,
		CreatedAt:  row.CreatedAt,
		Config:     config,
	}, nil
}

// optionalPositionBound converts a positive keyset bound to a query argument;
// zero means no bound.
func optionalPositionBound(position int) (bound *int32, err error) {
	if position == 0 {
		return
	}
	if position < 0 || position > math.MaxInt32 {
		return nil, storeerr.InvalidRequest(errors.New("cursor is out of range"))
	}
	value := int32(position)
	return &value, nil
}

func agentProfileVersionRecordFromListSQLC(
	profileID uuid.UUID,
	row dbsqlc.ListAgentProfileVersionsRow,
) AgentProfileVersionRecord {
	return AgentProfileVersionRecord{
		ProfileID:  profileID,
		Generation: int(row.Generation),
		ConfigID:   row.AgentConfigID,
		Reason:     row.Reason,
		Current:    row.IsCurrent,
		CreatedAt:  row.CreatedAt,
		Config: AgentConfigRecord{
			ID:                      row.ConfigID,
			OrgID:                   row.ConfigOrgID,
			ProjectID:               row.ConfigProjectID,
			Source:                  storeutil.TextOrEmpty(row.ConfigSource),
			SourceFormat:            storeutil.TextOrEmpty(row.ConfigSourceFormat),
			SourceHash:              storeutil.TextOrEmpty(row.ConfigSourceHash),
			ConfiguredModelID:       row.ConfigConfiguredModelID,
			CompiledDefinition:      row.ConfigCompiledDefinition,
			EffectiveDefinitionHash: row.ConfigEffectiveDefinitionHash,
			CreatedAt:               row.ConfigCreatedAt,
		},
	}
}

func agentConfigVersionRecordFromSQLC(
	agentID uuid.UUID,
	row dbsqlc.ListAgentConfigVersionsRow,
) AgentConfigVersionRecord {
	var actorID uuid.UUID
	if row.ActorID != nil {
		actorID = *row.ActorID
	}
	return AgentConfigVersionRecord{
		AgentID:      agentID,
		Version:      int(row.Version),
		Sequence:     row.Sequence,
		AgentInputID: row.AgentInputID,
		ConfigID:     row.AgentConfigID,
		ActorID:      actorID,
		Reason:       row.Reason,
		Current:      row.IsCurrent,
		CreatedAt:    row.CreatedAt,
		Config: AgentConfigRecord{
			ID:                      row.ConfigID,
			OrgID:                   row.ConfigOrgID,
			ProjectID:               row.ConfigProjectID,
			Source:                  storeutil.TextOrEmpty(row.ConfigSource),
			SourceFormat:            storeutil.TextOrEmpty(row.ConfigSourceFormat),
			SourceHash:              storeutil.TextOrEmpty(row.ConfigSourceHash),
			ConfiguredModelID:       row.ConfigConfiguredModelID,
			CompiledDefinition:      row.ConfigCompiledDefinition,
			EffectiveDefinitionHash: row.ConfigEffectiveDefinitionHash,
			CreatedAt:               row.ConfigCreatedAt,
		},
	}
}
