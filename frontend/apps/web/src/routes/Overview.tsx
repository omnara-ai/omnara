import { useOrgOverview } from '@omnara/react'
import { Link } from '@tanstack/react-router'
import { use } from 'react'

import { AssistantLaunchContext } from '@/components/agent-panel/assistant-launch-context'
import { ArrowRight } from '@/components/icons'
import { AssistantSlot } from '@/components/overview/AssistantSlot'
import { panelHintClass } from '@/components/overview/CodeBlock'
import { OverviewBackdrop } from '@/components/overview/OverviewBackdrop'
import { OverviewSummary } from '@/components/overview/OverviewSummary'
import { SkipWelcome } from '@/components/overview/SkipWelcome'
import { UsageOverview } from '@/components/overview/UsageOverview'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { canManageOrg } from '@/lib/permissions'
import { errorMessage } from '@/lib/submit-status'
import { useActiveOrg } from '@/lib/use-active-org'
import { cn } from '@/lib/utils'

export function Overview() {
  const launch = use(AssistantLaunchContext)
  const welcome = launch?.welcome
  const setupWelcome = welcome?.shown === true && launch?.membership?.assistant == null
  const showDashboard = welcome?.shown === false || launch?.panelShown
  return (
    <div className="mx-auto flex min-h-full w-full max-w-5xl flex-col">
      <OverviewBackdrop>
        <div
          className={cn(
            'flex w-full min-w-0 flex-col gap-14 sm:gap-16',
            setupWelcome && 'm-auto max-w-2xl gap-6 sm:gap-6',
          )}
        >
          <AssistantSlot />
          {setupWelcome && <SkipWelcome welcome={welcome} />}
          {showDashboard && <OverviewDashboard />}
        </div>
      </OverviewBackdrop>
    </div>
  )
}

function OverviewDashboard() {
  const { activeOrg } = useActiveOrg()
  const overviewQuery = useOrgOverview(activeOrg.id)
  return (
    <>
      {overviewQuery.data ? (
        <OverviewSummary overview={overviewQuery.data} />
      ) : overviewQuery.isPending ? (
        <Skeleton className="h-28 rounded-xl" />
      ) : (
        <OverviewError error={overviewQuery.error} onRetry={() => void overviewQuery.refetch()} />
      )}
      <UsageOverview
        orgId={activeOrg.id}
        reportLink={
          canManageOrg(activeOrg.role) && (
            <Link to="/usage" className={cn(panelHintClass, 'inline-flex hover:underline')}>
              Usage report
              <ArrowRight className="size-3.5" aria-hidden="true" />
            </Link>
          )
        }
      />
    </>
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
