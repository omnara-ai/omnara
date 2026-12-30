import { useAgentMachineUsage, useAgentUsage } from '@omnara/react'
import type { MachineUsageTotals, UsageReport } from '@omnara/sdk'
import { useState } from 'react'

import { DetailList } from '@/components/data-table/DetailList'
import { ChevronDown, UserGroupIcon, UserIcon } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import {
  SidebarGroup,
  SidebarGroupContent,
  SidebarGroupLabel,
  SidebarMenu,
  SidebarMenuItem,
} from '@/components/ui/sidebar'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { CostInfo } from '@/components/usage/CostInfo'
import { machineUsageStats } from '@/components/usage/usage-chart-data'
import { UsageCost } from '@/components/usage/UsageCost'
import { UsageError } from '@/components/usage/UsageStats'
import { useUsageSnapshot } from '@/components/usage/use-usage-snapshot'
import { formatCompactCount, formatCount, formatDurationMs } from '@/lib/format'
import { cn } from '@/lib/utils'

export function AgentUsageGroup({
  orgId,
  projectId,
  agentId,
}: {
  orgId: string
  projectId: string
  agentId: string
}) {
  // Includes subagents by default, matching the cost on the agent's card.
  const [includeSubagents, setIncludeSubagents] = useState(true)
  const query = useAgentUsage(orgId, projectId, agentId, includeSubagents)
  const [expanded, setExpanded] = useState(false)
  const machines = useAgentMachineUsage(orgId, projectId, agentId, includeSubagents, {
    enabled: expanded || (!query.isPending && !query.data?.totals.model_calls),
  })
  const { report, machines: usage, hasUsage, stale, empty } = useUsageSnapshot(query, machines)
  const time = usage?.totals
  const machineLoading = machines.isEnabled && machines.isPending
  return (
    <SidebarGroup>
      <div className="flex items-center justify-between gap-2">
        <div className="flex items-center gap-1">
          <SidebarGroupLabel className="px-0 text-sm">Usage</SidebarGroupLabel>
          <CostInfo />
        </div>
        <SubagentsToggle
          checked={includeSubagents}
          onToggle={() => {
            setIncludeSubagents((value) => !value)
          }}
        />
      </div>
      <SidebarGroupContent aria-busy={stale} className="aria-busy:opacity-50">
        <UsageError source="model" error={query.error} />
        {machines.isEnabled && <UsageError source="machine" error={machines.error} />}
        {hasUsage ? (
          <AgentUsageDetails
            report={report}
            machineLoading={machineLoading && !time}
            time={time}
            expanded={expanded}
            onExpandedChange={setExpanded}
          />
        ) : query.isPending || machineLoading ? (
          <p className="text-muted-foreground truncate py-1.5 text-sm">Loading…</p>
        ) : (
          empty && (
            <p className="text-muted-foreground py-1.5 text-sm">
              {includeSubagents
                ? 'No usage yet for this agent or its subagents.'
                : 'No usage yet for this agent.'}
            </p>
          )
        )}
      </SidebarGroupContent>
    </SidebarGroup>
  )
}

function SubagentsToggle({ checked, onToggle }: { checked: boolean; onToggle: () => void }) {
  const label = checked ? 'Exclude subagents' : 'Include subagents'
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <Button
          size="icon"
          variant="ghost"
          aria-pressed={checked}
          aria-label={label}
          className={cn('size-7', checked ? 'text-foreground' : 'text-muted-foreground')}
          onClick={onToggle}
        >
          {checked ? <UserGroupIcon className="size-4" /> : <UserIcon className="size-4" />}
        </Button>
      </TooltipTrigger>
      <TooltipContent side="left">{label}</TooltipContent>
    </Tooltip>
  )
}

function AgentUsageDetails({
  report,
  time,
  machineLoading,
  expanded,
  onExpandedChange,
}: {
  report: UsageReport | undefined
  time: MachineUsageTotals | undefined
  machineLoading: boolean
  expanded: boolean
  onExpandedChange: (open: boolean) => void
}) {
  return (
    <Collapsible open={expanded} onOpenChange={onExpandedChange}>
      <CollapsibleTrigger asChild>
        <button
          type="button"
          className="hover:text-foreground flex w-full items-center justify-between gap-2 py-1.5 text-left text-sm"
          aria-label={expanded ? 'Hide usage details' : 'Show usage details'}
        >
          <span className="truncate tabular-nums">
            {time && !report?.totals.model_calls ? (
              <>
                {formatDurationMs(time.awake_ms)} awake
                <span className="text-muted-foreground">
                  {' · '}
                  {formatDurationMs(time.asleep_ms)} asleep
                </span>
              </>
            ) : (
              report && (
                <>
                  <UsageCost modelCalls={report.totals.model_calls} cost={report.totals.cost} />
                  <span className="text-muted-foreground">
                    {' · '}
                    {formatCompactCount(report.totals.tokens.input_tokens_total)} in
                    {' · '}
                    {formatCompactCount(report.totals.tokens.output_tokens_total)} out
                  </span>
                </>
              )
            )}
          </span>
          <ChevronDown
            className={cn(
              'text-muted-foreground size-4 shrink-0 transition-transform',
              expanded && 'rotate-180',
            )}
          />
        </button>
      </CollapsibleTrigger>
      <CollapsibleContent className="flex flex-col gap-3 pb-1">
        <DetailList items={[...modelDetails(report), ...machineUsageStats(time)]} />
        {machineLoading && (
          <p role="status" className="text-muted-foreground text-xs">
            Loading machine time…
          </p>
        )}
        {report && report.by_model.length > 1 && (
          <SidebarMenu>
            {report.by_model.map((row) => (
              <SidebarMenuItem
                key={`${row.model.configured_model_id}:${row.model.provider_model_slug}`}
                className="flex items-center justify-between gap-2 py-1 text-xs"
              >
                <span className="truncate">{row.model.name}</span>
                <span className="text-muted-foreground shrink-0 tabular-nums">
                  {formatCompactCount(row.tokens.input_tokens_total)} in ·{' '}
                  {formatCompactCount(row.tokens.output_tokens_total)} out ·{' '}
                  <UsageCost modelCalls={row.model_calls} cost={row.cost} />
                </span>
              </SidebarMenuItem>
            ))}
          </SidebarMenu>
        )}
      </CollapsibleContent>
    </Collapsible>
  )
}

function modelDetails(report?: UsageReport) {
  if (!report) return []
  const { model_calls, tokens } = report.totals
  return [
    { label: 'Calls', value: formatCount(model_calls) },
    { label: 'Cache read', value: formatCount(tokens.cache_read_input_tokens) },
    { label: 'Cache write', value: formatCount(tokens.cache_write_input_tokens) },
    { label: 'Reasoning', value: formatCount(tokens.reasoning_output_tokens) },
  ]
}
