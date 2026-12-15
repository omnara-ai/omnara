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
	ctx context.Context,
	request openapi.GetOrgUsageRequestObject,
) (openapi.GetOrgUsageResponseObject, error) {
	org, err := orgScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	window, err := usageWindowFromParams(request.Params.Since, request.Params.Until)
	if err != nil {
		return nil, err
	}
	if request.Params.IncludeProjectIds != nil && request.Params.ExcludeProjectIds != nil {
		return nil, apierror.FromCode(
			openapi.ErrorCodeInvalidRequest, "include_project_ids and exclude_project_ids cannot be combined",
		)
	}
	includeProjectIDs, err := usagePublicIDsFromParams(
		publicid.KindProject, "include_project_ids", request.Params.IncludeProjectIds,
	)
	if err != nil {
		return nil, err
	}
	excludeProjectIDs, err := usagePublicIDsFromParams(
		publicid.KindProject, "exclude_project_ids", request.Params.ExcludeProjectIds,
	)
	if err != nil {
		return nil, err
	}
	projects, err := s.usageProjects(ctx, org, includeProjectIDs)
	if err != nil {
		return nil, err
	}
	input := executionstore.SumOrgUsageInput{OrgID: org.ID, Window: window, AllProjects: projects.all}
	if projects.all {
		input.ExcludeProjectIDs = excludeProjectIDs
	} else {
		input.IncludeProjectIDs = slices.DeleteFunc(projects.projectIDs, func(id uuid.UUID) bool {
			return slices.Contains(excludeProjectIDs, id)
		})
	}
	usage, err := s.server.store.Execution().SumOrgUsage(ctx, input)
	if err != nil {
		return nil, apierror.OrgScoped(err)
	}
	report, err := usageReportResponse(usage)
	if err != nil {
		return nil, err
	}
	return openapi.GetOrgUsage200JSONResponse(report), nil
}

func (s strictOpenAPIServer) GetProjectUsage(
	ctx context.Context,
	request openapi.GetProjectUsageRequestObject,
) (openapi.GetProjectUsageResponseObject, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	window, err := usageWindowFromParams(request.Params.Since, request.Params.Until)
	if err != nil {
		return nil, err
	}
	usage, err := s.server.store.Execution().SumProjectUsage(ctx, executionstore.SumProjectUsageInput{
		OrgID: scope.org.ID, ProjectID: scope.project.ID, Window: window,
	})
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	report, err := usageReportResponse(usage)
	if err != nil {
		return nil, err
	}
	return openapi.GetProjectUsage200JSONResponse(report), nil
}

func (s strictOpenAPIServer) GetAgentProfileUsage(
	ctx context.Context,
	request openapi.GetAgentProfileUsageRequestObject,
) (openapi.GetAgentProfileUsageResponseObject, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	profileID, ok := parseOpenAPIPublicID(publicid.KindAgentProfile, request.AgentProfileID)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	if _, err := s.server.store.Execution().GetAgentProfile(ctx, scope.project.ID, profileID); err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	window, err := usageWindowFromParams(request.Params.Since, request.Params.Until)
	if err != nil {
		return nil, err
	}
	usage, err := s.server.store.Execution().SumAgentProfileUsage(
		ctx, executionstore.SumAgentProfileUsageInput{
			OrgID:            scope.org.ID,
			ProjectID:        scope.project.ID,
			AgentProfileID:   profileID,
			IncludeSubagents: request.Params.IncludeSubagents != nil && *request.Params.IncludeSubagents,
			Window:           window,
		},
	)
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	report, err := usageReportResponse(usage)
	if err != nil {
		return nil, err
	}
	return openapi.GetAgentProfileUsage200JSONResponse(report), nil
}

func (s strictOpenAPIServer) GetAgentUsage(
	ctx context.Context,
	request openapi.GetAgentUsageRequestObject,
) (openapi.GetAgentUsageResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	window, err := usageWindowFromParams(request.Params.Since, request.Params.Until)
	if err != nil {
		return nil, err
	}
	agentIDs := []uuid.UUID{scope.agent.ID}
	if request.Params.IncludeSubagents != nil && *request.Params.IncludeSubagents {
		descendants, err := s.server.store.Execution().ListAgentDescendantIDs(ctx, scope.project.ID, scope.agent.ID)
		if err != nil {
			return nil, apierror.ProjectScoped(err)
		}
		agentIDs = append(agentIDs, descendants...)
	}
	usage, err := s.server.store.Execution().SumAgentsUsage(ctx, executionstore.SumAgentsUsageInput{
		OrgID: scope.org.ID, ProjectID: scope.project.ID, AgentIDs: agentIDs, Window: window,
	})
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	report, err := usageReportResponse(usage)
	if err != nil {
		return nil, err
	}
	return openapi.GetAgentUsage200JSONResponse(report), nil
}

func usageWindowFromParams(since *openapi.UsageSince, until *openapi.UsageUntil) (executionstore.UsageWindow, error) {
	window := executionstore.UsageWindow{Since: since, Until: until}
	if err := window.Validate(); err != nil {
		return executionstore.UsageWindow{}, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	return window, nil
}

func usageReportResponse(usage executionstore.UsageReport) (openapi.UsageReport, error) {
	byModel := make([]openapi.ModelUsageTotals, 0, len(usage.Models))
	for _, record := range usage.Models {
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
	byMachinePool := make([]openapi.MachinePoolUsageTotals, 0, len(usage.MachinePools))
	for _, record := range usage.MachinePools {
		machinePoolID, err := publicID(publicid.KindMachinePool, record.MachinePoolID)
		if err != nil {
			return openapi.UsageReport{}, err
		}
		byMachinePool = append(byMachinePool, openapi.MachinePoolUsageTotals{
			MachinePool: openapi.UsageMachinePool{MachinePoolId: machinePoolID, Name: record.MachinePoolName},
			Machines:    machineUsageTotalsResponse(record.Totals),
		})
	}
	totals, err := usage.Totals()
	if err != nil {
		return openapi.UsageReport{}, err
	}
	return openapi.UsageReport{
		Totals:        usageTotalsResponse(totals),
		ByModel:       byModel,
		ByMachinePool: byMachinePool,
	}, nil
}

func usageTotalsResponse(totals executionstore.UsageTotals) openapi.UsageTotals {
	return openapi.UsageTotals{
		ModelCalls: totals.ModelCalls,
		Tokens:     usageTokenTotalsResponse(totals.ModelUsageTotals),
		Cost:       usageCostTotalsResponse(totals.ModelUsageTotals),
		Machines:   machineUsageTotalsResponse(totals.Machines),
	}
}

func machineUsageTotalsResponse(totals executionstore.MachineUsageTotals) openapi.MachineUsageTotals {
	return openapi.MachineUsageTotals{AwakeMs: totals.AwakeMs(), AsleepMs: totals.AsleepMs}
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
