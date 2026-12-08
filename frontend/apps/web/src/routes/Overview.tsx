import { useCurrentOrgMembership, useOrgOverview } from '@omnara/react'
import type { OrgOverviewResponse } from '@omnara/sdk'
import { Link } from '@tanstack/react-router'
import { useState } from 'react'

import { ArrowRight } from '@/components/icons'
import { panelHintClass } from '@/components/overview/CodeBlock'
import { AssistantHome } from '@/components/overview/OverviewAssistant'
import { OverviewBackdrop } from '@/components/overview/OverviewBackdrop'
import { OverviewSummary } from '@/components/overview/OverviewSummary'
import { UsageOverview } from '@/components/overview/UsageOverview'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { canManageOrg } from '@/lib/permissions'
import { errorMessage } from '@/lib/submit-status'
import { useActiveOrg } from '@/lib/use-active-org'
import { cn } from '@/lib/utils'

export function Overview() {
  const { activeOrg } = useActiveOrg()
  const overviewQuery = useOrgOverview(activeOrg.id)
  const membership = useCurrentOrgMembership(activeOrg.id)
  const overview = overviewQuery.data
  const [lastAssistant, setLastAssistant] = useState(membership.data?.assistant)
  const assistant = membership.isPending ? lastAssistant : membership.data?.assistant
  if (assistant !== lastAssistant) setLastAssistant(assistant)
  if (overviewQuery.isPending || (membership.isPending && assistant === undefined))
    return <Skeleton className="mx-auto h-28 w-full max-w-5xl rounded-xl" />
  if (!overview)
    return (
      <OverviewError error={overviewQuery.error} onRetry={() => void overviewQuery.refetch()} />
    )
  const onboarding = !overview.recent_agents.some((agent) => agent.id !== assistant?.agent_id)
  const setup = onboarding && assistant == null
  return (
    <div
      className={cn(
        'mx-auto flex w-full max-w-5xl flex-col gap-6',
        setup ? 'min-h-full pb-2 sm:pb-3' : 'h-full',
      )}
    >
      {onboarding ? (
        <AssistantHome setup={setup} />
      ) : (
        <OverviewBackdrop>
          <OverviewContent orgId={activeOrg.id} overview={overview} />
        </OverviewBackdrop>
      )}
    </div>
  )
}

function OverviewContent({ orgId, overview }: { orgId: string; overview: OrgOverviewResponse }) {
  const { activeOrg } = useActiveOrg()
  return (
    <div className="flex w-full min-w-0 flex-col gap-14 sm:gap-16">
      <OverviewSummary overview={overview} />
      <UsageOverview
        orgId={orgId}
        reportLink={
          canManageOrg(activeOrg.role) && (
            <Link to="/usage" className={cn(panelHintClass, 'inline-flex hover:underline')}>
              Usage report
              <ArrowRight className="size-3.5" aria-hidden="true" />
            </Link>
          )
        }
      />
    </div>
  )
}

function OverviewError({ error, onRetry }: { error: unknown; onRetry: () => void }) {
  return (
    <div className="flex flex-col items-start gap-3">
      <p className="text-destructive text-sm" role="alert">
        {errorMessage(error, 'Could not load the overview.')}
      </p>
      <Button size="sm" variant="outline" onClick={onRetry}>
        Retry
      </Button>
    </div>
  )
}
