import { useOrgMachineUsage, useOrgUsage } from '@omnara/react'
import { Link } from '@tanstack/react-router'

import { Button } from '@/components/ui/button'
import { BudgetCard } from '@/components/usage/BudgetCard'
import { defaultUsageDays, isDefaultUsageRange } from '@/components/usage/usage-date-range'
import { updateUsageViewState, useUsageViewState } from '@/components/usage/usage-view-state'
import { UsageDateRangeMenu } from '@/components/usage/UsageDateRangeMenu'
import { UsageReportView } from '@/components/usage/UsageReport'
import { UsageTimeseriesPanel } from '@/components/usage/UsageTimeseriesPanel'
import { canManageOrg } from '@/lib/permissions'
import { useActiveOrg } from '@/lib/use-active-org'

export function OrganizationUsagePage() {
  const { activeOrg } = useActiveOrg()
  const view = useUsageViewState()
  const range = view.range
  const query = useOrgUsage(activeOrg.id, range.window)
  const machines = useOrgMachineUsage(activeOrg.id, { ...range.window, groupBy: 'machine_pool' })
  const filtered = !isDefaultUsageRange(range)

  return (
    <div className="mx-auto flex w-full max-w-5xl flex-col gap-8">
      <section className="flex flex-col gap-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <h1 className="type-title">Usage</h1>
          <UsageDateRangeMenu
            value={range}
            onChange={(next) => {
              updateUsageViewState({ range: next })
            }}
          />
        </div>
        <UsageReportView
          key={activeOrg.id}
          machineQuery={machines}
          query={query}
          chart={
            <UsageTimeseriesPanel
              orgId={activeOrg.id}
              filters={{ ...range.window, interval: range.interval }}
              selection={view}
              onSelectionChange={updateUsageViewState}
            />
          }
          budget={
            canManageOrg(activeOrg.role) && (
              <BudgetCard orgId={activeOrg.id} scope={{ type: 'org' }} />
            )
          }
          emptyMessage={
            filtered
              ? 'No usage in this time range.'
              : `No usage in the last ${String(defaultUsageDays)} days. Send a message to an agent to get started.`
          }
          emptyAction={
            !filtered && (
              <Button asChild size="sm">
                <Link to="/agents" search={{ tab: 'instances' }}>
                  Go to agents
                </Link>
              </Button>
            )
          }
        />
      </section>
    </div>
  )
}
