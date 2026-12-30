import {
  type MachineUsageTimeseriesFilters,
  type UsageTimeseriesFilters,
  useMachineUsageTimeseries,
  useUsageTimeseries,
} from '@omnara/react'
import type { MachineUsageTimeseries, UsageTimeseries } from '@omnara/sdk'
import { useState } from 'react'

import { tabTriggerClass } from '@/components/overview/CodeBlock'
import { Skeleton } from '@/components/ui/skeleton'
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs'
import {
  type UsageBreakdown,
  usageChartData,
  type UsageMeasure,
  usageMeasureForMetric,
  usageMeasureMetrics,
} from '@/components/usage/usage-chart-data'
import { usageTimeZone } from '@/components/usage/usage-date-range'
import { UsageChart } from '@/components/usage/UsageChart'
import { errorMessage } from '@/lib/submit-status'
import { cn } from '@/lib/utils'

export type UsageTimeseriesScope = Omit<
  UsageTimeseriesFilters,
  'timezone' | 'metric' | 'groupBy' | 'groupLimit'
>

const modelBreakdowns: { value: UsageBreakdown; label: string }[] = [
  { value: 'model', label: 'Model' },
  { value: 'profile', label: 'Profile' },
]

const machineBreakdowns: { value: UsageBreakdown; label: string }[] = [
  { value: 'machine_pool', label: 'Pool' },
  { value: 'profile', label: 'Profile' },
]

const measures = [
  { value: 'tokens', label: 'Tokens' },
  { value: 'cost', label: 'Model cost' },
  { value: 'calls', label: 'Calls' },
  { value: 'awake', label: 'Awake hours' },
] satisfies { value: UsageMeasure; label: string }[]

export interface UsageChartSelection {
  measure: (typeof measures)[number]['value']
  breakdown: UsageBreakdown
}

export function UsageTimeseriesPanel({
  orgId,
  filters,
  selection,
  onSelectionChange,
}: {
  orgId: string
  filters: UsageTimeseriesScope
  /** Controls the measure and breakdown from outside, so they outlive this panel. */
  selection?: UsageChartSelection
  onSelectionChange?: (patch: Partial<UsageChartSelection>) => void
}) {
  const [localSelection, setLocalSelection] = useState<UsageChartSelection>({
    measure: 'tokens',
    breakdown: 'model',
  })
  const { measure, breakdown: selectedBreakdown } = selection ?? localSelection
  const isMachine = measure === 'awake'
  const breakdowns = isMachine ? machineBreakdowns : modelBreakdowns
  const breakdown: UsageBreakdown =
    selectedBreakdown === 'profile' ? 'profile' : isMachine ? 'machine_pool' : 'model'
  function select(patch: Partial<UsageChartSelection>) {
    if (onSelectionChange) onSelectionChange(patch)
    else setLocalSelection((current) => ({ ...current, ...patch }))
  }
  const scope = { ...filters, timezone: usageTimeZone }
  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <UsageToggle
          label="Usage measure"
          value={measure}
          options={measures}
          onChange={(next) => {
            select({ measure: next })
          }}
        />
        <UsageToggle
          label="Break usage down by"
          value={breakdown}
          options={breakdowns}
          onChange={(next) => {
            select({ breakdown: next })
          }}
        />
      </div>
      {isMachine ? (
        <MachinePlot
          orgId={orgId}
          filters={{
            ...scope,
            metric: usageMeasureMetrics[measure],
            groupBy: breakdown === 'profile' ? 'profile' : 'machine_pool',
          }}
        />
      ) : (
        <ModelPlot
          orgId={orgId}
          filters={{
            ...scope,
            metric: usageMeasureMetrics[measure],
            groupBy: breakdown === 'profile' ? 'profile' : 'model',
          }}
        />
      )}
    </div>
  )
}

function MachinePlot({
  orgId,
  filters,
}: {
  orgId: string
  filters: MachineUsageTimeseriesFilters
}) {
  const query = useMachineUsageTimeseries(orgId, filters)
  return <UsagePlot query={query} />
}

function ModelPlot({ orgId, filters }: { orgId: string; filters: UsageTimeseriesFilters }) {
  const query = useUsageTimeseries(orgId, filters)
  return <UsagePlot query={query} />
}

export function UsagePlot({
  query,
}: {
  query: {
    data: UsageTimeseries | MachineUsageTimeseries | undefined
    isError: boolean
    isPlaceholderData: boolean
    error: unknown
  }
}) {
  if (query.isError)
    return (
      <p role="alert" className="text-destructive text-sm">
        {errorMessage(query.error, 'Could not load usage.')}
      </p>
    )
  const timeseries = query.data
  if (!timeseries) return <Skeleton className="h-56 sm:h-72" />
  const measure = usageMeasureForMetric(timeseries.metric)
  const label =
    measures.find((item) => item.value === measure)?.label ??
    (measure === 'asleep' ? 'Asleep hours' : measure)
  const breakdown = timeseries.group_by?.replace('_', ' ')
  return (
    <div
      aria-busy={query.isPlaceholderData}
      className={cn('transition-opacity', query.isPlaceholderData && 'opacity-50')}
    >
      <UsageChart
        data={usageChartData(timeseries, measure)}
        label={`${label} per ${timeseries.interval}${breakdown ? ' by ' + breakdown : ''}`}
      />
    </div>
  )
}

function UsageToggle<TValue extends string>({
  label,
  value,
  options,
  onChange,
}: {
  label: string
  value: TValue
  options: { value: TValue; label: string }[]
  onChange: (value: TValue) => void
}) {
  return (
    <Tabs
      value={value}
      onValueChange={(next) => {
        const option = options.find((candidate) => candidate.value === next)
        if (option) onChange(option.value)
      }}
    >
      <TabsList variant="line" aria-label={label} className="gap-1 p-0">
        {options.map((option) => (
          <TabsTrigger
            key={option.value}
            value={option.value}
            className={cn(tabTriggerClass, 'max-sm:px-1.5')}
          >
            {option.label}
          </TabsTrigger>
        ))}
      </TabsList>
    </Tabs>
  )
}
