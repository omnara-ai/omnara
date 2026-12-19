package executionstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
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

func (w UsageWindow) Validate() error {
	for _, at := range []*time.Time{w.Since, w.Until} {
		if at != nil && !at.Equal(at.Truncate(time.Hour)) {
			return errors.New("since and until must fall on a UTC hour")
		}
	}
	if w.Since != nil && w.Until != nil && !w.Until.After(*w.Since) {
		return errors.New("until must be after since")
	}
	return nil
}

type SumOrgUsageInput struct {
	OrgID             uuid.UUID
	Window            UsageWindow
	AllProjects       bool
	IncludeProjectIDs []uuid.UUID
	ExcludeProjectIDs []uuid.UUID
}

type SumProjectUsageInput struct {
	OrgID     uuid.UUID
	ProjectID uuid.UUID
	Window    UsageWindow
}

type SumAgentProfileUsageInput struct {
	OrgID            uuid.UUID
	ProjectID        uuid.UUID
	AgentProfileID   uuid.UUID
	IncludeSubagents bool
	Window           UsageWindow
}

type SumAgentsUsageInput struct {
	OrgID     uuid.UUID
	ProjectID uuid.UUID
	AgentIDs  []uuid.UUID
	Window    UsageWindow
}

func (s *Store) SumOrgUsage(ctx context.Context, input SumOrgUsageInput) (UsageReport, error) {
	if input.OrgID == uuid.Nil {
		return UsageReport{}, errors.New("org is required")
	}
	if err := input.Window.Validate(); err != nil {
		return UsageReport{}, err
	}
	params := dbsqlc.SumModelCallUsageByModelParams{
		OrgID: input.OrgID, Since: input.Window.Since, Until: input.Window.Until,
	}
	if input.AllProjects {
		if len(input.IncludeProjectIDs) > 0 {
			return UsageReport{}, errors.New("cannot combine all projects with included project ids")
		}
		params.ExcludeProjectIds = input.ExcludeProjectIDs
	} else {
		if len(input.ExcludeProjectIDs) > 0 {
			return UsageReport{}, errors.New("excluding projects requires all projects")
		}
		if len(input.IncludeProjectIDs) == 0 {
			return UsageReport{Models: []ModelUsageRecord{}, MachinePools: []MachineUsageRecord{}}, nil
		}
		params.IncludeProjectIds = input.IncludeProjectIDs
	}
	return s.sumUsage(ctx, params)
}

func (s *Store) SumProjectUsage(ctx context.Context, input SumProjectUsageInput) (UsageReport, error) {
	if input.OrgID == uuid.Nil || input.ProjectID == uuid.Nil {
		return UsageReport{}, errors.New("org and project are required")
	}
	if err := input.Window.Validate(); err != nil {
		return UsageReport{}, err
	}
	return s.sumUsage(ctx, dbsqlc.SumModelCallUsageByModelParams{
		OrgID:     input.OrgID,
		ProjectID: &input.ProjectID,
		Since:     input.Window.Since,
		Until:     input.Window.Until,
	})
}

func (s *Store) SumAgentProfileUsage(ctx context.Context, input SumAgentProfileUsageInput) (UsageReport, error) {
	if input.OrgID == uuid.Nil || input.ProjectID == uuid.Nil || input.AgentProfileID == uuid.Nil {
		return UsageReport{}, errors.New("org, project, and agent profile are required")
	}
	if err := input.Window.Validate(); err != nil {
		return UsageReport{}, err
	}
	return s.sumUsage(ctx, dbsqlc.SumModelCallUsageByModelParams{
		OrgID:                   input.OrgID,
		ProjectID:               &input.ProjectID,
		AgentProfileID:          &input.AgentProfileID,
		IncludeProfileSubagents: input.IncludeSubagents,
		Since:                   input.Window.Since,
		Until:                   input.Window.Until,
	})
}

func (s *Store) SumAgentsUsage(ctx context.Context, input SumAgentsUsageInput) (UsageReport, error) {
	if input.OrgID == uuid.Nil || input.ProjectID == uuid.Nil {
		return UsageReport{}, errors.New("org and project are required")
	}
	if len(input.AgentIDs) == 0 {
		return UsageReport{}, errors.New("at least one agent is required")
	}
	if err := input.Window.Validate(); err != nil {
		return UsageReport{}, err
	}
	return s.sumUsage(ctx, dbsqlc.SumModelCallUsageByModelParams{
		OrgID:     input.OrgID,
		ProjectID: &input.ProjectID,
		AgentIds:  input.AgentIDs,
		Since:     input.Window.Since,
		Until:     input.Window.Until,
	})
}

