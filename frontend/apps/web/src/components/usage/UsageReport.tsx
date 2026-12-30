import type {
  MachinePoolUsageTotals,
  MachineUsageReport,
  ModelUsageTotals,
  UsageReport as UsageReportData,
  UsageTotals,
} from '@omnara/sdk'
import type { UseQueryResult } from '@tanstack/react-query'
import type { ReactNode } from 'react'

import { Empty, EmptyContent, EmptyDescription, EmptyHeader } from '@/components/ui/empty'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { CostInfo } from '@/components/usage/CostInfo'
import { duplicateUsageNames, poolIdSuffix } from '@/components/usage/usage-chart-data'
import { UsageCost } from '@/components/usage/UsageCost'
import { UsageError, type UsageStat, UsageStats } from '@/components/usage/UsageStats'
import { useUsageSnapshot } from '@/components/usage/use-usage-snapshot'
import { formatCount, formatDurationMs } from '@/lib/format'

export function UsageReportView({
  query,
  machineQuery,
  emptyMessage,
  emptyAction,
  chart,
  budget,
}: {
  query: UseQueryResult<UsageReportData, unknown>
  machineQuery: UseQueryResult<MachineUsageReport, unknown>
  /** Says which window is empty; usage pages default to the last 30 days, not all time. */
  emptyMessage: string
  /** Call to action shown under the empty message when no usage is recorded. */
  emptyAction?: ReactNode
  /** Usage over time, shown between the summary and the per-model table when usage exists. */
  chart?: ReactNode
  budget?: ReactNode
}) {
  const { report, machines, stale, empty } = useUsageSnapshot(query, machineQuery)
  const machineLoading = machineQuery.isPending && !stale
  const pendingEmpty = report?.totals.model_calls === 0 && machineLoading
  if (empty) {
    return (
      <div className="flex flex-col gap-6">
        <Empty className="rounded-xl border">
          <EmptyHeader>
            <EmptyDescription>{emptyMessage}</EmptyDescription>
          </EmptyHeader>
          {emptyAction && <EmptyContent>{emptyAction}</EmptyContent>}
        </Empty>
        {budget}
      </div>
    )
  }
  return (
    <div className="flex flex-col gap-6">
      {chart}
      <UsageError source="model" error={query.error} />
      <UsageError source="machine" error={machineQuery.error} />
      <UsageStats
        stale={stale}
        stats={
          query.isError && !report
            ? []
            : usageSummaryStats(pendingEmpty ? undefined : report?.totals)
        }
        machines={machines?.totals}
        machineLoading={machineLoading}
      />
      {budget}
      <UsageTables models={report?.by_model} pools={machines?.by_machine_pool} stale={stale} />
    </div>
  )
}

function UsageTables({
  models = [],
  pools = [],
  stale,
}: {
  models?: ModelUsageTotals[]
  pools?: MachinePoolUsageTotals[]
  stale: boolean
}) {
  if (!models.length && !pools.length) return null
  return (
    <div aria-busy={stale} className="flex flex-col gap-6 aria-busy:opacity-50">
      {models.length > 0 && <UsageByModelTable rows={models} />}
      {pools.length > 0 && <UsageByMachinePoolTable rows={pools} />}
    </div>
  )
}

function usageSummaryStats(totals?: UsageTotals): UsageStat[] {
  return [
    {
      label: 'Model cost',
      info: totals && <CostInfo />,
      value: totals ? <UsageCost modelCalls={totals.model_calls} cost={totals.cost} /> : null,
    },
    { label: 'Input tokens', value: totals ? formatCount(totals.tokens.input_tokens_total) : null },
    {
      label: 'Output tokens',
      value: totals ? formatCount(totals.tokens.output_tokens_total) : null,
    },
    { label: 'Model calls', value: totals ? formatCount(totals.model_calls) : null },
  ]
}

function UsageByMachinePoolTable({ rows }: { rows: MachinePoolUsageTotals[] }) {
  const duplicates = duplicateUsageNames(rows.map((row) => row.machine_pool.name))
  return (
    <div className="overflow-x-auto rounded-lg border">
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>Machine pool</TableHead>
            <TableHead className="text-right">Awake</TableHead>
            <TableHead className="pr-4 text-right">Asleep</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {rows.map((row) => (
            <TableRow key={row.machine_pool.machine_pool_id}>
              <TableCell>
                <div className="flex items-baseline gap-2">
                  <span className="truncate">{row.machine_pool.name}</span>
                  {duplicates.has(row.machine_pool.name) && (
                    <span
                      className="text-muted-foreground shrink-0 text-xs"
                      title={row.machine_pool.machine_pool_id}
                    >
                      {poolIdSuffix(row.machine_pool.machine_pool_id)}
                    </span>
                  )}
                </div>
              </TableCell>
              <TableCell className="text-right tabular-nums">
                {formatDurationMs(row.totals.awake_ms)}
              </TableCell>
              <TableCell className="pr-4 text-right tabular-nums">
                {formatDurationMs(row.totals.asleep_ms)}
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </div>
  )
}

function UsageByModelTable({ rows }: { rows: ModelUsageTotals[] }) {
  return (
    <div className="overflow-x-auto rounded-lg border">
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>Model</TableHead>
            <TableHead className="text-right">Calls</TableHead>
            <TableHead className="text-right">Input</TableHead>
            <TableHead className="text-right">Cache read</TableHead>
            <TableHead className="text-right">Cache write</TableHead>
            <TableHead className="text-right">Output</TableHead>
            <TableHead className="text-right">Reasoning</TableHead>
            <TableHead className="pr-4 text-right">
              <span className="inline-flex items-center gap-1">
                Model cost
                <CostInfo />
              </span>
            </TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {rows.map((row) => (
            <TableRow key={`${row.model.configured_model_id}:${row.model.provider_model_slug}`}>
              <TableCell>
                <div className="flex min-w-0 flex-col">
                  <span className="truncate">{row.model.name}</span>
                  <span className="text-muted-foreground truncate font-mono text-xs">
                    {row.model.model_provider_config_name} · {row.model.provider_model_slug}
                  </span>
                </div>
              </TableCell>
              <TableCell className="text-right tabular-nums">
                {formatCount(row.model_calls)}
              </TableCell>
              <TableCell className="text-right tabular-nums">
                {formatCount(row.tokens.input_tokens_total)}
              </TableCell>
              <TableCell className="text-right tabular-nums">
                {formatCount(row.tokens.cache_read_input_tokens)}
              </TableCell>
              <TableCell className="text-right tabular-nums">
                {formatCount(row.tokens.cache_write_input_tokens)}
              </TableCell>
              <TableCell className="text-right tabular-nums">
                {formatCount(row.tokens.output_tokens_total)}
              </TableCell>
              <TableCell className="text-right tabular-nums">
                {formatCount(row.tokens.reasoning_output_tokens)}
              </TableCell>
              <TableCell className="pr-4 text-right tabular-nums">
                <UsageCost modelCalls={row.model_calls} cost={row.cost} />
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </div>
  )
}
