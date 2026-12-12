import { useLocation, useNavigate } from '@tanstack/react-router'

import { SearchHeader } from '@/components/layout/SearchHeader'
import { SECRETS_DESCRIPTION, SecretsSection } from '@/components/overview/SecretsSection'
import { ProjectPickerButton } from '@/components/projects/ProjectPickerButton'
import { Empty, EmptyContent, EmptyDescription, EmptyHeader } from '@/components/ui/empty'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { guides } from '@/lib/docs'
import { canManageOrg } from '@/lib/permissions'
import { useActiveOrg } from '@/lib/use-active-org'

type SecretsOwnerTab = 'user' | 'organization' | 'project'

function parseSecretsOwnerTab(ownerParam: string | null): SecretsOwnerTab {
  if (ownerParam === 'organization' || ownerParam === 'project') return ownerParam
  return 'user'
}

function secretsTabHref(owner: string) {
  if (owner === 'organization') return '/secrets?owner=organization'
  if (owner === 'project') return '/secrets?owner=project'
  return '/secrets'
}

export function SecretsPage() {
  const { activeOrg } = useActiveOrg()
  const navigate = useNavigate()
  const ownerParam = useLocation({
    select: (location) => new URLSearchParams(location.searchStr).get('owner'),
  })
  const owner = parseSecretsOwnerTab(ownerParam)

  const ownerTabs = (
    <TabsList aria-label="Secret owner">
      <TabsTrigger value="user">User</TabsTrigger>
      <TabsTrigger value="organization">Organization</TabsTrigger>
      <TabsTrigger value="project">Project</TabsTrigger>
    </TabsList>
  )

  return (
    <div className="mx-auto flex w-full max-w-5xl flex-col gap-8">
      <Tabs
        value={owner}
        onValueChange={(nextOwner) => {
          void navigate({ href: secretsTabHref(nextOwner) })
        }}
        className="gap-6"
      >
        <TabsContent value="user">
          <SecretsSection owner={{ kind: 'user' }} actions={ownerTabs} />
        </TabsContent>
        <TabsContent value="organization">
          <SecretsSection actions={ownerTabs} />
        </TabsContent>
        <TabsContent value="project">
          <div className="flex flex-col gap-3">
            <SearchHeader title="Secrets" description={SECRETS_DESCRIPTION} guide={guides.secrets}>
              {ownerTabs}
            </SearchHeader>
            <Empty className="rounded-xl border">
              <EmptyHeader>
                <EmptyDescription>Select a project to see its secrets</EmptyDescription>
              </EmptyHeader>
              <EmptyContent className="empty:hidden">
                <ProjectPickerButton
                  orgId={activeOrg.id}
                  to="/projects/$projectId/secrets"
                  label="Select project"
                  offerNewProject={canManageOrg(activeOrg.role)}
                />
              </EmptyContent>
            </Empty>
          </div>
        </TabsContent>
      </Tabs>
    </div>
  )
}
