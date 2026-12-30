import { TZDate } from '@date-fns/tz'
import type { MachineUsageTimeseries, UsageTimeseries, UsageTotals } from '@omnara/sdk'
import { describe, expect, it } from 'vitest'

import {
  formatBucketLabel,
  formatBucketTitle,
  formatUsageAxisValue,
  formatUsageValue,
  labelledColumns,
  machineUsageStats,
  noProfileSeriesKey,
  otherSeriesKey,
  usageBucketEnd,
  usageChartData,
  usageMeasureForMetric,
  usageMeasureMetrics,
  usageMeasureValue,
  usageTicks,
} from '@/components/usage/usage-chart-data'
import { usageTimeZone } from '@/components/usage/usage-date-range'
import { profileIcon, tintColor } from '@/lib/agent-icon'
import { formatDurationMs } from '@/lib/format'

function totals(input: number, output: number, cost: string, calls: number): UsageTotals {
  return {
    model_calls: calls,
    tokens: {
      input_tokens_total: input,
      uncached_input_tokens: input,
      cache_read_input_tokens: 0,
      cache_write_input_tokens: 0,
      output_tokens_total: output,
      reasoning_output_tokens: 0,
    },
    cost: {
      provider_reported_usd: cost,
      model_calls_with_reported_cost: calls,
      effective_usd: cost,
      model_calls_with_effective_cost: calls,
    },
  }
}

const opus = 'mdl_aaaaaaaaaaaaaaaaaaaaaaaaaa'
const sonnet = 'mdl_bbbbbbbbbbbbbbbbbbbbbbbbbb'
const reviewer = 'aprf_aaaaaaaaaaaaaaaaaaaaaaaaaa'

function timeseries(series: UsageTimeseries['series']): UsageTimeseries {
  return {
    metric: 'sum_tokens',
    interval: 'day',
    group_by: 'model',
    timezone: 'UTC',
    bucket_starts: ['2026-09-21T00:00:00Z', '2026-09-22T00:00:00Z', '2026-09-23T00:00:00Z'],
    until: '2026-09-24T00:00:00Z',
    totals: totals(800, 90, '3.5', 10),
    active_agents: 3,
    series,
  }
}

function machines(series: MachineUsageTimeseries['series']): MachineUsageTimeseries {
  const { interval, timezone, bucket_starts, until } = timeseries([])
  return {
    metric: 'sum_machine_awake_ms',
    group_by: 'machine_pool',
    interval,
    timezone,
    bucket_starts,
    until,
    totals: { awake_ms: series.reduce((sum, row) => sum + row.total, 0), asleep_ms: 0 },
    series,
  }
}

describe('usageMeasureValue', () => {
  it('reads tokens as input plus output, cost as a number, and calls as counted', () => {
    const value = totals(120, 30, '0.0125', 3)
    expect(usageMeasureValue(value, 'tokens')).toBe(150)
    expect(usageMeasureValue(value, 'cost')).toBe(0.0125)
    expect(usageMeasureValue(value, 'calls')).toBe(3)
  })
})

describe('machineUsageStats', () => {
  it('shows awake and asleep time whenever machines were active, even fully asleep', () => {
    expect(machineUsageStats({ awake_ms: 0, asleep_ms: 0 })).toEqual([])
    expect(machineUsageStats({ awake_ms: 0, asleep_ms: 60_000 })).toEqual([
      { label: 'Machines awake', value: formatDurationMs(0) },
      { label: 'Machines asleep', value: formatDurationMs(60_000) },
    ])
  })
})

describe('usageMeasureForMetric', () => {
  it('recovers the measure a timeseries was fetched for', () => {
    for (const measure of ['tokens', 'cost', 'calls', 'awake', 'asleep'] as const) {
      expect(usageMeasureForMetric(usageMeasureMetrics[measure])).toBe(measure)
    }
    expect(usageMeasureForMetric('sum_input_tokens')).toBe('tokens')
  })
})

