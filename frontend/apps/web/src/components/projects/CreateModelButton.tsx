import type { ModelProviderConfig } from '@omnara/sdk'

import { AddConfiguredModelsView } from '@/components/org/AddConfiguredModelsView'
import { CreateConfiguredModelDialog } from '@/components/org/CreateConfiguredModelDialog'
import {
  CreateModelProviderDialog,
  ModelProviderWizard,
} from '@/components/org/CreateModelProviderDialog'
import { Button } from '@/components/ui/button'
import { canManageOrg } from '@/lib/permissions'
import { useActiveOrg } from '@/lib/use-active-org'
import { useProjectPage } from '@/lib/use-project-page'

import { useProjectModelCreation } from './useProjectModelCreation'

/**
 * Self-contained "New model" trigger for the current project. Models belong to the org,
 * so this creates them there and shares them with the project; without a provider yet,
 * it starts by adding one. Renders nothing unless the viewer can manage both project
 * access and the org.
 */
export function CreateModelButton() {
  const { activeOrg } = useActiveOrg()
  const { projectId, project } = useProjectPage()
  const canCreate = canManageOrg(activeOrg.role) && (project?.access.can_manage_access ?? false)
  if (!canCreate) return null
  return <ProjectModelCreateButton orgId={activeOrg.id} projectId={projectId} />
}

function ProjectModelCreateButton({ orgId, projectId }: { orgId: string; projectId: string }) {
  const creation = useProjectModelCreation(orgId)
  const dialog = {
    orgId,
    defaultProjectIds: [projectId],
    open: creation.open,
    onOpenChange: creation.close,
  }
  return (
    <>
      <Button
        type="button"
        size="sm"
        disabled={!creation.canStart}
        title={creation.error ? 'Could not load model providers.' : undefined}
        onClick={creation.start}
      >
        New model
      </Button>
      {creation.providers.length === 0 ? (
        <CreateModelProviderDialog key={projectId} {...dialog} />
      ) : (
        <CreateConfiguredModelDialog key={projectId} {...dialog} providers={creation.providers} />
      )}
    </>
  )
}

export function ProjectModelCreateForm({
  orgId,
  projectId,
  providers,
  onDone,
}: {
  orgId: string
  projectId: string
  providers: ModelProviderConfig[]
  onDone: () => void
}) {
  const form = { orgId, defaultProjectIds: [projectId], onDone, inline: true }
  return (
    <div className="flex flex-col gap-4 text-left">
      {providers.length === 0 ? (
        <ModelProviderWizard {...form} />
      ) : (
        <AddConfiguredModelsView {...form} providers={providers} dismissLabel="Cancel" />
      )}
    </div>
  )
}