func (s *Store) sumUsage(ctx context.Context, params dbsqlc.SumModelCallUsageByModelParams) (UsageReport, error) {
	rows, err := s.q.SumModelCallUsageByModel(ctx, params)
	if err != nil {
		return UsageReport{}, fmt.Errorf("sum model usage: %w", err)
	}
	report := UsageReport{Models: make([]ModelUsageRecord, 0, len(rows))}
	for _, row := range rows {
		cost, effective, ok := usageCosts(row.ProviderReportedCostUsd, row.EffectiveCostUsd)
		if !ok {
			return UsageReport{}, fmt.Errorf("sum model usage: invalid cost totals %q, %q",
				row.ProviderReportedCostUsd, row.EffectiveCostUsd)
		}
		report.Models = append(report.Models, ModelUsageRecord{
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
	poolParams := dbsqlc.SumMachineUsageByPoolParams{
		OrgID: params.OrgID, Since: params.Since, Until: params.Until,
		ProjectIds: params.IncludeProjectIds, ExcludeProjectIds: params.ExcludeProjectIds,
		AgentIds: params.AgentIds, IncludeProfileSubagents: params.IncludeProfileSubagents,
	}
	if params.ProjectID != nil {
		poolParams.ProjectIds = []uuid.UUID{*params.ProjectID}
	}
	if params.AgentProfileID != nil {
		poolParams.AgentProfileIds = []uuid.UUID{*params.AgentProfileID}
	}
	pools, err := s.machineReports.SumMachineUsageByPool(ctx, poolParams)
	if err != nil {
		return UsageReport{}, fmt.Errorf("sum machine usage: %w", err)
	}
	report.MachinePools = make([]MachineUsageRecord, 0, len(pools))
	for _, row := range pools {
		report.MachinePools = append(report.MachinePools, MachineUsageRecord{
			MachinePoolID:   row.MachinePoolID,
			MachinePoolName: row.MachinePoolName,
			Totals:          MachineUsageTotals{ActiveMs: row.ActiveMs, AsleepMs: row.AsleepMs},
		})
	}
	return report, nil
}

func sumModelUsageTotals[T any](items []T, totalsOf func(T) ModelUsageTotals) (ModelUsageTotals, error) {
	var totals ModelUsageTotals
	costs := make([]string, 0, len(items)+1)
	costs = append(costs, "0")
	effectiveCosts := make([]string, 0, len(items)+1)
	effectiveCosts = append(effectiveCosts, "0")
	for _, each := range items {
		item := totalsOf(each)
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
	OrgID           uuid.UUID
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
	Usage UsageTotals
}

// AgentProfileStats returns each profile's agent count and usage for a page of
// profiles in three queries. Every requested profile gets an entry.
func (s *Store) AgentProfileStats(
	ctx context.Context,
	input AgentProfileStatsInput,
) (map[uuid.UUID]AgentProfileStats, error) {
	noUsage, err := noUsageTotals()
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
	if input.OrgID == uuid.Nil {
		return nil, errors.New("org is required")
	}
	if err := (UsageWindow{Since: input.Window.Since}).Validate(); err != nil {
		return nil, err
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
		OrgID: input.OrgID, ProjectIds: input.ProjectIDs, AgentProfileIds: input.AgentProfileIDs,
		Since: input.Window.Since,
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
		entry.Usage.ModelUsageTotals = ModelUsageTotals{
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
	machines, err := s.q.SumMachineUsageByAgentProfile(ctx, dbsqlc.SumMachineUsageByAgentProfileParams{
		OrgID: input.OrgID, ProjectIds: input.ProjectIDs, AgentProfileIds: input.AgentProfileIDs,
		Since: input.Window.Since,
	})
	if err != nil {
		return nil, fmt.Errorf("sum machine usage by profile: %w", err)
	}
	for _, row := range machines {
		entry := stats[row.AgentProfileID]
		entry.Usage.Machines = MachineUsageTotals{ActiveMs: row.ActiveMs, AsleepMs: row.AsleepMs}
		stats[row.AgentProfileID] = entry
	}
	return stats, nil
}

type AgentUsageTotalsInput struct {
	OrgID      uuid.UUID
	ProjectIDs []uuid.UUID
	AgentIDs   []uuid.UUID
}

// AgentUsageTotals returns each agent's all-time usage by itself and its
// subagents for a page of agents in two queries. Every requested agent gets an
// entry.
func (s *Store) AgentUsageTotals(
	ctx context.Context,
	input AgentUsageTotalsInput,
) (map[uuid.UUID]UsageTotals, error) {
	noUsage, err := noUsageTotals()
	if err != nil {
		return nil, err
	}
	totals := make(map[uuid.UUID]UsageTotals, len(input.AgentIDs))
	for _, id := range input.AgentIDs {
		totals[id] = noUsage
	}
	if len(input.AgentIDs) == 0 || len(input.ProjectIDs) == 0 {
		return totals, nil
	}
	if input.OrgID == uuid.Nil {
		return nil, errors.New("org is required")
	}
	rows, err := s.q.SumModelCallUsageByAgentTree(ctx, dbsqlc.SumModelCallUsageByAgentTreeParams{
		OrgID: input.OrgID, ProjectIds: input.ProjectIDs, AgentIds: input.AgentIDs,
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
		entry := totals[row.AgentID]
		entry.ModelUsageTotals = ModelUsageTotals{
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
		totals[row.AgentID] = entry
	}
	machines, err := s.q.SumMachineUsageByAgentTree(ctx, dbsqlc.SumMachineUsageByAgentTreeParams{
		OrgID: input.OrgID, ProjectIds: input.ProjectIDs, AgentIds: input.AgentIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("sum machine usage by agent: %w", err)
	}
	for _, row := range machines {
		entry := totals[row.AgentID]
		entry.Machines = MachineUsageTotals{ActiveMs: row.ActiveMs, AsleepMs: row.AsleepMs}
		totals[row.AgentID] = entry
	}
	return totals, nil
}