describe('usageChartData', () => {
  it('formats asleep metrics as machine time', () => {
    const hour = 3600000
    const asleep = { ...machines([]), metric: 'sum_machine_asleep_ms' as const }
    const measure = usageMeasureForMetric(asleep.metric)
    expect(usageChartData(asleep, measure).emptyMessage).toBe('No asleep time')
    expect(formatUsageAxisValue(measure, hour)).toBe('1 hr')
    expect(formatUsageValue(measure, hour)).toBe('1 hr')
    expect(usageTicks(4 * hour, measure)).toEqual([0, hour, 2 * hour, 3 * hour, 4 * hour])
  })

  it('distinguishes reused pool names without labeling unique names', () => {
    const data = usageChartData(
      machines([
        {
          kind: 'machine_pool',
          id: 'mpo_aaaaaaaaaaaaaaaaaaaaaaaaaa',
          name: 'Build',
          total: 1,
          values: [1, 0, 0],
        },
        {
          kind: 'machine_pool',
          id: 'mpo_bbbbbbbbbbbbbbbbbbbbbbbbbb',
          name: 'Build',
          total: 1,
          values: [0, 1, 0],
        },
        {
          kind: 'machine_pool',
          id: 'mpo_cccccccccccccccccccccccccc',
          name: 'Test',
          total: 1,
          values: [0, 0, 1],
        },
      ]),
      'awake',
    )
    expect(data.series.map((entry) => entry.detail)).toEqual(['…aaaaaa', '…bbbbbb', undefined])
  })

  it('keeps awake values in milliseconds through stacking and formatting', () => {
    const pool = 'mpo_aaaaaaaaaaaaaaaaaaaaaaaaaa'
    const data = usageChartData(
      machines([
        {
          kind: 'machine_pool',
          id: pool,
          name: 'Blaxel',
          total: 7_231_775,
          values: [1775, 30_000, 7_200_000],
        },
        { kind: 'other', total: 29_950, values: [0, 29_950, 0] },
      ]),
      'awake',
    )
    expect(data.series.map((series) => [series.key, series.name, series.total])).toEqual([
      [pool, 'Blaxel', 7_231_775],
      [otherSeriesKey, 'Other', 29_950],
    ])
    const totals = data.columns.map((column) => column.total)
    expect(totals).toEqual([1775, 59_950, 7_200_000])
    expect(totals.map((value) => formatUsageValue('awake', value))).toEqual(
      totals.map(formatDurationMs),
    )
  })

  it('colors ranked models in order, keeps Other muted, and stacks every bucket', () => {
    const data = usageChartData(
      timeseries([
        { kind: 'model', id: opus, name: 'Opus', total: 550, values: [550, 0, 0] },
        { kind: 'model', id: sonnet, name: 'Sonnet', total: 330, values: [0, 0, 330] },
        { kind: 'other', total: 10, values: [0, 0, 10] },
      ]),
      'tokens',
    )
    expect(data.series.map((series) => [series.key, series.name, series.total])).toEqual([
      [opus, 'Opus', 550],
      [sonnet, 'Sonnet', 330],
      [otherSeriesKey, 'Other', 10],
    ])
    expect(data.series[0]?.color).toBe('var(--chart-1)')
    expect(data.series[2]?.color).toBe('var(--muted-foreground)')
    expect(data.columns.map((column) => column.total)).toEqual([550, 0, 340])
    expect(Object.fromEntries(data.columns[0]?.values ?? [])).toEqual({ [opus]: 550 })
    expect(Object.fromEntries(data.columns[2]?.values ?? [])).toEqual({
      [sonnet]: 330,
      [otherSeriesKey]: 10,
    })
    expect(data.columns[1]?.values.size).toBe(0)
    expect(data.interval).toBe('day')
    expect(data.measure).toBe('tokens')
  })

  it('gives profiles their icon tint and names usage without a profile', () => {
    const data = usageChartData(
      timeseries([
        { kind: 'profile', id: reviewer, name: 'Reviewer', total: 660, values: [550, 0, 110] },
        { kind: 'no_profile', total: 230, values: [0, 0, 230] },
      ]),
      'tokens',
    )
    expect(data.series.map((series) => [series.key, series.name, series.total])).toEqual([
      [reviewer, 'Reviewer', 660],
      [noProfileSeriesKey, 'No profile', 230],
    ])
    expect(data.series[0]?.color).toBe(tintColor(profileIcon(reviewer).tint))
    expect(data.series[0]?.icon).toEqual(profileIcon(reviewer))
    expect(data.series[1]?.icon).toBeUndefined()
    expect(Object.fromEntries(data.columns[2]?.values ?? [])).toEqual({
      [reviewer]: 110,
      [noProfileSeriesKey]: 230,
    })
  })

  it('names the project or provider only where series share a name', () => {
    const data = usageChartData(
      timeseries([
        {
          kind: 'profile',
          id: reviewer,
          name: 'Support',
          project_name: 'Web',
          total: 3,
          values: [1, 1, 1],
        },
        {
          kind: 'profile',
          id: opus,
          name: 'Support',
          project_name: 'API',
          total: 2,
          values: [1, 1, 0],
        },
        {
          kind: 'model',
          id: sonnet,
          name: 'Sonnet',
          model_provider_config_name: 'Anthropic',
          total: 1,
          values: [1, 0, 0],
        },
      ]),
      'tokens',
    )
    expect(data.series.map((series) => [series.name, series.detail])).toEqual([
      ['Support', 'Web'],
      ['Support', 'API'],
      ['Sonnet', undefined],
    ])
  })

  it('plots an ungrouped series as a single total', () => {
    const data = usageChartData(
      timeseries([{ kind: 'all', total: 1.5, values: [1, 0, 0.5] }]),
      'cost',
    )
    expect(data.series.map((series) => [series.key, series.name])).toEqual([['all', 'Total']])
    expect(data.columns.map((column) => column.total)).toEqual([1, 0, 0.5])
  })

  it('says when calls were made but none could be priced, rather than no usage', () => {
    const unreported = { ...timeseries([{ kind: 'all', total: 0, values: [0, 0, 0] }]) }
    unreported.totals = {
      ...unreported.totals,
      cost: {
        provider_reported_usd: '0',
        model_calls_with_reported_cost: 0,
        effective_usd: '0',
        model_calls_with_effective_cost: 0,
      },
    }
    expect(usageChartData(unreported, 'cost').emptyMessage).toBe("10 calls couldn't be priced")
    const free = {
      ...unreported,
      totals: {
        ...unreported.totals,
        cost: { ...unreported.totals.cost, model_calls_with_effective_cost: 10 },
      },
    }
    expect(usageChartData(free, 'cost').emptyMessage).toBe('10 calls cost $0')
    const idle = { ...unreported, totals: totals(0, 0, '0', 0) }
    expect(usageChartData(idle, 'cost').emptyMessage).toBe('No model calls')
    expect(usageChartData(machines([]), 'awake').emptyMessage).toBe('No awake time')
  })

  it('distinguishes calls with zero tokens to plot from no calls', () => {
    const empty = timeseries([])
    empty.totals = totals(0, 0, '0', 1)
    expect(usageChartData(empty, 'tokens').emptyMessage).toBe('No tokens to plot')
    empty.totals = totals(0, 0, '0', 0)
    expect(usageChartData(empty, 'tokens').emptyMessage).toBe('No model calls')
  })
})

