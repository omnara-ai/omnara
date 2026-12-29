import { useProjectMachineUsage, useProjectUsage } from '@omnara/react'
import { Link } from '@tanstack/react-router'

import { ProjectPageFrame } from '@/components/projects/ProjectPageFrame'
import { Button } from '@/components/ui/button'
import { BudgetCard } from '@/components/usage/BudgetCard'
import { defaultUsageDays, isDefaultUsageRange } from '@/components/usage/usage-date-range'
import { updateUsageViewState, useUsageViewState } from '@/components/usage/usage-view-state'
import { UsageDateRangeMenu } from '@/components/usage/UsageDateRangeMenu'
import { UsageReportView } from '@/components/usage/UsageReport'
import { UsageTimeseriesPanel } from '@/components/usage/UsageTimeseriesPanel'
import { canManageOrg } from '@/lib/permissions'

export function ProjectUsagePage() {
  return (
    <ProjectPageFrame>
      {({ activeOrg, projectId }) => (
        // Keyed so a project switch shows a loading state, not the last project's usage.
        <ProjectUsage
          key={projectId}
          orgId={activeOrg.id}
          projectId={projectId}
          canManageBudget={canManageOrg(activeOrg.role)}
        />
      )}
    </ProjectPageFrame>
  )
}

function ProjectUsage({
  orgId,
  projectId,
  canManageBudget,
}: {
  orgId: string
  projectId: string
  canManageBudget: boolean
}) {
  const view = useUsageViewState()
  const range = view.range
  const query = useProjectUsage(orgId, projectId, range.window)
  const machines = useProjectMachineUsage(orgId, projectId, {
    ...range.window,
    groupBy: 'machine_pool',
  })
  const filtered = !isDefaultUsageRange(range)
  return (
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
        machineQuery={machines}
        query={query}
        chart={
          <UsageTimeseriesPanel
            orgId={orgId}
            filters={{
              ...range.window,
              interval: range.interval,
              projectIDs: [projectId],
            }}
            selection={view}
            onSelectionChange={updateUsageViewState}
          />
        }
        budget={
          canManageBudget && (
            <BudgetCard orgId={orgId} scope={{ type: 'project', project_id: projectId }} />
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
              <Link
                to="/projects/$projectId/agents"
                params={{ projectId }}
                search={{ tab: 'instances' }}
              >
                Go to agents
              </Link>
            </Button>
          )
        }
      />
    </section>
  )
}
