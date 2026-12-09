package executionstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
)

type ModelUsageTotals struct {
	ModelCalls                  int64
	ModelCallsWithReportedCost  int64
	ModelCallsWithEffectiveCost int64
	InputTokensTotal            int64
	UncachedInputTokens         int64
	CacheReadInputTokens        int64
	CacheWriteInputTokens       int64
	OutputTokensTotal           int64
	ReasoningOutputTokens       int64
	ProviderReportedCostUSD     modelenvelope.ProviderReportedCostUSD
	EffectiveCostUSD            modelenvelope.ProviderReportedCostUSD
}

type ModelUsageRecord struct {
	ConfiguredModelID       uuid.UUID
	ConfiguredModelName     string
	ProviderModelSlug       string
	ModelProviderConfigID   uuid.UUID
	ModelProviderConfigName string
	Totals                  ModelUsageTotals
}

type UsageWindow struct {
	Since *time.Time
	Until *time.Time
}

func (w UsageWindow) validate() error {
	if w.Since != nil && w.Until != nil && !w.Until.After(*w.Since) {
		return errors.New("usage window until must be after since")
	}
	return nil
}

type SumOrgModelUsageInput struct {
	OrgID             uuid.UUID
	Window            UsageWindow
	IncludeProjectIDs []uuid.UUID
	ExcludeProjectIDs []uuid.UUID
}

type SumProjectModelUsageInput struct {
	OrgID     uuid.UUID
	ProjectID uuid.UUID
	Window    UsageWindow
}

type SumAgentProfileModelUsageInput struct {
	OrgID            uuid.UUID
	ProjectID        uuid.UUID
	AgentProfileID   uuid.UUID
	IncludeSubagents bool
	Window           UsageWindow
}

type SumAgentsModelUsageInput struct {
	OrgID     uuid.UUID
	ProjectID uuid.UUID
	AgentIDs  []uuid.UUID
	Window    UsageWindow
}

func (s *Store) SumOrgModelUsage(ctx context.Context, input SumOrgModelUsageInput) ([]ModelUsageRecord, error) {
	if input.OrgID == uuid.Nil {
		return nil, errors.New("org is required")
	}
	if len(input.IncludeProjectIDs) > 0 && len(input.ExcludeProjectIDs) > 0 {
		return nil, errors.New("include and exclude project filters are mutually exclusive")
	}
	if err := input.Window.validate(); err != nil {
		return nil, err
	}
	return s.sumModelUsage(ctx, dbsqlc.SumModelCallUsageByModelParams{
		OrgID:             input.OrgID,
		IncludeProjectIds: nilIfEmpty(input.IncludeProjectIDs),
		ExcludeProjectIds: nilIfEmpty(input.ExcludeProjectIDs),
		Since:             input.Window.Since,
		Until:             input.Window.Until,
	})
}

func (s *Store) SumProjectModelUsage(ctx context.Context, input SumProjectModelUsageInput) ([]ModelUsageRecord, error) {
	if input.OrgID == uuid.Nil || input.ProjectID == uuid.Nil {
		return nil, errors.New("org and project are required")
	}
	if err := input.Window.validate(); err != nil {
		return nil, err
	}
	return s.sumModelUsage(ctx, dbsqlc.SumModelCallUsageByModelParams{
		OrgID:     input.OrgID,
		ProjectID: &input.ProjectID,
		Since:     input.Window.Since,
		Until:     input.Window.Until,
	})
}

func (s *Store) SumAgentProfileModelUsage(
	ctx context.Context,
	input SumAgentProfileModelUsageInput,
) ([]ModelUsageRecord, error) {
	if input.OrgID == uuid.Nil || input.ProjectID == uuid.Nil || input.AgentProfileID == uuid.Nil {
		return nil, errors.New("org, project, and agent profile are required")
	}
	if err := input.Window.validate(); err != nil {
		return nil, err
	}
	return s.sumModelUsage(ctx, dbsqlc.SumModelCallUsageByModelParams{
		OrgID:                   input.OrgID,
		ProjectID:               &input.ProjectID,
		AgentProfileID:          &input.AgentProfileID,
		IncludeProfileSubagents: input.IncludeSubagents,
		Since:                   input.Window.Since,
		Until:                   input.Window.Until,
	})
}

func (s *Store) SumAgentsModelUsage(ctx context.Context, input SumAgentsModelUsageInput) ([]ModelUsageRecord, error) {
	if input.OrgID == uuid.Nil || input.ProjectID == uuid.Nil {
		return nil, errors.New("org and project are required")
	}
	if len(input.AgentIDs) == 0 {
		return nil, errors.New("at least one agent is required")
	}
	if err := input.Window.validate(); err != nil {
		return nil, err
	}
	return s.sumModelUsage(ctx, dbsqlc.SumModelCallUsageByModelParams{
		OrgID:     input.OrgID,
		ProjectID: &input.ProjectID,
		AgentIds:  input.AgentIDs,
		Since:     input.Window.Since,
		Until:     input.Window.Until,
	})
}

func nilIfEmpty(ids []uuid.UUID) []uuid.UUID {
	if len(ids) == 0 {
		return nil
	}
	return ids
}

