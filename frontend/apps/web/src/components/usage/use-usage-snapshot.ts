import type { MachineUsageReport, UsageReport } from '@omnara/sdk'
import type { UseQueryResult } from '@tanstack/react-query'
import { useState } from 'react'

import { hasMachineUsage } from '@/components/usage/usage-chart-data'

interface UsageSnapshot {
  report?: UsageReport
  machines?: MachineUsageReport
}

function hasVisibleUsage({ report, machines }: UsageSnapshot) {
  return (
    Boolean(report?.totals.model_calls) ||
    (machines !== undefined && hasMachineUsage(machines.totals))
  )
}

export function useUsageSnapshot(
  model: UseQueryResult<UsageReport, unknown>,
  machine: UseQueryResult<MachineUsageReport, unknown>,
) {
  const [previous, setPrevious] = useState<UsageSnapshot>()
  const report = model.data
  const machines = machine.data
  const hasUsage = hasVisibleUsage({ report, machines })
  const empty = model.isSuccess && machine.isSuccess && !hasUsage
  const current = { report, machines, hasUsage, empty, stale: false }
  if (report === previous?.report && machines === previous?.machines) return current
  const pending = model.isPending || (machine.isEnabled && machine.isPending)
  if (previous && pending) {
    const fallback = {
      report: model.isError ? undefined : previous.report,
      machines: machine.isError ? undefined : previous.machines,
    }
    if (hasVisibleUsage(fallback)) return { ...fallback, hasUsage: true, empty: false, stale: true }
  }
  if (hasUsage) setPrevious({ report, machines })
  else if (previous) setPrevious(undefined)
  return current
}
