import { useOrgOverview } from '@omnara/react'
import type { OrgOverviewResponse } from '@omnara/sdk'
import { Link } from '@tanstack/react-router'

import { ArrowRight } from '@/components/icons'
import { panelHintClass } from '@/components/overview/CodeBlock'
import { OverviewBackdrop } from '@/components/overview/OverviewBackdrop'
import { OverviewGuide } from '@/components/overview/OverviewGuide'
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
  const overview = overviewQuery.data
  if (overviewQuery.isPending)
    return <Skeleton className="mx-auto h-28 w-full max-w-5xl rounded-xl" />
  if (!overview)
    return (
      <OverviewError error={overviewQuery.error} onRetry={() => void overviewQuery.refetch()} />
    )
  return (
    <div className="mx-auto flex h-full w-full max-w-5xl flex-col">
      <OverviewBackdrop>
        <OverviewContent orgId={activeOrg.id} overview={overview} />
      </OverviewBackdrop>
    </div>
  )
}

function OverviewContent({ orgId, overview }: { orgId: string; overview: OrgOverviewResponse }) {
  const { activeOrg } = useActiveOrg()
  return (
    <div className="flex w-full min-w-0 flex-col gap-14 sm:gap-16">
      <OverviewGuide key={orgId} orgId={orgId} />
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
