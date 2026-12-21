import { Outlet } from '@tanstack/react-router'
import { Suspense } from 'react'

import { ActiveOrgProvider } from '@/components/active-org/ActiveOrgProvider'
import { AgentPanel } from '@/components/agent-panel/AgentPanel'
import { AssistantPromptBar } from '@/components/agent-panel/AssistantPromptBar'
import { AppShell } from '@/components/app-shell/AppShell'
import { FullPageSpinner } from '@/components/ui/spinner'
import { useActiveOrg } from '@/lib/use-active-org'

export function AuthedLayout() {
  return (
    <ActiveOrgProvider>
      <OrgDashboard />
    </ActiveOrgProvider>
  )
}

function OrgDashboard() {
  const { activeOrg } = useActiveOrg()
  return (
    <AgentPanel key={activeOrg.id} org={activeOrg}>
      <AppShell overlay={<AssistantPromptBar />}>
        <Suspense fallback={<FullPageSpinner />}>
          <Outlet />
        </Suspense>
      </AppShell>
    </AgentPanel>
  )
}