func (s *Store) sumModelUsage(
	ctx context.Context,
	params dbsqlc.SumModelCallUsageByModelParams,
) ([]ModelUsageRecord, error) {
	rows, err := s.q.SumModelCallUsageByModel(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("sum model usage: %w", err)
	}
	records := make([]ModelUsageRecord, 0, len(rows))
	for _, row := range rows {
		cost, effective, ok := usageCosts(row.ProviderReportedCostUsd, row.EffectiveCostUsd)
		if !ok {
			return nil, fmt.Errorf("sum model usage: invalid cost totals %q, %q",
				row.ProviderReportedCostUsd, row.EffectiveCostUsd)
		}
		records = append(records, ModelUsageRecord{
			ConfiguredModelID:       row.ConfiguredModelID,
			ConfiguredModelName:     row.ConfiguredModelName,
			ProviderModelSlug:       row.ProviderModelSlug,
			ModelProviderConfigID:   row.ModelProviderConfigID,
			ModelProviderConfigName: row.ModelProviderConfigName,
			Totals: ModelUsageTotals{
				ModelCalls:                  row.ModelCalls,
				ModelCallsWithReportedCost:  row.ModelCallsWithReportedCost,
				ModelCallsWithEffectiveCost: row.ModelCallsWithEffectiveCost,
				InputTokensTotal:            row.InputTokensTotal,
				UncachedInputTokens:         row.UncachedInputTokens,
				CacheReadInputTokens:        row.CacheReadInputTokens,
				CacheWriteInputTokens:       row.CacheWriteInputTokens,
				OutputTokensTotal:           row.OutputTokensTotal,
				ReasoningOutputTokens:       row.ReasoningOutputTokens,
				ProviderReportedCostUSD:     cost,
				EffectiveCostUSD:            effective,
			},
		})
	}
	return records, nil
}

func SumModelUsageTotals(records []ModelUsageRecord) (ModelUsageTotals, error) {
	totals := make([]ModelUsageTotals, 0, len(records))
	for _, record := range records {
		totals = append(totals, record.Totals)
	}
	return sumModelUsageTotals(totals)
}

func sumModelUsageTotals(items []ModelUsageTotals) (ModelUsageTotals, error) {
	var totals ModelUsageTotals
	costs := make([]string, 0, len(items)+1)
	costs = append(costs, "0")
	effectiveCosts := make([]string, 0, len(items)+1)
	effectiveCosts = append(effectiveCosts, "0")
	for _, item := range items {
		totals.ModelCalls += item.ModelCalls
		totals.ModelCallsWithReportedCost += item.ModelCallsWithReportedCost
		totals.ModelCallsWithEffectiveCost += item.ModelCallsWithEffectiveCost
		totals.InputTokensTotal += item.InputTokensTotal
		totals.UncachedInputTokens += item.UncachedInputTokens
		totals.CacheReadInputTokens += item.CacheReadInputTokens
		totals.CacheWriteInputTokens += item.CacheWriteInputTokens
		totals.OutputTokensTotal += item.OutputTokensTotal
		totals.ReasoningOutputTokens += item.ReasoningOutputTokens
		costs = append(costs, string(item.ProviderReportedCostUSD))
		effectiveCosts = append(effectiveCosts, string(item.EffectiveCostUSD))
	}
	cost, ok := modelenvelope.SumCostTotalsUSD(costs...)
	if !ok {
		return ModelUsageTotals{}, errors.New("sum model usage: invalid cost totals")
	}
	effective, ok := modelenvelope.SumCostTotalsUSD(effectiveCosts...)
	if !ok {
		return ModelUsageTotals{}, errors.New("sum model usage: invalid effective cost totals")
	}
	totals.ProviderReportedCostUSD = cost
	totals.EffectiveCostUSD = effective
	return totals, nil
}

func usageCosts(reported, effective string) (
	modelenvelope.ProviderReportedCostUSD,
	modelenvelope.ProviderReportedCostUSD,
	bool,
) {
	reportedCost, ok := modelenvelope.ParseCostTotalUSD(reported)
	if !ok {
		return "", "", false
	}
	effectiveCost, ok := modelenvelope.ParseCostTotalUSD(effective)
	return reportedCost, effectiveCost, ok
}

type AgentProfileStatsInput struct {
	ProjectIDs      []uuid.UUID
	AgentProfileIDs []uuid.UUID
	// Window.Since starts the usage window; nil tallies from the earliest call.
	// Window.Until is ignored.
	Window UsageWindow
}

type AgentProfileStats struct {
	// AgentCount is the profile's unarchived top-level agents.
	AgentCount int64
	// Usage is by those agents and their subagents since the window start.
	Usage ModelUsageTotals
}

