import type {
  MachineUsageTimeseries,
  MachineUsageTimeseriesMetric,
  MachineUsageTimeseriesSeries,
  MachineUsageTotals,
  UsageTimeseries,
  UsageTimeseriesInterval,
  UsageTimeseriesMetric,
  UsageTimeseriesSeries,
  UsageTotals,
} from '@omnara/sdk'
import { addDays, addHours, addMonths, addWeeks, startOfDay } from 'date-fns'

import { inUsageTimeZone, usageTimeZone } from '@/components/usage/usage-date-range'
import { type AgentIconSpec, profileIcon, tintColor } from '@/lib/agent-icon'
import { formatCompactCount, formatCount, formatDurationMs, formatUsd } from '@/lib/format'

export const otherSeriesKey = 'other'
export const noProfileSeriesKey = 'no-profile'
const allSeriesKey = 'all'

export const seriesColors = Array.from({ length: 8 }, (_, index) => `var(--chart-${index + 1})`)
export const otherSeriesColor = 'var(--muted-foreground)'
const noProfileSeriesColor = 'color-mix(in oklab, var(--muted-foreground) 45%, transparent)'
const residualTolerance = 1e-9
const maxTickSteps = 5
const msPerHour = 3_600_000

export type UsageBreakdown = 'model' | 'machine_pool' | 'profile'
export type UsageMeasure = 'tokens' | 'cost' | 'calls' | 'awake' | 'asleep'

export const usageMeasureMetrics = {
  tokens: 'sum_tokens',
  cost: 'sum_cost',
  calls: 'count_model_calls',
  awake: 'sum_machine_awake_ms',
  asleep: 'sum_machine_asleep_ms',
} as const satisfies Record<UsageMeasure, UsageTimeseriesMetric | MachineUsageTimeseriesMetric>

/** The measure a timeseries was fetched for, so a stale payload is never drawn with newer toggles. */
export function usageMeasureForMetric(
  metric: UsageTimeseriesMetric | MachineUsageTimeseriesMetric,
): UsageMeasure {
  if (metric === 'sum_cost') return 'cost'
  if (metric === 'count_model_calls') return 'calls'
  if (metric === 'sum_machine_awake_ms') return 'awake'
  if (metric === 'sum_machine_asleep_ms') return 'asleep'
  return 'tokens'
}

export interface UsageSeries {
  key: string
  name: string
  detail?: string
  color: string
  total: number
  icon?: AgentIconSpec
}

export interface UsageColumn {
  start: Date
  total: number
  values: ReadonlyMap<string, number>
}

export interface UsageChartData {
  measure: UsageMeasure
  interval: UsageTimeseriesInterval
  series: UsageSeries[]
  columns: UsageColumn[]
  emptyMessage: string
}

export function usageMeasureValue(
  totals: UsageTotals,
  measure: Exclude<UsageMeasure, 'awake' | 'asleep'>,
) {
  if (measure === 'cost') return Number(totals.cost.effective_usd)
  if (measure === 'calls') return totals.model_calls
  return totals.tokens.input_tokens_total + totals.tokens.output_tokens_total
}

export function hasMachineUsage(machines: MachineUsageTotals) {
  return machines.awake_ms > 0 || machines.asleep_ms > 0
}

export function machineUsageStats(
  machines: MachineUsageTotals | undefined,
): { label: string; value: string }[] {
  if (!machines || !hasMachineUsage(machines)) return []
  return [
    { label: 'Machines awake', value: formatDurationMs(machines.awake_ms) },
    { label: 'Machines asleep', value: formatDurationMs(machines.asleep_ms) },
  ]
}

function usageSeries(
  entry: UsageTimeseriesSeries | MachineUsageTimeseriesSeries,
  index: number,
): UsageSeries {
  const { total } = entry
  if (entry.kind === 'other') {
    return { total, key: otherSeriesKey, name: 'Other', color: otherSeriesColor }
  }
  if (entry.kind === 'no_profile') {
    return { total, key: noProfileSeriesKey, name: 'No profile', color: noProfileSeriesColor }
  }
  if (entry.kind === 'profile' && entry.id) {
    const icon = profileIcon(entry.id)
    return {
      total,
      key: entry.id,
      name: entry.name ?? entry.id,
      detail: entry.project_name,
      color: tintColor(icon.tint),
      icon,
    }
  }
  return {
    total,
    key: entry.id ?? allSeriesKey,
    name: entry.name ?? 'Total',
    detail:
      entry.kind === 'machine_pool' && entry.id
        ? poolIdSuffix(entry.id)
        : entry.kind === 'model'
          ? entry.model_provider_config_name
          : undefined,
    color: seriesColors[index] ?? otherSeriesColor,
  }
}

export function poolIdSuffix(id: string) {
  return `…${id.slice(-6)}`
}

export function duplicateUsageNames(names: string[]) {
  const seen = new Set<string>()
  const duplicates = new Set<string>()
  for (const name of names) {
    if (seen.has(name)) duplicates.add(name)
    seen.add(name)
  }
  return duplicates
}

function distinguishSameNames(series: UsageSeries[]) {
  const duplicates = duplicateUsageNames(series.map((entry) => entry.name))
  return series.map((entry) =>
    duplicates.has(entry.name) ? entry : { ...entry, detail: undefined },
  )
}

