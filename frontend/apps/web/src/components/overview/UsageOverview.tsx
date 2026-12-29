import { useOrgMachineUsage, useUsageTimeseries } from '@omnara/react'
import type { UsageTimeseries } from '@omnara/sdk'
import type { ReactNode } from 'react'

import type { Blob } from '@/components/aurora/aurora'
import { AuroraPanel } from '@/components/aurora/AuroraPanel'
import { DitherBackdrop } from '@/components/aurora/DitherBackdrop'
import { OverviewSectionHeader } from '@/components/overview/OverviewSectionHeader'
import { CostInfo } from '@/components/usage/CostInfo'
import { formatUsageValue, usageMeasureValue } from '@/components/usage/usage-chart-data'
import { usageTimeZone, useLastDaysUsageWindow } from '@/components/usage/usage-date-range'
import { UsageCost } from '@/components/usage/UsageCost'
import { UsageError, type UsageStat, UsageStats } from '@/components/usage/UsageStats'
import { UsagePlot } from '@/components/usage/UsageTimeseriesPanel'
import { formatCount } from '@/lib/format'

const usageDays = 30

/**
 * A softer glow of its own behind the usage panel, which sits below the page backdrop, so
 * the translucent panel has something to blur. Blobs stay a radius from every edge.
 */
const usageBlobs: Blob[] = [
  { cx: 0.26, cy: 0.5, ax: 0.04, ay: 0.08, wx: 0.27, wy: 0.21, r: 0.2, peak: 0.45 },
  { cx: 0.76, cy: 0.5, ax: 0.04, ay: 0.08, wx: 0.17, wy: 0.31, r: 0.18, peak: 0.3 },
]

export function UsageOverview({
  orgId,
  projectId,
  reportLink,
}: {
  orgId: string
  projectId?: string
  reportLink?: ReactNode
}) {
  const usageWindow = useLastDaysUsageWindow(usageDays)
  const projectIDs = projectId ? [projectId] : undefined
  const model = useUsageTimeseries(orgId, {
    ...usageWindow,
    projectIDs,
    interval: 'day',
    timezone: usageTimeZone,
    groupBy: 'model',
    metric: 'sum_tokens',
  })
  const machine = useOrgMachineUsage(orgId, { ...usageWindow, includeProjectIDs: projectIDs })
  const pendingEmpty = model.data?.totals.model_calls === 0 && machine.isPending
  // Drawn in a panel lit by the page's backdrop, under a quiet label.
  return (
    <section className="flex flex-col gap-3">
      <OverviewSectionHeader
        title="Usage"
        subtitle={`Last ${usageDays} days`}
        action={reportLink}
      />
      <div className="relative">
        <DitherBackdrop
          className="absolute inset-x-0 -inset-y-24"
          blobs={usageBlobs}
          fadeFrom={1}
          source="usage"
        />
        <AuroraPanel source="usage" className="p-5 sm:p-6">
          <div className="flex flex-col gap-4">
            <UsagePlot query={model} />
            <UsageError source="machine" error={machine.error} />
            <UsageStats
              plain
              stats={
                model.isError && !model.data
                  ? []
                  : overviewStats(pendingEmpty ? undefined : model.data)
              }
              machines={machine.data?.totals}
              machineLoading={machine.isPending}
            />
          </div>
        </AuroraPanel>
      </div>
    </section>
  )
}

function overviewStats(series?: UsageTimeseries): UsageStat[] {
  const totals = series?.totals
  return [
    {
      label: 'Tokens',
      value: totals ? formatUsageValue('tokens', usageMeasureValue(totals, 'tokens')) : null,
    },
    {
      label: 'Model cost',
      info: totals && <CostInfo />,
      value: totals ? <UsageCost modelCalls={totals.model_calls} cost={totals.cost} /> : null,
    },
    { label: 'Model calls', value: totals ? formatCount(totals.model_calls) : null },
    { label: 'Active agents', value: series ? formatCount(series.active_agents) : null },
  ]
}