describe('bucket formatting', () => {
  it('labels months by month and weeks by their first day', () => {
    const start = new TZDate(2026, 8, 1, usageTimeZone)
    expect(formatBucketLabel(start, 'month')).toContain('2026')
    expect(formatBucketTitle(start, 'week')).toMatch(/^Week of /)
    expect(usageBucketEnd(start, 'month')).toEqual(new TZDate(2026, 9, 1, usageTimeZone))
    expect(usageBucketEnd(start, 'week')).toEqual(new TZDate(2026, 8, 8, usageTimeZone))
    expect(usageBucketEnd(start, 'day')).toEqual(new TZDate(2026, 8, 2, usageTimeZone))
  })

  it('labels hours by time of day and ends them an hour later', () => {
    const start = new Date(2026, 8, 1, 15)
    expect(formatBucketLabel(start, 'hour')).not.toBe(formatBucketLabel(start, 'day'))
    expect(formatBucketTitle(start, 'hour')).not.toBe(formatBucketTitle(start, 'day'))
    expect(usageBucketEnd(start, 'hour')).toEqual(new Date(2026, 8, 1, 16))
  })
})

describe('usageTicks', () => {
  it('keeps the awake axis ticks distinct for short-lived machines', () => {
    for (const ms of [1, 500, 2000, 59_980]) {
      const labels = usageTicks(ms, 'awake').map((tick) => formatUsageAxisValue('awake', tick))
      expect(new Set(labels).size).toBe(labels.length)
    }
  })

  it('spaces awake ticks in hours while keeping them in the same units as the bars', () => {
    const hour = 3_600_000
    expect(usageTicks(4 * hour, 'awake')).toEqual([0, hour, 2 * hour, 3 * hour, 4 * hour])
  })

  it('rounds the scale up to clean steps', () => {
    expect(usageTicks(0)).toEqual([0])
    expect(usageTicks(87)).toEqual([0, 20, 40, 60, 80, 100])
    expect(usageTicks(3.5)).toEqual([0, 1, 2, 3, 4])
    expect(usageTicks(0.3)).toEqual([0, 0.1, 0.2, 0.3])
    expect(usageTicks(41_200_000)).toEqual([
      0, 10_000_000, 20_000_000, 30_000_000, 40_000_000, 50_000_000,
    ])
    expect(usageTicks(100)).toEqual([0, 20, 40, 60, 80, 100])
  })
})

describe('labelledColumns', () => {
  it('labels every column when they fit and always keeps the latest', () => {
    expect([...labelledColumns(7, 7)].sort((a, b) => a - b)).toEqual([0, 1, 2, 3, 4, 5, 6])
    expect([...labelledColumns(30, 7)].sort((a, b) => a - b)).toEqual([4, 9, 14, 19, 24, 29])
  })
})