// AgentProfileStats returns each profile's agent count and usage for a page of
// profiles in two queries. Every requested profile gets an entry.
func (s *Store) AgentProfileStats(
	ctx context.Context,
	input AgentProfileStatsInput,
) (map[uuid.UUID]AgentProfileStats, error) {
	noUsage, err := sumModelUsageTotals(nil)
	if err != nil {
		return nil, err
	}
	stats := make(map[uuid.UUID]AgentProfileStats, len(input.AgentProfileIDs))
	for _, id := range input.AgentProfileIDs {
		stats[id] = AgentProfileStats{Usage: noUsage}
	}
	if len(input.AgentProfileIDs) == 0 || len(input.ProjectIDs) == 0 {
		return stats, nil
	}
	counts, err := s.q.CountActiveAgentsByProfile(ctx, dbsqlc.CountActiveAgentsByProfileParams{
		ProjectIds: input.ProjectIDs, AgentProfileIds: input.AgentProfileIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("count agents by profile: %w", err)
	}
	for _, row := range counts {
		entry := stats[row.AgentProfileID]
		entry.AgentCount = row.AgentCount
		stats[row.AgentProfileID] = entry
	}
	usage, err := s.q.SumModelCallUsageByAgentProfile(ctx, dbsqlc.SumModelCallUsageByAgentProfileParams{
		ProjectIds: input.ProjectIDs, AgentProfileIds: input.AgentProfileIDs, Since: input.Window.Since,
	})
	if err != nil {
		return nil, fmt.Errorf("sum model usage by profile: %w", err)
	}
	for _, row := range usage {
		cost, effective, ok := usageCosts(row.ProviderReportedCostUsd, row.EffectiveCostUsd)
		if !ok {
			return nil, fmt.Errorf("sum model usage by profile: invalid cost totals %q, %q",
				row.ProviderReportedCostUsd, row.EffectiveCostUsd)
		}
		entry := stats[row.AgentProfileID]
		entry.Usage = ModelUsageTotals{
			ModelCalls:                  row.ModelCalls,
			ModelCallsWithReportedCost:  row.ModelCallsWithReportedCost,
			ModelCallsWithEffectiveCost: row.ModelCallsWithEffectiveCost,
			InputTokensTotal:            row.InputTokensTotal,
			UncachedInputTokens:         row.UncachedInputTokens,
			CacheReadInputTokens:        row.CacheReadInputTokens,
			CacheWriteInputTokens:       row.CacheWriteInputTokens,
			OutputTokensTotal:           row.OutputTokensTotal,
			ReasoningOutputTokens:       row.ReasoningOutputTokens,
			ProviderReportedCostUSD:     cost,
			EffectiveCostUSD:            effective,
		}
		stats[row.AgentProfileID] = entry
	}
	return stats, nil
}

type AgentUsageTotalsInput struct {
	ProjectIDs []uuid.UUID
	AgentIDs   []uuid.UUID
}

// AgentUsageTotals returns each agent's all-time usage by itself and its
// subagents for a page of agents in one query. Every requested agent gets an
// entry.
func (s *Store) AgentUsageTotals(
	ctx context.Context,
	input AgentUsageTotalsInput,
) (map[uuid.UUID]ModelUsageTotals, error) {
	noUsage, err := sumModelUsageTotals(nil)
	if err != nil {
		return nil, err
	}
	totals := make(map[uuid.UUID]ModelUsageTotals, len(input.AgentIDs))
	for _, id := range input.AgentIDs {
		totals[id] = noUsage
	}
	if len(input.AgentIDs) == 0 || len(input.ProjectIDs) == 0 {
		return totals, nil
	}
	rows, err := s.q.SumModelCallUsageByAgentTree(ctx, dbsqlc.SumModelCallUsageByAgentTreeParams{
		ProjectIds: input.ProjectIDs, AgentIds: input.AgentIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("sum model usage by agent: %w", err)
	}
	for _, row := range rows {
		cost, effective, ok := usageCosts(row.ProviderReportedCostUsd, row.EffectiveCostUsd)
		if !ok {
			return nil, fmt.Errorf("sum model usage by agent: invalid cost totals %q, %q",
				row.ProviderReportedCostUsd, row.EffectiveCostUsd)
		}
		totals[row.AgentID] = ModelUsageTotals{
			ModelCalls:                  row.ModelCalls,
			ModelCallsWithReportedCost:  row.ModelCallsWithReportedCost,
			ModelCallsWithEffectiveCost: row.ModelCallsWithEffectiveCost,
			InputTokensTotal:            row.InputTokensTotal,
			UncachedInputTokens:         row.UncachedInputTokens,
			CacheReadInputTokens:        row.CacheReadInputTokens,
			CacheWriteInputTokens:       row.CacheWriteInputTokens,
			OutputTokensTotal:           row.OutputTokensTotal,
			ReasoningOutputTokens:       row.ReasoningOutputTokens,
			ProviderReportedCostUSD:     cost,
			EffectiveCostUSD:            effective,
		}
	}
	return totals, nil
}

func (s *Store) GetOrgCreditBalance(ctx context.Context, orgID uuid.UUID) (int64, bool, error) {
	if orgID == uuid.Nil {
		return 0, false, errors.New("org is required")
	}
	balance, err := s.q.GetOrgCreditBalance(ctx, dbsqlc.GetOrgCreditBalanceParams{OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("get org credit balance: %w", err)
	}
	return balance, true, nil
}
