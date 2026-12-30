import type { MachineUsageTotals } from '@omnara/sdk'
import type { ReactNode } from 'react'

import { Skeleton } from '@/components/ui/skeleton'
import { machineUsageStats } from '@/components/usage/usage-chart-data'
import { errorMessage } from '@/lib/submit-status'
import { cn } from '@/lib/utils'

export interface UsageStat {
  label: string
  info?: ReactNode
  value: ReactNode
}

/**
 * The headline usage numbers, shown as one bordered row of tiles under a usage chart.
 * `plain` drops the tiles for a row of figures, for a chart already inside a panel.
 */
export function UsageStats({
  stats: modelStats,
  machines,
  machineLoading,
  stale = false,
  plain = false,
}: {
  stats: UsageStat[]
  machines?: MachineUsageTotals
  machineLoading: boolean
  stale?: boolean
  plain?: boolean
}) {
  const stats: UsageStat[] = [
    ...modelStats,
    ...(machineLoading
      ? [
          { label: 'Machines awake', value: null },
          { label: 'Machines asleep', value: null },
        ]
      : machineUsageStats(machines)),
  ]
  if (stats.length === 0) return null
  return (
    <dl
      aria-busy={stale || stats.some((stat) => stat.value === null)}
      className={cn(
        'grid grid-cols-2',
        stale && 'opacity-50',
        stats.length > 4 ? 'sm:grid-cols-3' : 'sm:grid-cols-4',
        plain
          ? 'border-foreground/[0.06] gap-x-6 gap-y-4 border-t pt-5'
          : 'bg-border gap-px overflow-hidden rounded-xl border',
      )}
    >
      {stats.map((stat) => (
        <div
          key={stat.label}
          aria-hidden={stat.value === null || undefined}
          className={cn('flex min-w-0 flex-col gap-1', !plain && 'bg-card px-4 py-3')}
        >
          <dt className="text-muted-foreground flex min-w-0 items-center gap-1 text-xs">
            {stat.value !== null ? (
              <span className="truncate">{stat.label}</span>
            ) : (
              <Skeleton className="h-[1lh] w-20 max-w-full" />
            )}
            {stat.info}
          </dt>
          <dd className="truncate text-xl font-semibold tracking-tight tabular-nums">
            {stat.value ?? <Skeleton className="h-[1lh] w-14 max-w-full" />}
          </dd>
        </div>
      ))}
    </dl>
  )
}

export function UsageError({ error, source }: { error: unknown; source: 'model' | 'machine' }) {
  if (!error) return null
  return (
    <p role="alert" className="text-destructive text-sm">
      {errorMessage(error, `Could not load ${source} usage.`)}
    </p>
  )
}