export function usageChartData(
  timeseries: UsageTimeseries | MachineUsageTimeseries,
  measure: UsageMeasure,
): UsageChartData {
  const series = distinguishSameNames(timeseries.series.map(usageSeries))
  const columns = timeseries.bucket_starts.map((start, index) => {
    const values = new Map<string, number>()
    for (const [seriesIndex, entry] of timeseries.series.entries()) {
      const value = entry.values[index] ?? 0
      const key = series[seriesIndex]?.key
      if (key !== undefined && value > 0) values.set(key, value)
    }
    const total = [...values.values()].reduce((sum, value) => sum + value, 0)
    return { start: new Date(start), total, values }
  })
  const { totals } = timeseries
  if (!('model_calls' in totals))
    return {
      measure,
      interval: timeseries.interval,
      series,
      columns,
      emptyMessage: measure === 'asleep' ? 'No asleep time' : 'No awake time',
    }
  const unpriced = totals.model_calls - totals.cost.model_calls_with_effective_cost
  let emptyMessage = 'No model calls'
  if (measure === 'cost' && unpriced > 0) {
    emptyMessage = `${formatCount(unpriced)} ${unpriced === 1 ? 'call' : 'calls'} couldn't be priced`
  } else if (measure === 'cost' && totals.model_calls > 0) {
    emptyMessage = `${formatCount(totals.model_calls)} ${totals.model_calls === 1 ? 'call' : 'calls'} cost $0`
  } else if (measure === 'tokens' && totals.model_calls > 0) {
    emptyMessage = 'No tokens to plot'
  }
  return { measure, interval: timeseries.interval, series, columns, emptyMessage }
}

export function usageBucketEnd(start: Date, interval: UsageTimeseriesInterval) {
  if (interval === 'hour') return addHours(start, 1)
  const add = interval === 'month' ? addMonths : interval === 'week' ? addWeeks : addDays
  return startOfDay(add(start, 1, inUsageTimeZone), inUsageTimeZone)
}

export function usageTicks(maxValue: number, measure?: UsageMeasure) {
  const unit = measure === 'awake' || measure === 'asleep' ? msPerHour : 1
  const max = maxValue / unit
  if (!(max > 0)) return [0]
  const magnitude = 10 ** Math.floor(Math.log10(max / maxTickSteps))
  const step =
    [1, 2, 2.5, 5, 10]
      .map((multiple) => multiple * magnitude)
      .find((candidate) => Math.ceil(max / candidate - residualTolerance) <= maxTickSteps) ??
    10 * magnitude
  const steps = Math.ceil(max / step - residualTolerance)
  return Array.from(
    { length: steps + 1 },
    (_, index) => Number((index * step).toPrecision(12)) * unit,
  )
}

export function labelledColumns(count: number, maxLabels: number) {
  const every = Math.max(1, Math.ceil(count / maxLabels))
  const indexes = new Set<number>()
  for (let index = count - 1; index >= 0; index -= every) {
    indexes.add(index)
  }
  return indexes
}

export function formatUsageValue(measure: UsageMeasure, value: number) {
  if (measure === 'cost') return formatUsd(String(value))
  if (measure === 'calls') return formatCount(value)
  if (measure === 'awake' || measure === 'asleep') return formatDurationMs(value)
  return formatCompactCount(value)
}

const compactUsdFormatter = new Intl.NumberFormat(undefined, {
  style: 'currency',
  currency: 'USD',
  notation: 'compact',
  maximumFractionDigits: 2,
})

export function formatUsageAxisValue(measure: UsageMeasure, value: number) {
  if (measure === 'cost') return compactUsdFormatter.format(value)
  return formatUsageValue(measure, value)
}

const timeZone = usageTimeZone
const dayLabelFormatter = new Intl.DateTimeFormat(undefined, {
  month: 'short',
  day: 'numeric',
  timeZone,
})
const monthLabelFormatter = new Intl.DateTimeFormat(undefined, {
  month: 'short',
  year: 'numeric',
  timeZone,
})
const dayTitleFormatter = new Intl.DateTimeFormat(undefined, {
  month: 'long',
  day: 'numeric',
  year: 'numeric',
  timeZone,
})
const monthTitleFormatter = new Intl.DateTimeFormat(undefined, {
  month: 'long',
  year: 'numeric',
  timeZone,
})
const hourLabelFormatter = new Intl.DateTimeFormat(undefined, { hour: 'numeric', timeZone })
const hourTitleFormatter = new Intl.DateTimeFormat(undefined, {
  month: 'long',
  day: 'numeric',
  hour: 'numeric',
  minute: '2-digit',
  timeZone,
})

export function formatBucketLabel(start: Date, interval: UsageTimeseriesInterval) {
  if (interval === 'hour') return hourLabelFormatter.format(start)
  return interval === 'month' ? monthLabelFormatter.format(start) : dayLabelFormatter.format(start)
}

export function formatBucketTitle(start: Date, interval: UsageTimeseriesInterval) {
  if (interval === 'hour') return hourTitleFormatter.format(start)
  if (interval === 'month') return monthTitleFormatter.format(start)
  if (interval === 'week') return `Week of ${dayTitleFormatter.format(start)}`
  return dayTitleFormatter.format(start)
}
