package httpapi

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

func (s strictOpenAPIServer) GetOrgUsage(
	ctx context.Context, request openapi.GetOrgUsageRequestObject,
) (openapi.GetOrgUsageResponseObject, error) {
	p := request.Params
	filter, err := s.orgUsageFilter(ctx, p.Since, p.Until, p.IncludeProjectIds, p.ExcludeProjectIds)
	if err != nil {
		return nil, err
	}
	report, err := s.modelUsageReport(ctx, filter)
	if err != nil {
		return nil, err
	}
	return openapi.GetOrgUsage200JSONResponse(report), nil
}

func (s strictOpenAPIServer) GetOrgMachineUsage(
	ctx context.Context, request openapi.GetOrgMachineUsageRequestObject,
) (openapi.GetOrgMachineUsageResponseObject, error) {
	p := request.Params
	filter, err := s.orgUsageFilter(ctx, p.Since, p.Until, p.IncludeProjectIds, p.ExcludeProjectIds)
	if err != nil {
		return nil, err
	}
	report, err := s.machineUsageReport(ctx, filter, p.GroupBy != nil)
	if err != nil {
		return nil, err
	}
	return openapi.GetOrgMachineUsage200JSONResponse(report), nil
}

func (s strictOpenAPIServer) GetProjectUsage(
	ctx context.Context, request openapi.GetProjectUsageRequestObject,
) (openapi.GetProjectUsageResponseObject, error) {
	p := request.Params
	filter, err := s.projectUsageFilter(ctx, p.Since, p.Until)
	if err != nil {
		return nil, err
	}
	report, err := s.modelUsageReport(ctx, filter)
	if err != nil {
		return nil, err
	}
	return openapi.GetProjectUsage200JSONResponse(report), nil
}

func (s strictOpenAPIServer) GetProjectMachineUsage(
	ctx context.Context, request openapi.GetProjectMachineUsageRequestObject,
) (openapi.GetProjectMachineUsageResponseObject, error) {
	p := request.Params
	filter, err := s.projectUsageFilter(ctx, p.Since, p.Until)
	if err != nil {
		return nil, err
	}
	report, err := s.machineUsageReport(ctx, filter, p.GroupBy != nil)
	if err != nil {
		return nil, err
	}
	return openapi.GetProjectMachineUsage200JSONResponse(report), nil
}

func (s strictOpenAPIServer) GetAgentProfileUsage(
	ctx context.Context, request openapi.GetAgentProfileUsageRequestObject,
) (openapi.GetAgentProfileUsageResponseObject, error) {
	p := request.Params
	filter, err := s.agentProfileUsageFilter(ctx, p.Since, p.Until, request.AgentProfileID,
		valueOrZero(p.IncludeSubagents))
	if err != nil {
		return nil, err
	}
	report, err := s.modelUsageReport(ctx, filter)
	if err != nil {
		return nil, err
	}
	return openapi.GetAgentProfileUsage200JSONResponse(report), nil
}

func (s strictOpenAPIServer) GetAgentProfileMachineUsage(
	ctx context.Context, request openapi.GetAgentProfileMachineUsageRequestObject,
) (openapi.GetAgentProfileMachineUsageResponseObject, error) {
	p := request.Params
	filter, err := s.agentProfileUsageFilter(ctx, p.Since, p.Until, request.AgentProfileID,
		valueOrZero(p.IncludeSubagents))
	if err != nil {
		return nil, err
	}
	report, err := s.machineUsageReport(ctx, filter, p.GroupBy != nil)
	if err != nil {
		return nil, err
	}
	return openapi.GetAgentProfileMachineUsage200JSONResponse(report), nil
}

func (s strictOpenAPIServer) GetAgentUsage(
	ctx context.Context, request openapi.GetAgentUsageRequestObject,
) (openapi.GetAgentUsageResponseObject, error) {
	p := request.Params
	filter, err := s.agentUsageFilter(ctx, p.Since, p.Until, valueOrZero(p.IncludeSubagents))
	if err != nil {
		return nil, err
	}
	report, err := s.modelUsageReport(ctx, filter)
	if err != nil {
		return nil, err
	}
	return openapi.GetAgentUsage200JSONResponse(report), nil
}

func (s strictOpenAPIServer) GetAgentMachineUsage(
	ctx context.Context, request openapi.GetAgentMachineUsageRequestObject,
) (openapi.GetAgentMachineUsageResponseObject, error) {
	p := request.Params
	filter, err := s.agentUsageFilter(ctx, p.Since, p.Until, valueOrZero(p.IncludeSubagents))
	if err != nil {
		return nil, err
	}
	report, err := s.machineUsageReport(ctx, filter, p.GroupBy != nil)
	if err != nil {
		return nil, err
	}
	return openapi.GetAgentMachineUsage200JSONResponse(report), nil
}

