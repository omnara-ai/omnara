import type {
  MachineUsageReportGroupBy,
  MachineUsageTimeseriesGroupBy,
  MachineUsageTimeseriesMetric,
  UsageTimeseriesGroupBy,
  UsageTimeseriesInterval,
  UsageTimeseriesMetric,
} from '@omnara/sdk'
import {
  getAgentMachineUsageOptions,
  getAgentProfileMachineUsageOptions,
  getAgentProfileUsageOptions,
  getAgentUsageOptions,
  getOrgMachineUsageOptions,
  getOrgMachineUsageTimeseriesOptions,
  getOrgUsageOptions,
  getOrgUsageTimeseriesOptions,
  getProjectMachineUsageOptions,
  getProjectUsageOptions,
} from '@omnara/sdk/tanstack'
import { hashKey, type Query, useQuery } from '@tanstack/react-query'

import { useOmnaraClient } from '../omnara-client'
import { generatedQueryKey } from './query-keys'

export interface UsageWindow {
  since?: string
  until?: string
}

export interface OrgUsageFilters extends UsageWindow {
  includeProjectIDs?: string[]
  excludeProjectIDs?: string[]
}

export interface AgentProfileUsageFilters extends UsageWindow {
  includeSubagents?: boolean
}

interface MachineReportOptions {
  groupBy?: MachineUsageReportGroupBy
}

interface ChartFilters extends UsageWindow {
  timezone?: string
  interval?: UsageTimeseriesInterval
  groupLimit?: number
  projectIDs?: string[]
  agentProfileIDs?: string[]
  includeSubagents?: boolean
}

export interface UsageTimeseriesFilters extends ChartFilters {
  metric?: UsageTimeseriesMetric
  groupBy?: UsageTimeseriesGroupBy
}

export interface MachineUsageTimeseriesFilters extends ChartFilters {
  metric?: MachineUsageTimeseriesMetric
  groupBy?: MachineUsageTimeseriesGroupBy
}

function nonEmpty(ids: string[] | undefined) {
  return ids && ids.length > 0 ? ids : undefined
}

function orgQuery(filters: OrgUsageFilters) {
  return {
    since: filters.since,
    until: filters.until,
    include_project_ids: nonEmpty(filters.includeProjectIDs),
    exclude_project_ids: nonEmpty(filters.excludeProjectIDs),
  }
}

export function useOrgUsage(orgID: string, filters: OrgUsageFilters = {}) {
  const client = useOmnaraClient()
  return useQuery(getOrgUsageOptions({ path: { orgID }, query: orgQuery(filters), client }))
}

export function useOrgMachineUsage(
  orgID: string,
  filters: OrgUsageFilters & MachineReportOptions = {},
) {
  const client = useOmnaraClient()
  return useQuery(
    getOrgMachineUsageOptions({
      path: { orgID },
      query: { ...orgQuery(filters), group_by: filters.groupBy },
      client,
    }),
  )
}

export function useProjectUsage(orgID: string, projectID: string, window: UsageWindow = {}) {
  const client = useOmnaraClient()
  return useQuery(
    getProjectUsageOptions({
      path: { orgID, projectID },
      query: { since: window.since, until: window.until },
      client,
    }),
  )
}

export function useProjectMachineUsage(
  orgID: string,
  projectID: string,
  filters: UsageWindow & MachineReportOptions = {},
) {
  const client = useOmnaraClient()
  return useQuery(
    getProjectMachineUsageOptions({
      path: { orgID, projectID },
      query: { since: filters.since, until: filters.until, group_by: filters.groupBy },
      client,
    }),
  )
}

function profileQuery(filters: AgentProfileUsageFilters) {
  return {
    since: filters.since,
    until: filters.until,
    include_subagents: filters.includeSubagents ?? false,
  }
}

export function useAgentProfileUsage(
  orgID: string,
  projectID: string,
  agentProfileID: string,
  filters: AgentProfileUsageFilters = {},
) {
  const client = useOmnaraClient()
  return useQuery(
    getAgentProfileUsageOptions({
      path: { orgID, projectID, agentProfileID },
      query: profileQuery(filters),
      client,
    }),
  )
}

export function useAgentProfileMachineUsage(
  orgID: string,
  projectID: string,
  agentProfileID: string,
  filters: AgentProfileUsageFilters & MachineReportOptions = {},
) {
  const client = useOmnaraClient()
  return useQuery(
    getAgentProfileMachineUsageOptions({
      path: { orgID, projectID, agentProfileID },
      query: { ...profileQuery(filters), group_by: filters.groupBy },
      client,
    }),
  )
}

export function useAgentUsage(
  orgID: string,
  projectID: string,
  agentID: string,
  includeSubagents: boolean,
  window: UsageWindow = {},
) {
  const client = useOmnaraClient()
  return useQuery(
    getAgentUsageOptions({
      path: { orgID, projectID, agentID },
      query: { include_subagents: includeSubagents, since: window.since, until: window.until },
      client,
    }),
  )
}

export function useAgentMachineUsage(
  orgID: string,
  projectID: string,
  agentID: string,
  includeSubagents: boolean,
  filters: UsageWindow & MachineReportOptions & { enabled?: boolean } = {},
) {
  const client = useOmnaraClient()
  return useQuery({
    ...getAgentMachineUsageOptions({
      path: { orgID, projectID, agentID },
      query: {
        include_subagents: includeSubagents,
        since: filters.since,
        until: filters.until,
        group_by: filters.groupBy,
      },
      client,
    }),
    enabled: filters.enabled,
  })
}

function chartQuery(filters: ChartFilters) {
  return {
    since: filters.since,
    until: filters.until,
    timezone: filters.timezone,
    interval: filters.interval,
    group_limit: filters.groupLimit,
    project_ids: nonEmpty(filters.projectIDs),
    agent_profile_ids: nonEmpty(filters.agentProfileIDs),
    include_subagents: filters.includeSubagents,
  }
}

function chartScope(key: { query?: object }) {
  const query = {
    ...key.query,
    metric: undefined,
    group_by: undefined,
    since: undefined,
    until: undefined,
    interval: undefined,
    include_subagents: undefined,
  }
  return hashKey([{ ...key, query }])
}

export function useUsageTimeseries(orgID: string, filters: UsageTimeseriesFilters = {}) {
  const client = useOmnaraClient()
  const options = getOrgUsageTimeseriesOptions({
    path: { orgID },
    query: { ...chartQuery(filters), metric: filters.metric, group_by: filters.groupBy },
    client,
  })
  return useQuery({
    ...options,
    placeholderData: (data, previous) =>
      previous && chartScope(previous.queryKey[0]) === chartScope(options.queryKey[0])
        ? data
        : undefined,
  })
}

export function useMachineUsageTimeseries(
  orgID: string,
  filters: MachineUsageTimeseriesFilters = {},
) {
  const client = useOmnaraClient()
  const options = getOrgMachineUsageTimeseriesOptions({
    path: { orgID },
    query: { ...chartQuery(filters), metric: filters.metric, group_by: filters.groupBy },
    client,
  })
  return useQuery({
    ...options,
    placeholderData: (data, previous) =>
      previous && chartScope(previous.queryKey[0]) === chartScope(options.queryKey[0])
        ? data
        : undefined,
  })
}

export function agentUsageQueryPredicate(orgID: string, projectID: string) {
  return (query: Query): boolean => {
    const key = generatedQueryKey(query)
    return (
      (key?._id === 'getAgentUsage' || key?._id === 'getAgentMachineUsage') &&
      key.path?.orgID === orgID &&
      key.path.projectID === projectID
    )
  }
}
