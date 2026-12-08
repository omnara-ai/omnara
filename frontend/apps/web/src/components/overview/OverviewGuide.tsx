import { useOmnaraClient } from '@omnara/react'
import { getCurrentOrgMembershipOptions } from '@omnara/sdk/tanstack'
import { useQuery } from '@tanstack/react-query'
import { useState } from 'react'

import { ChevronDown } from '@/components/icons'
import { AgentSystemDiagram } from '@/components/overview/AgentSystemDiagram'
import { CodingAppLinks } from '@/components/overview/CodingAppLinks'
import { OverviewSectionHeader } from '@/components/overview/OverviewSectionHeader'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'

export function OverviewGuide({ orgId }: { orgId: string }) {
  const client = useOmnaraClient()
  const membership = useQuery({
    ...getCurrentOrgMembershipOptions({ client, path: { orgID: orgId } }),
    refetchOnMount: 'always',
  })
  const [open, setOpen] = useState<boolean>()
  if (open === undefined) {
    if (membership.isFetchedAfterMount) {
      setOpen(membership.isSuccess && membership.data.assistant?.has_sent_message !== true)
    }
    return null
  }
  return (
    <Collapsible open={open} onOpenChange={setOpen} className="group/guide flex flex-col gap-3">
      <OverviewSectionHeader
        title={
          <CollapsibleTrigger className="type-card-title text-foreground hover:text-primary focus-visible:ring-ring/50 inline-flex items-center gap-1 rounded-sm transition-colors outline-none focus-visible:ring-[3px]">
            What you can build
            <ChevronDown
              aria-hidden="true"
              className="size-3.5 transition-transform group-data-[state=open]/guide:rotate-180"
            />
          </CollapsibleTrigger>
        }
        subtitle="Build with Omnara or your coding agent"
        action={
          <div className="group-data-[state=closed]/guide:hidden">
            <CodingAppLinks />
          </div>
        }
      />
      <CollapsibleContent>
        <AgentSystemDiagram />
      </CollapsibleContent>
    </Collapsible>
  )
}