func (s strictOpenAPIServer) orgUsageFilter(
	ctx context.Context, since *openapi.UsageSince, until *openapi.UsageUntil, include, exclude *[]string,
) (executionstore.UsageReportFilter, error) {
	org, err := orgScopeFromContext(ctx)
	if err != nil {
		return executionstore.UsageReportFilter{}, err
	}
	window, err := usageWindowFromParams(since, until)
	if err != nil {
		return executionstore.UsageReportFilter{}, err
	}
	if include != nil && exclude != nil {
		return executionstore.UsageReportFilter{}, apierror.FromCode(
			openapi.ErrorCodeInvalidRequest, "include_project_ids and exclude_project_ids cannot be combined",
		)
	}
	includeProjectIDs, err := usagePublicIDsFromParams(
		publicid.KindProject, "include_project_ids", include,
	)
	if err != nil {
		return executionstore.UsageReportFilter{}, err
	}
	excludeProjectIDs, err := usagePublicIDsFromParams(
		publicid.KindProject, "exclude_project_ids", exclude,
	)
	if err != nil {
		return executionstore.UsageReportFilter{}, err
	}
	projects, err := s.usageProjects(ctx, org, includeProjectIDs)
	if err != nil {
		return executionstore.UsageReportFilter{}, err
	}
	input := executionstore.UsageReportFilter{OrgID: org.ID, Window: window, AllProjects: projects.all}
	if projects.all {
		input.ExcludeProjectIDs = excludeProjectIDs
	} else {
		input.ProjectIDs = slices.DeleteFunc(projects.projectIDs, func(id uuid.UUID) bool {
			return slices.Contains(excludeProjectIDs, id)
		})
	}
	return input, nil
}

func (s strictOpenAPIServer) projectUsageFilter(
	ctx context.Context, since *openapi.UsageSince, until *openapi.UsageUntil,
) (executionstore.UsageReportFilter, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return executionstore.UsageReportFilter{}, err
	}
	window, err := usageWindowFromParams(since, until)
	if err != nil {
		return executionstore.UsageReportFilter{}, err
	}
	return executionstore.UsageReportFilter{
		OrgID: scope.org.ID, ProjectIDs: []uuid.UUID{scope.project.ID}, Window: window,
	}, nil
}

func (s strictOpenAPIServer) agentProfileUsageFilter(
	ctx context.Context, since *openapi.UsageSince, until *openapi.UsageUntil, profile string, includeSubagents bool,
) (executionstore.UsageReportFilter, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return executionstore.UsageReportFilter{}, err
	}
	profileID, ok := parseOpenAPIPublicID(publicid.KindAgentProfile, profile)
	if !ok {
		return executionstore.UsageReportFilter{}, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	if err := s.server.store.Execution().CheckAgentProfile(ctx, scope.project.ID, profileID); err != nil {
		return executionstore.UsageReportFilter{}, apierror.ProjectScoped(err)
	}
	window, err := usageWindowFromParams(since, until)
	if err != nil {
		return executionstore.UsageReportFilter{}, err
	}
	return executionstore.UsageReportFilter{
		OrgID: scope.org.ID, ProjectIDs: []uuid.UUID{scope.project.ID}, Window: window,
		AgentProfileID: &profileID, IncludeProfileSubagents: includeSubagents,
	}, nil
}

func (s strictOpenAPIServer) agentUsageFilter(
	ctx context.Context, since *openapi.UsageSince, until *openapi.UsageUntil, includeSubagents bool,
) (executionstore.UsageReportFilter, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return executionstore.UsageReportFilter{}, err
	}
	window, err := usageWindowFromParams(since, until)
	if err != nil {
		return executionstore.UsageReportFilter{}, err
	}
	agentIDs := []uuid.UUID{scope.agent.ID}
	if includeSubagents {
		descendants, err := s.server.store.Execution().ListAgentDescendantIDs(ctx, scope.project.ID, scope.agent.ID)
		if err != nil {
			return executionstore.UsageReportFilter{}, apierror.ProjectScoped(err)
		}
		agentIDs = append(agentIDs, descendants...)
	}
	return executionstore.UsageReportFilter{
		OrgID: scope.org.ID, ProjectIDs: []uuid.UUID{scope.project.ID}, Window: window,
		AgentIDs: agentIDs,
	}, nil
}

func usageWindowFromParams(since *openapi.UsageSince, until *openapi.UsageUntil) (executionstore.UsageWindow, error) {
	window := executionstore.UsageWindow{Since: since, Until: until}
	if err := window.Validate(); err != nil {
		return executionstore.UsageWindow{}, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	return window, nil
}

func (s strictOpenAPIServer) modelUsageReport(
	ctx context.Context, filter executionstore.UsageReportFilter,
) (openapi.UsageReport, error) {
	records, err := s.server.store.Execution().SumModelUsage(ctx, filter)
	if err != nil {
		return openapi.UsageReport{}, apierror.FromError(err)
	}
	byModel := make([]openapi.ModelUsageTotals, 0, len(records))
	for _, record := range records {
		configuredModelID, err := publicID(publicid.KindConfiguredModel, record.ConfiguredModelID)
		if err != nil {
			return openapi.UsageReport{}, err
		}
		providerConfigID, err := publicID(publicid.KindModelProviderConfig, record.ModelProviderConfigID)
		if err != nil {
			return openapi.UsageReport{}, err
		}
		byModel = append(byModel, openapi.ModelUsageTotals{
			Model: openapi.UsageModel{
				ConfiguredModelId:       configuredModelID,
				Name:                    record.ConfiguredModelName,
				ProviderModelSlug:       record.ProviderModelSlug,
				ModelProviderConfigId:   providerConfigID,
				ModelProviderConfigName: record.ModelProviderConfigName,
			},
			ModelCalls: record.Totals.ModelCalls,
			Tokens:     usageTokenTotalsResponse(record.Totals),
			Cost:       usageCostTotalsResponse(record.Totals),
		})
	}
	totals, err := executionstore.SumModelUsageTotals(records)
	if err != nil {
		return openapi.UsageReport{}, err
	}
	return openapi.UsageReport{Totals: usageTotalsResponse(totals), ByModel: byModel}, nil
}

func (s strictOpenAPIServer) machineUsageReport(
	ctx context.Context, filter executionstore.UsageReportFilter, byPool bool,
) (openapi.MachineUsageReport, error) {
	usage, err := s.server.store.Execution().SumMachineUsage(ctx, filter, byPool)
	if err != nil {
		return openapi.MachineUsageReport{}, apierror.FromError(err)
	}
	report := openapi.MachineUsageReport{Totals: machineUsageTotalsResponse(usage.Totals)}
	if !byPool {
		return report, nil
	}
	byMachinePool := make([]openapi.MachinePoolUsageTotals, 0, len(usage.Pools))
	for _, record := range usage.Pools {
		machinePoolID, err := publicID(publicid.KindMachinePool, record.MachinePoolID)
		if err != nil {
			return openapi.MachineUsageReport{}, err
		}
		byMachinePool = append(byMachinePool, openapi.MachinePoolUsageTotals{
			MachinePool: openapi.UsageMachinePool{MachinePoolId: machinePoolID, Name: record.MachinePoolName},
			Totals:      machineUsageTotalsResponse(record.Totals),
		})
	}
	report.ByMachinePool = &byMachinePool
	return report, nil
}

func machineUsageTotalsResponse(totals executionstore.MachineUsageTotals) openapi.MachineUsageTotals {
	return openapi.MachineUsageTotals{AwakeMs: totals.AwakeMs(), AsleepMs: totals.AsleepMs}
}

func usageTotalsResponse(totals executionstore.ModelUsageTotals) openapi.UsageTotals {
	return openapi.UsageTotals{
		ModelCalls: totals.ModelCalls,
		Tokens:     usageTokenTotalsResponse(totals),
		Cost:       usageCostTotalsResponse(totals),
	}
}

func usageTokenTotalsResponse(totals executionstore.ModelUsageTotals) openapi.UsageTokenTotals {
	return openapi.UsageTokenTotals{
		InputTokensTotal:      totals.InputTokensTotal,
		UncachedInputTokens:   totals.UncachedInputTokens,
		CacheReadInputTokens:  totals.CacheReadInputTokens,
		CacheWriteInputTokens: totals.CacheWriteInputTokens,
		OutputTokensTotal:     totals.OutputTokensTotal,
		ReasoningOutputTokens: totals.ReasoningOutputTokens,
	}
}

func usageCostTotalsResponse(totals executionstore.ModelUsageTotals) openapi.UsageCostTotals {
	return openapi.UsageCostTotals{
		ProviderReportedUsd:         string(totals.ProviderReportedCostUSD),
		ModelCallsWithReportedCost:  totals.ModelCallsWithReportedCost,
		EffectiveUsd:                string(totals.EffectiveCostUSD),
		ModelCallsWithEffectiveCost: totals.ModelCallsWithEffectiveCost,
	}
}
